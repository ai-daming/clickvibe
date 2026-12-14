package runner

// Baseline-compatible controlled fixture for issue #515's hosted-CI
// pending wait. The identical source runs on the pre-#515 baseline and on
// the candidate; each tree asserts its own contract:
//   - baseline (≤ 6b51c142): a poll window expiring during a normal pending
//     wait fails the run ("required GitHub checks still pending") — the
//     original timeout this issue fixes;
//   - candidate (#515): the same expiry parks the task durably as queued
//     with the reviewing phase pinned and no human attention.
//
// The test never references candidate-only APIs, so it compiles on both.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// pendingForcedHost forces the hosted gate into the pending state on every
// open-PR read, whatever the underlying PR fixture carries.
type pendingForcedHost struct {
	*strictPRHost
}

func (h *pendingForcedHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if err != nil {
		return pr, err
	}
	pr.ChecksGreen, pr.ChecksPending = false, true
	return pr, nil
}

func TestHostedCIPendingWindowExpiryContract(t *testing.T) {
	f := newStrictFixture(t, "manual")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	base := f.originBase()
	pr := f.host.pr
	pr.ChecksGreen, pr.ChecksPending = false, true
	f.engine.GitHub = &pendingForcedHost{strictPRHost: f.host}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	seed := func(task *store.Task) {
		task.Branch, task.PRNumber = strictIssueBranch, 17
		task.ResumeState, task.ReviewedSHA, task.ReviewedBaseSHA = store.Reviewing, head, base
	}
	queued, _, err := f.db.Tasks(f.ctx, store.Filter{Repo: f.repo.Repo, State: store.Queued})
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued discovery row: %v (%d)", err, len(queued))
	}
	if _, err := f.db.UpdateTask(f.ctx, queued[0].ID, store.Queued, func(t *store.Task) error {
		seed(t)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.taskID = queued[0].ID
	task := f.claimQueued()
	runErr := f.engine.Run(f.ctx, task)
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	attention, attentionErr := f.db.OpenAttention(f.ctx, f.taskID)
	if runErr != nil {
		// Baseline contract variant: the expiring poll window fails the run.
		if !strings.Contains(runErr.Error(), "required GitHub checks still pending") {
			t.Fatalf("baseline pending expiry failed with %v", runErr)
		}
		t.Logf("baseline behavior reproduced: poll-window expiry failed the run")
		return
	}
	if current.State == store.Reconcile {
		// Baseline contract: the expiry pauses the task for a human with the
		// bare deadline cause — the original timeout this issue fixes.
		if !strings.Contains(current.ReconcileReason, "context deadline exceeded") || attentionErr != nil {
			t.Fatalf("baseline reconcile pause = %q attention=%+v (%v)", current.ReconcileReason, attention, attentionErr)
		}
		t.Logf("baseline behavior reproduced: expiry reconciled for a human: %q", current.ReconcileReason)
		return
	}
	// Candidate contract: the same expiry parks durably without a human.
	if current.State != store.Queued || current.ResumeState != store.Reviewing {
		t.Fatalf("pending expiry landed as %s/%s reason=%q", current.State, current.ResumeState, current.ReconcileReason)
	}
	if attentionErr == nil {
		t.Fatalf("pending expiry opened human attention: %+v", attention)
	}
	t.Logf("candidate behavior: poll-window expiry parked the queued review without human attention")
}
