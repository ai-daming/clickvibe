package scheduler

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// pauseFinalizationFixture drives finishTask the way the dispatch loop's
// tracked finalization does (a fresh claim, a non-nil exit, no reclaim) and
// returns the task row and its open attention afterwards.
func pauseFinalizationFixture(t *testing.T, cause error) (store.Task, store.Attention) {
	t.Helper()
	ctx := t.Context()
	db, adopted := claimFinalizationFixture(t)
	finishTask(ctx, db, adopted, cause, false)
	current, err := db.Task(ctx, adopted.ID)
	if err != nil {
		t.Fatal(err)
	}
	attention, err := db.OpenAttention(ctx, adopted.ID)
	if err != nil {
		t.Fatalf("open attention after finalization: %v", err)
	}
	return current, attention
}

// pausedWithCause asserts the established reconcile pause shape: the task
// parked in Reconcile with the fixed prompt embedding its stage and cause.
func pausedWithCause(t *testing.T, current store.Task, cause string) {
	t.Helper()
	if current.State != store.Reconcile {
		t.Fatalf("state = %s, want %s", current.State, store.Reconcile)
	}
	if !strings.HasPrefix(current.ReconcileReason, "Execution paused during the ") ||
		!strings.Contains(current.ReconcileReason, " stage: "+cause) {
		t.Fatalf("pause prompt changed: %q", current.ReconcileReason)
	}
}

// TestFinishTaskBindsFailureClassEvidence pins the reconcile-pause evidence of
// the scheduler finalization gate: every cause that already binds fresh
// evidence keeps its exact prompt text and additionally stores the failure
// class it carries, and a cause that carries a failure class now binds fresh
// evidence even though it is neither a typed CLI diagnostic nor a context
// error. Unclassified causes stay metadata-only, prompt unchanged.
func TestFinishTaskBindsFailureClassEvidence(t *testing.T) {
	t.Run("waitable deadline pauses exactly like a bare deadline and stores the class", func(t *testing.T) {
		bare, _ := pauseFinalizationFixture(t, context.DeadlineExceeded)
		classified, attention := pauseFinalizationFixture(t,
			gitexec.WithFailureClass(context.DeadlineExceeded, gitexec.FailureWaitable))
		pausedWithCause(t, bare, "context deadline exceeded")
		pausedWithCause(t, classified, "context deadline exceeded")
		if classified.ReconcileReason != bare.ReconcileReason {
			t.Fatalf("classified deadline changed the pause prompt: %q vs bare %q",
				classified.ReconcileReason, bare.ReconcileReason)
		}
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Running || cause.String() != "interrupted: deadline exceeded" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("PauseFailureClass = %q ok=%v, want waitable", class, ok)
		}
	})

	t.Run("needs-human cause stores needs_human", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("gh: authentication required"), gitexec.FailureNeedsHuman))
		pausedWithCause(t, current, "gh: authentication required")
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureNeedsHuman {
			t.Fatalf("PauseFailureClass = %q ok=%v, want needs_human", class, ok)
		}
	})

	t.Run("deterministic cause stores deterministic", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("git: couldn't find remote ref"), gitexec.FailureDeterministic))
		pausedWithCause(t, current, "git: couldn't find remote ref")
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})

	t.Run("unclassified plain error stays metadata-only", func(t *testing.T) {
		current, attention := pauseFinalizationFixture(t, errors.New("fixture plain failure"))
		pausedWithCause(t, current, "fixture plain failure")
		if ref := attention.ExternalRefs[store.AttentionCauseRef]; ref != "" {
			t.Fatalf("unclassified exit bound pause evidence: %q", ref)
		}
		if _, ok := audit.PauseFailureClass(attention); ok {
			t.Fatal("unclassified exit must not carry a failure class")
		}
	})

	// A cause can hold several wrapped errors at once. The class must come
	// through that chain to the record, and a cancellation beside it must
	// neither hide the class nor be mistaken for evidence of its own.
	t.Run("class inside a joined chain reaches the record", func(t *testing.T) {
		cause := fmt.Errorf("push: %w: %w",
			gitexec.WithFailureClass(errors.New("couldn't find remote ref"), gitexec.FailureDeterministic), context.Canceled)
		current, attention := pauseFinalizationFixture(t, cause)
		pausedWithCause(t, current, cause.Error())
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})

	t.Run("plain waitable error binds evidence without changing the prompt", func(t *testing.T) {
		plain, _ := pauseFinalizationFixture(t, errors.New("push: connection reset by peer"))
		classified, attention := pauseFinalizationFixture(t,
			gitexec.WithFailureClass(errors.New("push: connection reset by peer"), gitexec.FailureWaitable))
		pausedWithCause(t, plain, "push: connection reset by peer")
		pausedWithCause(t, classified, "push: connection reset by peer")
		if classified.ReconcileReason != plain.ReconcileReason {
			t.Fatalf("classified plain exit changed the pause prompt: %q vs plain %q",
				classified.ReconcileReason, plain.ReconcileReason)
		}
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Running {
			t.Fatalf("PauseEvidence = %q ok=%v, want fresh evidence bound", phase, ok)
		}
		if cause.String() != "[withheld: stored failure detail]" {
			t.Fatalf("plain cause rendered %q, want the persisted-cause label", cause.String())
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("PauseFailureClass = %q ok=%v, want waitable", class, ok)
		}
	})
}
