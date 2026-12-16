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

func TestLeadSteerAfterDecisionBeforeCLIExit(t *testing.T) {
	// Drive the controller in lockstep. No timer can let the CLI exit before
	// a successful in-turn steer has reached the mailbox settlement path.
	h := newDetachedControllerHarness(t, 0)
	c := h.c
	c.config.LogRoot = t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(c.initialize())
	defer func() { check(c.hotDetach(h.ctx)) }()
	check(c.dispatch())
	lead := nextValue(t, h.ctx, h.lead)
	nextValue(t, h.ctx, lead.initial)
	rt := c.actors[c.leadID]
	settleSend := func() {
		for rt.operation != nil {
			check(c.receive(nextValue(t, h.ctx, c.updates)))
		}
	}
	settleSend()
	original := rt.turn.ID
	check(c.submitLeadDecision(original, validLeadSubmission))

	const request = "Pause delivery and revise the result"
	h.apply(t, "steer", request)
	c.markMailDirty()
	check(c.reloadTask())
	check(c.dispatch())
	settleSend()

	pending, err := h.db.PendingActorMessages(h.ctx, h.task.ID, c.leadID)
	check(err)
	if len(lead.steers) != 0 || len(pending) != 1 {
		t.Fatalf("instruction after decision: same-turn steers=%d, pending=%d, want 0 and 1", len(lead.steers), len(pending))
	}
	lead.settle(t, SessionEvent{Text: "Acknowledged, I will not deliver."})
	for rt.turn != nil && rt.turn.ID == original {
		check(c.receive(nextValue(t, h.ctx, c.updates)))
	}
	if c.result != nil {
		t.Fatalf("late user steer lost: accepted stale %q from turn %d instead of asking the Lead again", c.result.Verdict.Status, c.result.LeadTurnID)
	}
	check(c.dispatch())
	if rt.turn == nil || rt.turn.ID == original {
		t.Fatal("new user instruction did not start a fresh Lead turn")
	}
	if !strings.Contains(nextValue(t, h.ctx, lead.initial), request) {
		t.Fatal("new Lead turn did not receive the user's instruction")
	}
	settleSend()
	pending, err = h.db.PendingActorMessages(h.ctx, h.task.ID, c.leadID)
	check(err)
	if len(pending) != 0 {
		t.Fatal("delivered instruction remained pending after the new turn started")
	}
}
