package runner

// Controlled regression fixture for issue #515's hosted-CI pending wait on
// the candidate: a poll window expiring during a normal pending wait parks
// the task durably as queued with the reviewing phase pinned and opens NO
// human attention (store.ErrNotFound). The pre-#515 baseline behavior — the
// same fixture reconciling for a human with a bare "required GitHub checks
// still pending: context deadline exceeded" — was captured on 6b51c142 and
// is retained as managed artifact 515-evidence-baseline.log (cv-worker
// artifact reference in the assignment record); this test now asserts the
// candidate contract strictly and unconditionally.

import (
	"context"
	"errors"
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
	if runErr := f.engine.Run(f.ctx, task); runErr != nil {
		t.Fatalf("pending expiry run = %v", runErr)
	}
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	// Candidate contract: the expiry parks durably without a human.
	if current.State != store.Queued || current.ResumeState != store.Reviewing {
		t.Fatalf("pending expiry landed as %s/%s reason=%q", current.State, current.ResumeState, current.ReconcileReason)
	}
	if attention, attentionErr := f.db.OpenAttention(f.ctx, f.taskID); !errors.Is(attentionErr, store.ErrNotFound) {
		t.Fatalf("pending expiry opened human attention: %+v (%v)", attention, attentionErr)
	}
}
