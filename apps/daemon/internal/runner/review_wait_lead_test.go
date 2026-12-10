package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRepeatedReviewerWaitOnUnchangedSnapshotPauses(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.handleReviewWait = true
	const blocker = "The external environment still needs access."
	reviewer := f.playVerdicts(t, []reviewVerdictStep{{
		decision: review.Wait, breakerState: "NORMAL", summary: blocker, decisionBrief: blocker,
	}})
	base := f.engine.Agent
	var handoffs int
	f.engine.Agent = fakeRole(func(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
		if req.Role.Backend == "codex" && strings.Contains(req.Prompt, `"lead_coordination":true`) {
			handoffs++
			return jsonLeadVerdict(map[string]any{"status": "review", "summary": "Recheck the external prerequisite."})
		}
		return base.Run(ctx, req, hooks)
	})

	final := f.dispatch()
	if final.State != store.NeedsInput || final.ResumeState != store.Reviewing ||
		final.ReviewRounds != 0 || len(reviewer.streaks) != 2 || handoffs != 1 {
		t.Fatalf("unchanged WAIT was not bounded: state=%s reviews=%d handoffs=%d",
			final.State, len(reviewer.streaks), handoffs)
	}
	if !strings.Contains(openPrompt(t, f, final.ID), blocker) {
		t.Fatal("human pause did not retain the reviewer blocker")
	}
}

func TestLeadRecoversMissedIssueEditAfterReviewerWait(t *testing.T) {
	t.Run("same candidate returns to independent review", func(t *testing.T) {
		testLeadRecoversMissedIssueEditAfterReviewerWait(t, false)
	})
	t.Run("failed CI routes to Lead after the Issue edit", func(t *testing.T) {
		testLeadRecoversMissedIssueEditAfterReviewerWait(t, true)
	})
}

func testLeadRecoversMissedIssueEditAfterReviewerWait(t *testing.T, failedCI bool) {
	t.Helper()
	const originalBody = "## Acceptance Criteria\n\n- Run the live trial before deployment."
	const revisedBody = "## Acceptance Criteria\n\n- Run the live trial after deployment."
	const humanReply = "把真实飞书试点挪到上线后，你继续做。"
	const reviewerBlocker = "The Issue still requires the live trial before deployment."
	f := newStrictFixture(t, "manual")
	f.handleReviewWait = true
	f.repo.MaxCIRepairRounds = 1
	host := &leadGitHubHandoffHost{strictPRHost: f.host, issueBody: originalBody}
	f.engine.GitHub = host
	f.engine.Guard = merge.New(host)
	worktrees := &metadataHandoffWorktrees{WorktreeManager: f.engine.Worktrees}
	f.engine.Worktrees = worktrees

	var candidate string
	f.engine.Agent = fakeRole(func(_ context.Context, req AgentRequest, _ Hooks) (Result, error) {
		if req.Role.Backend == "claude" {
			head := f.git(req.WorkDir, "rev-parse", "HEAD")
			f.reviews++
			if f.reviews == 1 {
				candidate = head
				if failedCI {
					host.pr.ChecksGreen = false
					host.pr.Checks = []merge.CheckEvidence{{Name: "daemon", Conclusion: "FAILURE"}}
				}
				return jsonLeadVerdict(map[string]any{
					"decision": "WAIT", "baseline": head, "summary": reviewerBlocker, "decisionBrief": reviewerBlocker,
				})
			}
			if candidate != head || !strings.Contains(req.Prompt, revisedBody) || host.issueEdits != 1 ||
				host.issueReadbacks != 1 || worktrees.pushes != 1 {
				return Result{}, fmt.Errorf("re-review handoff: same head=%v, revised contract=%v, edits=%d, read-backs=%d, pushes=%d",
					candidate == head, strings.Contains(req.Prompt, revisedBody), host.issueEdits, host.issueReadbacks, worktrees.pushes)
			}
			return jsonLeadVerdict(map[string]any{
				"decision": "APPROVE", "baseline": head, "breakerState": "NORMAL", "scopeAudit": "COMPLETE",
				"summary": "Verified the new acceptance timing.",
			})
		}

		f.leadCalls++
		switch f.leadCalls {
		case 1:
			if err := os.WriteFile(filepath.Join(req.WorkDir, "readme.txt"), []byte("implement trial\n"), 0600); err != nil {
				return Result{}, err
			}
			// Model the original omission: Lead publishes the candidate without
			// recording the user's authorized change to acceptance timing.
			return jsonLeadVerdict(map[string]any{"status": "done", "summary": "Candidate ready."})
		case 2:
			if !strings.Contains(req.Prompt, humanReply) || !strings.Contains(req.Prompt, reviewerBlocker) {
				return Result{}, fmt.Errorf("coordination missed the original decision or the blocker")
			}
			return jsonLeadVerdict(map[string]any{
				"status": "answer", "summary": "I’ll update the Issue to reflect the agreed trial timing.",
				"github_authorization": []string{"issue_body"},
			})
		case 3:
			var authorization store.LeadDecision
			if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
				var err error
				authorization, err = tx.LatestGitHubScopeDecision(f.taskID)
				return err
			}); err != nil {
				return Result{}, err
			}
			if !strings.Contains(req.Prompt, fmt.Sprintf("turn %d", authorization.TurnID)) {
				return Result{}, fmt.Errorf("the recorded authorization was not handed back to Lead")
			}
			return jsonLeadVerdict(map[string]any{
				"status": "done", "summary": "Synchronize acceptance timing.",
				"github_edits": map[string]any{
					"authorization_turn_id": authorization.TurnID,
					"issue_body":            map[string]string{"expected": originalBody, "desired": revisedBody},
				},
			})
		case 4:
			if !failedCI || !strings.Contains(req.Prompt, store.MailboxCIChecksFailed) ||
				!strings.Contains(req.Prompt, candidate) || host.issueBody != revisedBody || host.issueEdits != 1 {
				return Result{}, fmt.Errorf("CI repair did not receive the failed candidate after the confirmed Issue edit")
			}
			// A check becomes green after the CI handoff. The same candidate
			// can be reviewed without a new push or another human reply.
			host.pr.ChecksGreen, host.pr.Checks = true, nil
			return jsonLeadVerdict(map[string]any{"status": "review", "summary": "CI is green on the recorded candidate."})
		default:
			return Result{}, fmt.Errorf("unexpected Lead turn %d", f.leadCalls)
		}
	})

	task, found, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
	if err != nil || !found {
		t.Fatalf("claim: %v, found=%v", err, found)
	}
	f.taskID = task.ID
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		return leadNeedsInput(tx, current.ID, leadResult{Question: "Can you add the pilot bot to the test chat?"})
	}); err != nil {
		t.Fatal(err)
	}
	f.hitl("reply", humanReply)
	final := f.dispatch()
	wantLeadCalls := 3
	if failedCI {
		wantLeadCalls++
	}
	if final.State != store.ReadyToMerge || final.ReviewedSHA != candidate || f.reviews != 2 || f.leadCalls != wantLeadCalls {
		t.Fatalf("Lead did not resolve the blocker without another user reply: state=%s reviews=%d Lead turns=%d cause=%s",
			final.State, f.reviews, f.leadCalls, final.ReconcileReason)
	}
}
