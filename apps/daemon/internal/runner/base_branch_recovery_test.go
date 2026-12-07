package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type editableBaseBranchIssue struct {
	GitHub
	body  string
	read  func() error
	reads int
}

func (h *editableBaseBranchIssue) GetIssue(ctx context.Context, repo config.Repo, key string) (issue.Issue, error) {
	h.reads++
	if h.read != nil {
		if err := h.read(); err != nil {
			return issue.Issue{}, err
		}
	}
	current, err := h.GitHub.GetIssue(ctx, repo, key)
	current.Body = h.body
	return current, err
}

func pauseInvalidBaseBranch(t *testing.T, body string) (*strictFixture, *editableBaseBranchIssue, store.Task) {
	t.Helper()
	f := newStrictFixture(t, "manual")
	host := &editableBaseBranchIssue{GitHub: f.engine.GitHub, body: body}
	f.engine.GitHub = host
	declared, diagnostic := issue.ParseBaseBranch(body)
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET base_branch=?, base_branch_error=? WHERE issue_key=?",
			declared, diagnostic, f.repo.Repo+"#1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	paused := f.dispatch()
	if paused.State != store.Reconcile || paused.EffectiveBaseBranch != "" || paused.PendingEffect != "" ||
		host.reads != 0 || f.leadCalls != 0 || !strings.Contains(paused.ReconcileReason, baseBranchCorrectionPrompt) {
		t.Fatalf("wrong initial pause: %+v, Issue reads=%d, Lead calls=%d", paused, host.reads, f.leadCalls)
	}
	return f, host, paused
}

func TestInvalidIssueTargetCorrectionResume(t *testing.T) {
	for _, tc := range []struct{ name, invalid, corrected, declared string }{
		{"blank", "Base Branch: ", "Base Branch: main", "main"},
		{"malformed", "Base Branch main", "Base Branch: main", "main"},
		{"invalid Git ref", "Base Branch: bad..name", "Base Branch: main", "main"},
		{"remove the line", "Base Branch: refs/heads/main", "Use the default.", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, host, _ := pauseInvalidBaseBranch(t, tc.invalid)
			host.body = tc.corrected
			if queued := f.hitl("resume", "/resume"); queued.ReconcileAction != store.ResumeBaseBranchCorrection {
				t.Fatalf("wrong admission: %+v", queued)
			}
			if host.reads != 0 {
				t.Fatalf("HITL performed Issue I/O: %d reads", host.reads)
			}
			got := f.dispatch()
			if got.State != store.ReadyToMerge || got.BaseBranch != tc.declared || got.BaseBranchError != "" ||
				got.EffectiveBaseBranch != "main" || f.host.pr.BaseBranch != "main" || f.leadCalls != 1 {
				t.Fatalf("corrected target did not drive delivery: %+v, PR target=%q", got, f.host.pr.BaseBranch)
			}
		})
	}
}

func TestInvalidIssueTargetCorrectionReadFailure(t *testing.T) {
	f, host, initial := pauseInvalidBaseBranch(t, "Base Branch: ")
	host.read = func() error { return errors.New("HTTP 403\npassword=fixture-secret") }
	f.hitl("resume", "/resume")
	paused := f.dispatch()
	if paused.State != store.Reconcile || paused.BaseBranchError != initial.BaseBranchError ||
		paused.EffectiveBaseBranch != "" || host.reads != 1 || f.leadCalls != 0 ||
		!strings.Contains(paused.ReconcileReason, "开发执行阶段暂停") ||
		!strings.Contains(paused.ReconcileReason, "read GitHub Issue #1 for target correction: HTTP 403") ||
		!strings.Contains(paused.ReconcileReason, baseBranchCorrectionPrompt) ||
		strings.ContainsAny(paused.ReconcileReason, "\r\n") ||
		strings.Contains(paused.ReconcileReason, "fixture-secret") {
		t.Fatalf("failed read did not preserve a safe retryable pause: %+v, reads=%d", paused, host.reads)
	}
	host.read = nil
	host.body = "Base Branch: still..invalid"
	f.hitl("resume", "/resume")
	paused = f.dispatch()
	if paused.State != store.Reconcile || paused.BaseBranchError != initial.BaseBranchError ||
		paused.EffectiveBaseBranch != "" || host.reads != 2 || f.leadCalls != 0 ||
		!strings.Contains(paused.ReconcileReason, "use a short Git branch name") {
		t.Fatalf("invalid edit changed the task: %+v, reads=%d", paused, host.reads)
	}
	host.body = "Base Branch: main"
	f.hitl("resume", "/resume")
	if got := f.dispatch(); got.State != store.ReadyToMerge || got.EffectiveBaseBranch != "main" {
		t.Fatalf("next explicit resume failed: %+v", got)
	}
}

