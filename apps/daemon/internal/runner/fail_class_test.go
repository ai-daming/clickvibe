package runner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// failFixture drives Engine.fail with one cause through the seeded reviewing
// task and returns the paused task row and its open attention.
func failFixture(t *testing.T, cause error) (store.Task, store.Attention) {
	t.Helper()
	engine, task, _, _, _ := newReviewerFixture(t)
	if err := engine.fail(t.Context(), task, cause); err != nil {
		t.Fatal(err)
	}
	current, err := engine.Store.Task(t.Context(), task.ID)
	if err != nil || current.State != store.Reconcile || current.ResumeState != store.Reviewing {
		t.Fatalf("reconcile state = %s resume=%s err=%v", current.State, current.ResumeState, err)
	}
	attention, err := engine.Store.OpenAttention(t.Context(), task.ID)
	if err != nil || attention.Kind != store.AttentionReconcile {
		t.Fatalf("attention = %+v, %v", attention, err)
	}
	return current, attention
}

// TestEngineFailBindsFailureClassEvidence pins the pause evidence of the
// runner reconcile gate: a cause carrying any of the three failure classes
// stores that class beside the unchanged pause prompt and cause text, and an
// unclassified cause stores no class at all. The stored document keeps
// validating through the single durable reader (PauseEvidence).
func TestEngineFailBindsFailureClassEvidence(t *testing.T) {
	t.Run("waitable deadline keeps the prompt and stores the class", func(t *testing.T) {
		bare, _ := failFixture(t, context.DeadlineExceeded)
		classified, attention := failFixture(t,
			gitexec.WithFailureClass(context.DeadlineExceeded, gitexec.FailureWaitable))
		if classified.ReconcileReason != bare.ReconcileReason {
			t.Fatalf("classified deadline changed the pause prompt: %q vs bare %q",
				classified.ReconcileReason, bare.ReconcileReason)
		}
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Reviewing || cause.String() != "interrupted: deadline exceeded" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureWaitable {
			t.Fatalf("PauseFailureClass = %q ok=%v, want waitable", class, ok)
		}
	})

	t.Run("needs-human cause stores needs_human", func(t *testing.T) {
		current, attention := failFixture(t,
			gitexec.WithFailureClass(errors.New("fixture authentication failure"), gitexec.FailureNeedsHuman))
		if !strings.Contains(current.ReconcileReason, "fixture authentication failure") {
			t.Fatalf("pause prompt lost the cause: %q", current.ReconcileReason)
		}
		if phase, cause, ok := audit.PauseEvidence(attention); !ok || phase != store.Reviewing || cause.String() == "" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureNeedsHuman {
			t.Fatalf("PauseFailureClass = %q ok=%v, want needs_human", class, ok)
		}
	})

	t.Run("deterministic cause stores deterministic", func(t *testing.T) {
		current, attention := failFixture(t,
			gitexec.WithFailureClass(errors.New("fixture couldn't find remote ref"), gitexec.FailureDeterministic))
		if !strings.Contains(current.ReconcileReason, "fixture couldn't find remote ref") {
			t.Fatalf("pause prompt lost the cause: %q", current.ReconcileReason)
		}
		if class, ok := audit.PauseFailureClass(attention); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("PauseFailureClass = %q ok=%v, want deterministic", class, ok)
		}
	})

	t.Run("unclassified plain cause stores no class", func(t *testing.T) {
		current, attention := failFixture(t, errors.New("fixture plain failure"))
		if !strings.Contains(current.ReconcileReason, "fixture plain failure") {
			t.Fatalf("pause prompt lost the cause: %q", current.ReconcileReason)
		}
		phase, cause, ok := audit.PauseEvidence(attention)
		if !ok || phase != store.Reviewing || cause.String() != "[withheld: stored failure detail]" {
			t.Fatalf("PauseEvidence = %q %q ok=%v", phase, cause.String(), ok)
		}
		if _, ok := audit.PauseFailureClass(attention); ok {
			t.Fatal("an unclassified cause must not carry a failure class")
		}
	})
}
