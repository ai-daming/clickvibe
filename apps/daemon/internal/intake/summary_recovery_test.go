package intake

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

type recoveryAgent struct {
	intakes int
	dedupe  int
	results []intakeagent.Result
}

func (a *recoveryAgent) Intake(ctx context.Context, req intakeagent.Request) (intakeagent.Result, error) {
	a.intakes++
	if len(a.results) == 0 {
		return intakeagent.Result{}, nil
	}
	next := a.results[0]
	a.results = a.results[1:]
	return leadFixtureDraft(ctx, req, next)
}

func (a *recoveryAgent) Dedupe(context.Context, intakeagent.DedupeRequest) (intakeagent.DedupeResult, error) {
	a.dedupe++
	return intakeagent.DedupeResult{}, nil
}

func runRecoveryWorker(t *testing.T, s *Service, g *recoveryGitHub, a intakeagent.Agent) {
	t.Helper()
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
}

type recoveryGitHub struct {
	createGitHub
	lists int
}

func (g *recoveryGitHub) ListIntakeIssues(context.Context, config.Repo) ([]github.IntakeIssue, error) {
	g.lists++
	return nil, nil
}

func TestIntakeSummaryFailureKeepsAuthorizationUntilResume(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startDirectCreate(t, s, "chat/root")
	a := &recoveryAgent{}
	g := &recoveryGitHub{}
	runRecoveryWorker(t, s, g, a)
	row, r := loadIntakeRecord(t, db, session.ID)
	if row.Status != statusPaused || a.intakes != 1 || g.posts != 0 || g.lookups != 0 || g.lists != 0 {
		t.Fatalf("after failure: status=%s intakes=%d posts=%d lookups=%d lists=%d", row.Status, a.intakes, g.posts, g.lookups, g.lists)
	}
	if r.ApprovedID == "" || r.Error == "" || !strings.Contains(r.Error, "尚未创建 Issue") {
		t.Fatalf("authorization or notice lost: approved=%q error=%q", r.ApprovedID, r.Error)
	}
	a.results = []intakeagent.Result{{
		Intent: intakeagent.IntentComplete, DecisionMessageID: r.ApprovedID, DecisionSenderOpenID: "requester",
		Draft: &intakeagent.Draft{
			Title: "任务列表增加项目筛选", Goal: "任务列表支持按项目筛选",
			ProblemEvidence: "任务列表缺少项目筛选", NonGoals: "不改变权限模型",
			AcceptanceCriteria: "- 任务列表可以按项目筛选",
		},
	}}
	resumeRequester(t, s, session.ID)
	runRecoveryWorker(t, s, g, a)
	_, r = loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCompleted || r.IssueKey != "acme/app#42" || g.posts != 1 || g.lists != 1 || a.dedupe != 0 {
		t.Fatalf("after resume: status=%s issue=%s posts=%d lists=%d dedupes=%d", r.Status, r.IssueKey, g.posts, g.lists, a.dedupe)
	}
}

func TestIntakeSummaryIncompleteResultFailsReadNotCollecting(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	for name, results := range map[string][]intakeagent.Result{
		"空结果":  {},
		"无草稿":  {{Intent: intakeagent.IntentComplete}},
		"静默追问": {{Intent: intakeagent.IntentUnclear}},
	} {
		session := startDirectCreate(t, s, "chat/"+name)
		a := &recoveryAgent{results: results}
		g := &recoveryGitHub{}
		runRecoveryWorker(t, s, g, a)
		row, r := loadIntakeRecord(t, db, session.ID)
		if row.Status != statusPaused || g.posts != 0 || g.lists != 0 {
			t.Fatalf("%s: status=%s posts=%d lists=%d", name, row.Status, g.posts, g.lists)
		}
		if r.ApprovedID == "" || !strings.Contains(r.Error, "尚未创建 Issue") {
			t.Fatalf("%s: authorization or notice lost: approved=%q error=%q", name, r.ApprovedID, r.Error)
		}
	}
	session := startDirectCreate(t, s, "chat/unclear")
	a := &recoveryAgent{results: []intakeagent.Result{{Intent: intakeagent.IntentUnclear, Reply: "请补充验收标准"}}}
	runRecoveryWorker(t, s, &recoveryGitHub{}, a)
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCollecting || r.ApprovedID != "" {
		t.Fatalf("valid unclear did not consume approval: status=%s approved=%q", r.Status, r.ApprovedID)
	}
}