func TestCorrectedIssueTargetMissingRemoteBranch(t *testing.T) {
	f, host, _ := pauseInvalidBaseBranch(t, "Base Branch: ")
	host.body = "Base Branch: release"
	f.hitl("resume", "/resume")
	paused := f.dispatch()
	if paused.State != store.Reconcile || paused.BaseBranch != "release" || paused.BaseBranchError != "" ||
		paused.EffectiveBaseBranch != "" || host.reads != 1 || f.leadCalls != 0 ||
		!strings.Contains(paused.ReconcileReason, "Restore the same branch on origin, then send /resume.") ||
		strings.Contains(paused.ReconcileReason, baseBranchCorrectionPrompt) {
		t.Fatalf("wrong missing-target pause: %+v, reads=%d", paused, host.reads)
	}
	host.body = "Base Branch: main"
	if queued := f.hitl("resume", "/resume"); queued.ReconcileAction != "resume" {
		t.Fatalf("missing branch granted declaration correction: %+v", queued)
	}
	if again := f.dispatch(); again.State != store.Reconcile || again.BaseBranch != "release" || host.reads != 1 {
		t.Fatalf("missing target was replaced from an Issue edit: %+v, reads=%d", again, host.reads)
	}
	f.git(f.origin, "update-ref", "refs/heads/release", f.originBase())
	f.hitl("resume", "/resume")
	if got := f.dispatch(); got.State != store.ReadyToMerge || got.EffectiveBaseBranch != "release" {
		t.Fatalf("restored branch did not bind: %+v", got)
	}
}

func TestInvalidIssueTargetCorrectionLosesRaceToBindingOrPendingEffect(t *testing.T) {
	for _, effect := range []string{"", "push:expected-head"} {
		t.Run("effect="+effect, func(t *testing.T) {
			f, host, paused := pauseInvalidBaseBranch(t, "Base Branch: ")
			f.hitl("resume", "/resume")
			claimed, ok, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
			if err != nil || !ok || claimed.ReconcileAction != store.ResumeBaseBranchCorrection {
				t.Fatalf("claim: %+v, %t, %v", claimed, ok, err)
			}
			host.body = "Base Branch: obsolete"
			host.read = func() error {
				if effect != "" {
					_, err := f.db.UpdateTask(f.ctx, claimed.ID, store.Running, func(current *store.Task) error {
						current.PendingEffect = effect
						return nil
					})
					return err
				}
				if _, err := f.db.CorrectBaseBranch(f.ctx, claimed, "main"); err != nil {
					return err
				}
				_, err := f.db.BindBaseBranch(f.ctx, claimed.ID, "main")
				return err
			}
			if err := f.engine.Run(f.ctx, claimed); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("stale correction: %v", err)
			}
			current, err := f.db.Task(f.ctx, claimed.ID)
			if err != nil || current.State != store.Running || current.PendingEffect != effect ||
				host.reads != 1 || f.leadCalls != 0 || f.host.published != 0 {
				t.Fatalf("stale correction disturbed work: %+v, %v", current, err)
			}
			if effect == "" {
				if current.BaseBranch != "main" || current.EffectiveBaseBranch != "main" {
					t.Fatalf("concurrent binding lost: %+v", current)
				}
			} else if current.BaseBranchError != paused.BaseBranchError || current.BaseBranch != "" || current.EffectiveBaseBranch != "" {
				t.Fatalf("pending effect was retargeted: %+v", current)
			}
		})
	}
}

func TestLegacyInvalidIssueTargetPauseCanResume(t *testing.T) {
	f, host, paused := pauseInvalidBaseBranch(t, "Base Branch: bad..name")
	const oldPrompt = "开发执行阶段暂停，需要核对：invalid target branch: use a short Git branch name"
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE attentions SET prompt_text=?,external_refs_json='{}' WHERE task_id=?", oldPrompt, paused.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	host.body = "Base Branch: main"
	f.hitl("resume", "/resume")
	if got := f.dispatch(); got.State != store.ReadyToMerge || got.EffectiveBaseBranch != "main" {
		t.Fatalf("legacy pause did not recover: %+v", got)
	}
}
