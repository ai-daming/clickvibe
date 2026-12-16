package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestLeadSubmissionPlainJSONCannotAuthorize(t *testing.T) {
	db, task, repo, root := newDetachedStore(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()

	session, exit, controller := runReplyLead(t, ctx, detachedConfig(db, task, repo, root, nil))

	prompt := nextValue(t, ctx, session.initial)
	if !strings.Contains(prompt, "cv-worker decide") || !strings.Contains(prompt, "--turn ") {
		t.Fatalf("initial prompt = %q, want cv-worker decide and --turn", prompt)
	}

	first, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil {
		t.Fatalf("ActiveActorTurn(first): %v", err)
	}

	session.settle(t, SessionEvent{Text: validLeadSubmission})
	nextValue(t, ctx, session.initial)

	err = db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.LeadDecision(task.ID, first.ID)
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("LeadDecision(first turn) = %v, want ErrNotFound", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Change: %v", err)
	}

	second, err := db.ActiveActorTurn(ctx, task.ID, store.LeadActorID(task.ID))
	if err != nil {
		t.Fatalf("ActiveActorTurn(second): %v", err)
	}
	if second.ID == first.ID {
		t.Fatalf("active actor turn ID did not change: %d", second.ID)
	}

	if err := controller.SubmitLeadDecision(ctx, first.ID, validLeadSubmission); err == nil {
		t.Fatal("SubmitLeadDecision on first turn succeeded, want failure")
	}
	if err := controller.SubmitLeadDecision(ctx, second.ID, validLeadSubmission); err != nil {
		t.Fatalf("SubmitLeadDecision(second, initial) = %v", err)
	}
	if err := controller.SubmitLeadDecision(ctx, second.ID, validLeadSubmission); err != nil {
		t.Fatalf("SubmitLeadDecision(second, repeat) = %v", err)
	}
	if err := controller.SubmitLeadDecision(ctx, second.ID, `{"status":"review","summary":"change"}`); !errors.Is(err, errLeadSubmissionConflict) {
		t.Fatalf("SubmitLeadDecision(conflict) = %v, want errLeadSubmissionConflict", err)
	}

	session.settle(t, SessionEvent{Text: "结束，不含 JSON。"})
	closed := nextValue(t, ctx, exit)
	if closed.err != nil {
		t.Fatalf("exit err = %v", closed.err)
	}
	if closed.outcome.LeadTurnID != second.ID {
		t.Fatalf("LeadTurnID = %d, want %d", closed.outcome.LeadTurnID, second.ID)
	}
	if closed.outcome.Verdict.Status != "done" {
		t.Fatalf("Verdict.Status = %q, want done", closed.outcome.Verdict.Status)
	}
}
