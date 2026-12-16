package intake

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestResolveLeadAppliesRepoRoute(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	var gotRepo config.Repo
	opts := WorkerOptions{
		GitHub: host,
		ResolveLead: func(repo config.Repo) (intakeagent.Agent, string, string, string, error) {
			gotRepo = repo
			return agent, "pi", "sw-dev", "flash", nil
		},
	}
	service.runDue(t.Context(), opts)
	if gotRepo.Repo != session.Repo {
		t.Fatalf("ResolveLead repo = %v, want %v", gotRepo, session.Repo)
	}
	_, rec := loadIntakeRecord(t, service.DB, session.ID)
	if want := session.Repo + "#42"; rec.IssueKey != want {
		t.Fatalf("IssueKey = %q, want %q", rec.IssueKey, want)
	}
	service.runSpec(t.Context(), opts)
	if len(agent.requests) != 1 {
		t.Fatalf("agent requests = %d, want 1", len(agent.requests))
	}
}

func TestResolveLeadApprovedDraftDoesNotCallModel(t *testing.T) {
	ctx := t.Context()
	s, session, host, _ := pilotFixture(t)
	row, _ := loadIntakeRecord(t, s.DB, session.ID)
	_, err := s.mutate(ctx, row, func(_ *store.IntakeRow, r *record) error {
		r.LeadDraft = &intakeagent.Draft{
			Title:              "任务列表增加项目筛选",
			Goal:               "任务列表支持按项目筛选",
			ProblemEvidence:    "任务列表缺少项目筛选",
			NonGoals:           "不改变权限模型",
			AcceptanceCriteria: "- 任务列表可以按项目筛选",
		}
		return nil
	})
	if err != nil {
		t.Fatalf("mutate LeadDraft: %v", err)
	}

	calls := 0
	opts := WorkerOptions{
		GitHub: host,
		ResolveLead: func(config.Repo) (intakeagent.Agent, string, string, string, error) {
			calls++
			return nil, "", "", "", errors.New("route invalid")
		},
	}

	s.runDue(ctx, opts)
	if calls != 0 {
		t.Fatalf("resolver called %d times after runDue, want 0", calls)
	}
	if host.posts != 1 {
		t.Fatalf("host posts = %d after runDue, want 1", host.posts)
	}

	s.runSpec(ctx, opts)
	s.runSpec(ctx, opts)
	if calls != 1 {
		t.Fatalf("resolver called %d times, want 1", calls)
	}
	job, err := s.DB.ReadSpec(ctx, session.Repo+"#42")
	if err != nil {
		t.Fatalf("ReadSpec: %v", err)
	}
	if job.IntakeID != session.ID {
		t.Fatal("spec job not found")
	}
	if job.Status != store.SpecBlocked {
		t.Fatalf("spec status = %q, want %q", job.Status, store.SpecBlocked)
	}
	if !strings.Contains(job.Result.Summary, "route invalid") {
		t.Fatalf("spec summary = %q, want it to contain %q", job.Result.Summary, "route invalid")
	}
	if host.posts != 1 {
		t.Fatalf("host posts = %d after runSpec, want 1", host.posts)
	}
}

func TestResolveLeadFailurePausesTask(t *testing.T) {
	service, session, host, agent := pilotFixture(t)
	opts := WorkerOptions{
		GitHub: host,
		ResolveLead: func(config.Repo) (intakeagent.Agent, string, string, string, error) {
			return nil, "", "", "", errors.New("route invalid")
		},
	}
	service.runDue(t.Context(), opts)
	if len(agent.requests) != 0 {
		t.Fatalf("agent requests = %d, want 0", len(agent.requests))
	}
	_, rec := loadIntakeRecord(t, service.DB, session.ID)
	if rec.Status != statusPaused {
		t.Fatalf("Status = %v, want %v", rec.Status, statusPaused)
	}
	if !strings.Contains(rec.Error, "Lead") || !strings.Contains(rec.Error, "route invalid") {
		t.Fatalf("Error = %q, want phase Lead and cause route invalid", rec.Error)
	}
}
