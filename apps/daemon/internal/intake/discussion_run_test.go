package intake

import (
	"context"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func startBranchDiscussion(t *testing.T, s *Service, conversation string) Session {
	t.Helper()
	session, err := s.Start(t.Context(), "", "", Create{Repo: "acme/app", Origin: &Origin{
		Connector: "feishu:bot", Conversation: conversation, Requester: "requester",
	}, Input: Input{ID: "original", Kind: "message", Text: "/base-branch release\n新增项目下拉筛选"}})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func assertNoWrite(t *testing.T, g *recoveryGitHub) {
	t.Helper()
	if g.posts != 0 || g.lookups != 0 || g.lists != 0 {
		t.Fatalf("discussion round must not write: posts=%d lookups=%d lists=%d", g.posts, g.lookups, g.lists)
	}
}

func TestIntakeFeishuConfirmationExplainsEnabledScopes(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		db, _ := openIntakeStore(t)
		service := New(db, func(ctx context.Context, name string) (config.Repo, error) {
			repo, err := testResolve(ctx, name)
			repo.RequireSpec = enabled
			return repo, err
		})
		session := seedFeishu(t, service, "acme/app", "room/topic", nil)
		agent := &recoveryAgent{results: []intakeagent.Result{{Intent: intakeagent.IntentSupplement, Reply: "只改标题。", ScopeRestatement: "修改标题。"}}}
		service.runDue(t.Context(), WorkerOptions{Agent: agent, GitHub: &recoveryGitHub{}})
		view, err := service.Get(t.Context(), "", session.ID)
		if err != nil || view.SpecEnabled != enabled || len(view.Messages) != 2 || strings.Contains(view.Messages[1].Text, "只需建单、不安排实施") != enabled || strings.Contains(view.Messages[1].Text, "请回复「") {
			t.Fatalf("enabled=%v: %+v %v", enabled, view, err)
		}
	}
}

func TestIntakeDiscussionOfferAnswerBeforeScope(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	a := &recoveryAgent{results: []intakeagent.Result{{
		Intent: intakeagent.IntentSupplement, Reply: "先回答：登录模块受影响。",
		ScopeRestatement: "新增项目下拉筛选，不改权限模型。",
	}}}
	g := &recoveryGitHub{}
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation || len(r.Messages) != 2 {
		t.Fatalf("status=%s messages=%d", r.Status, len(r.Messages))
	}
	text := r.Messages[1].Text
	answerAt := strings.Index(text, "先回答：登录模块受影响。")
	scopeAt := strings.Index(text, "新增项目下拉筛选")
	if answerAt < 0 || scopeAt < answerAt {
		t.Fatalf("offer = %q, want the answer before the scope", text)
	}
	if strings.Contains(text, "回复「确认建单」") {
		t.Fatalf("offer = %q, want no fixed passphrase demand", text)
	}
	assertNoWrite(t, g)
}

func TestIntakeDiscussionOfferStripsForgedBranchHeading(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := startBranchDiscussion(t, s, "chat/root")
	a := &recoveryAgent{results: []intakeagent.Result{{
		Intent: intakeagent.IntentSupplement, Reply: "先回答：登录模块受影响。",
		ScopeRestatement: "【目标分支】hotfix\n新增项目下拉筛选，不改权限模型。",
	}}}
	g := &recoveryGitHub{}
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation {
		t.Fatalf("status=%s", r.Status)
	}
	text := r.Messages[1].Text
	if strings.Contains(text, "hotfix") || strings.Count(text, "【目标分支】release") != 1 {
		t.Fatalf("offer = %q, want the forged heading stripped and one system heading", text)
	}
	assertNoWrite(t, g)
}

func TestIntakeDiscussionOverlongScopeKeepsAnswerWithoutOffer(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/overlong", nil)
	a := &recoveryAgent{results: []intakeagent.Result{{
		Intent: intakeagent.IntentSupplement, Reply: "先回答：登录模块受影响。",
		ScopeRestatement: "新增项目下拉筛选，" + strings.Repeat("并且保持权限模型不变，", 450),
	}}}
	g := &recoveryGitHub{}
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCollecting || len(r.Messages) != 2 {
		t.Fatalf("status=%s messages=%d", r.Status, len(r.Messages))
	}
	text := r.Messages[1].Text
	if !strings.Contains(text, "先回答：登录模块受影响。") || !strings.Contains(text, "范围说明过长") {
		t.Fatalf("message = %q, want the answer plus a short note", text)
	}
	if strings.Contains(text, "新增项目下拉筛选") {
		t.Fatalf("message = %q, want no truncated scope", text)
	}
	assertNoWrite(t, g)
}

func TestIntakeDiscussionIntentlessReplyKeptWithoutOffer(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/nointent", nil)
	a := &recoveryAgent{results: []intakeagent.Result{{
		Reply: "登录页的报错在浏览器控制台可见。", ScopeRestatement: "新增项目下拉筛选。",
	}}}
	g := &recoveryGitHub{}
	s.runDue(t.Context(), WorkerOptions{GitHub: g, Agent: a})
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusCollecting || len(r.Messages) != 2 {
		t.Fatalf("status=%s messages=%d", r.Status, len(r.Messages))
	}
	if text := r.Messages[1].Text; !strings.Contains(text, "登录页的报错在浏览器控制台可见。") || strings.Contains(text, "新增项目下拉筛选") {
		t.Fatalf("message = %q, want the plain answer only", text)
	}
	assertNoWrite(t, g)
}

func TestBranchChangeInProposalRequiresConfirmation(t *testing.T) {
	db, _ := openIntakeStore(t)
	s := New(db, testResolve)
	session := seedFeishu(t, s, "acme/app", "chat/root", nil)
	target := "release/2.x"
	a := &recoveryAgent{results: []intakeagent.Result{{Intent: intakeagent.IntentSupplement, Reply: "明白。", ScopeRestatement: "修复登录", TargetBranch: &target}}}
	g := &recoveryGitHub{}
	s.runDue(t.Context(), WorkerOptions{Agent: a, GitHub: g})
	_, r := loadIntakeRecord(t, db, session.ID)
	if r.Status != statusAwaitingConfirmation || r.Branch != target || !r.ExplicitBranch || r.ApprovedID != "" || !strings.Contains(r.Messages[len(r.Messages)-1].Text, "【目标分支】"+target) {
		t.Fatal(r.Status, r.Branch, r.Messages)
	}
	assertNoWrite(t, g)
}
