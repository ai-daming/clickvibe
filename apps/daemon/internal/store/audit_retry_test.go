package store

// Tests for the durable audit redelivery substrate: stage vocabulary, the
// claim-joint attempt rows, the due-selection gate with its additive states,
// outcome booking, and the sibling state the companion stage waits on.

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openAuditRetryStore(t *testing.T, path string) *Store {
	t.Helper()
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func openReviewAuditEvent(taskID string, run int64) AuditEvent {
	return AuditEvent{TaskID: taskID, Key: "review/run=1", Kind: AuditReview, Round: 1, Decision: AuditApprove, Version: AuditEventVersion}
}

func TestAuditAttemptsOpenValidateAndSettle(t *testing.T) {
	ctx := t.Context()
	db := openAuditRetryStore(t, filepath.Join(t.TempDir(), "attempts.db"))
	seedAuditTask(t, db, "t-attempt")
	now := time.Now().UTC()
	if err := db.EnqueueAuditEvent(ctx, openReviewAuditEvent("t-attempt", 1)); err != nil {
		t.Fatal(err)
	}

	// The durable claim composes journal, retire and attempt rows in one
	// transaction; the stages carry the sanitized evidence forward.
	var opened AuditEvent
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v %v", ok, err)
		}
		opened = claimed
		return tx.OpenAuditAttempts(claimed, []string{AuditStageReview, AuditStageComment}, now)
	}); err != nil {
		t.Fatal(err)
	}
	rows, err := db.AuditAttemptsFor(ctx, opened.TaskID, opened.Key)
	if err != nil || len(rows) != 2 {
		t.Fatalf("attempts = %+v, %v; want review then comment", rows, err)
	}
	if rows[0].Stage != AuditStageReview || rows[1].Stage != AuditStageComment {
		t.Fatalf("stage order = %s,%s; want review first", rows[0].Stage, rows[1].Stage)
	}
	for _, row := range rows {
		if row.State != AuditAttemptPending || row.Attempts != 0 || !row.NextAttemptAt.IsZero() || !row.FirstFailedAt.IsZero() {
			t.Fatalf("fresh attempt row carries progress state: %+v", row)
		}
		retained := row.Event()
		retained.ID = opened.ID // the outbox id retired at claim; only identity persists
		if retained != opened {
			t.Fatalf("retained event drifted: %+v vs %+v", retained, opened)
		}
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("claimed identity returned to the FIFO: ok=%v %v", ok, err)
	}

	// Settling deletes the row; the journal keeps the tombstone and the
	// identity can never re-enter the sendable queue.
	if err := db.SettleAuditAttempt(ctx, opened.TaskID, opened.Key, AuditStageReview); err != nil {
		t.Fatal(err)
	}
	rows, err = db.AuditAttemptsFor(ctx, opened.TaskID, opened.Key)
	if err != nil || len(rows) != 1 || rows[0].Stage != AuditStageComment {
		t.Fatalf("settle left %+v, %v", rows, err)
	}
	// Settling again is idempotent.
	if err := db.SettleAuditAttempt(ctx, opened.TaskID, opened.Key, AuditStageReview); err != nil {
		t.Fatalf("idempotent settle: %v", err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted(opened.TaskID, opened.Key)
		if err != nil || !attempted {
			t.Fatalf("settled milestone lost its journal tombstone: %v %v", attempted, err)
		}
		return tx.EnqueueAuditEvent(opened)
	}); err != nil {
		t.Fatal(err)
	}
	if events, err := db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("settled identity re-enqueued: %+v, %v", events, err)
	}

	// Validation: vocabulary, duplicates and mismatched kinds are refused.
	if err := db.Change(ctx, func(tx *Tx) error {
		event := AuditEvent{TaskID: "t-attempt", Key: "review/run=2", Kind: AuditReview, Round: 2}
		if err := tx.OpenAuditAttempts(event, []string{AuditStageReview, AuditStageReview}, now); err == nil {
			t.Error("duplicate stage accepted")
		}
		if err := tx.OpenAuditAttempts(event, []string{"repost"}, now); err == nil {
			t.Error("unknown stage accepted")
		}
		if err := tx.OpenAuditAttempts(AuditEvent{TaskID: "t-attempt", Key: "merge/pr=3:head=" + auditFixtureSHA, Kind: AuditMerge, PRNumber: 3, HeadSHA: auditFixtureSHA},
			[]string{AuditStageReview}, now); err == nil {
			t.Error("review stage accepted on a merge milestone")
		}
		if err := tx.OpenAuditAttempts(AuditEvent{TaskID: "t-missing", Key: "review/run=3", Kind: AuditReview, Round: 3},
			[]string{AuditStageComment}, now); err == nil {
			t.Error("attempt opened for a task outside the foreign key")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditAttemptDeferScheduleAndDueGate(t *testing.T) {
	ctx := t.Context()
	db := openAuditRetryStore(t, filepath.Join(t.TempDir(), "defer.db"))
	seedAuditTask(t, db, "t-defer")
	now := time.Now().UTC()
	event := AuditEvent{TaskID: "t-defer", Key: "review/run=4", Kind: AuditReview, Round: 4, Decision: AuditWait, Version: AuditEventVersion}
	if err := db.EnqueueAuditEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	var row AuditAttempt
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v %v", ok, err)
		}
		if err := tx.OpenAuditAttempts(claimed, []string{AuditStageComment}, now); err != nil {
			return err
		}
		rows, err := tx.auditAttemptsFor(claimed.TaskID, claimed.Key)
		if err != nil || len(rows) != 1 {
			t.Fatalf("open produced %+v, %v", rows, err)
		}
		row = rows[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A pending (crash-window) row is due immediately...
	due, err := db.DueAuditAttempts(ctx, now, 8)
	if err != nil || len(due) != 1 || due[0].Stage != AuditStageComment {
		t.Fatalf("pending row not due: %+v, %v", due, err)
	}

	// ...and a deferred row is due only once its instant passes, on the
	// same 1-based schedule the scheduler parks on.
	next := now.Add(5 * time.Minute)
	if err := db.DeferAuditAttempt(ctx, row, "connection reset by peer", "post comment", next, now); err != nil {
		t.Fatal(err)
	}
	if due, err := db.DueAuditAttempts(ctx, now.Add(time.Minute), 8); err != nil || len(due) != 0 {
		t.Fatalf("deferred row due early: %+v, %v", due, err)
	}
	due, err = db.DueAuditAttempts(ctx, next, 8)
	if err != nil || len(due) != 1 {
		t.Fatalf("deferred row missed its due instant: %+v, %v", due, err)
	}
	row = due[0]
	if row.State != AuditAttemptDeferred || row.Attempts != 1 ||
		!row.FirstFailedAt.Equal(now) || !row.NextAttemptAt.Equal(next) ||
		row.Cause != "connection reset by peer" || row.Phase != "post comment" {
		t.Fatalf("deferral bookkeeping drifted: %+v", row)
	}
	// Consecutive failures escalate the attempt counter and keep the first
	// failure instant, so the schedule and observers see one episode.
	later := next.Add(15 * time.Minute)
	if err := db.DeferAuditAttempt(ctx, row, "still unreachable", "audit comment read-back", later, next); err != nil {
		t.Fatal(err)
	}
	rows, err := db.AuditAttemptsFor(ctx, row.TaskID, row.Key)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows after second deferral: %+v, %v", rows, err)
	}
	if rows[0].Attempts != 2 || !rows[0].FirstFailedAt.Equal(now) || !rows[0].NextAttemptAt.Equal(later) {
		t.Fatalf("episode bookkeeping drifted: %+v", rows[0])
	}

	// The persisted diagnostic shape is enforced defensively: control runes
	// fold into single spaces, the phase is fixed vocabulary.
	if err := db.DeferAuditAttempt(ctx, rows[0], "multiline\ncause", "post comment", later, later); err != nil {
		t.Fatalf("folded cause refused: %v", err)
	}
	rows, err = db.AuditAttemptsFor(ctx, row.TaskID, row.Key)
	if err != nil || len(rows) != 1 || rows[0].Cause != "multiline cause" {
		t.Fatalf("cause did not fold to the single-line shape: %+v, %v", rows, err)
	}
	if err := db.DeferAuditAttempt(ctx, rows[0], "cause", stringsRepeat("phase", 65), later, later); err == nil {
		t.Fatal("oversized phase accepted")
	}
	if err := db.DeferAuditAttempt(ctx, rows[0], "cause", "post comment", time.Time{}, later); err == nil {
		t.Fatal("zero next attempt accepted")
	}

	// A refused row is terminal: retained with its sanitized diagnostics and
	// never selected again.
	if err := db.RefuseAuditAttempt(ctx, rows[0], "audit marker matched multiple milestone comments", "audit comment read-back", later); err != nil {
		t.Fatal(err)
	}
	if due, err := db.DueAuditAttempts(ctx, later.Add(time.Hour), 8); err != nil || len(due) != 0 {
		t.Fatalf("refused row came due: %+v, %v", due, err)
	}
	rows, err = db.AuditAttemptsFor(ctx, row.TaskID, row.Key)
	if err != nil || len(rows) != 1 || rows[0].State != AuditAttemptRefused ||
		rows[0].Attempts != 4 || rows[0].Cause != "audit marker matched multiple milestone comments" {
		t.Fatalf("refusal tombstone drifted: %+v, %v", rows, err)
	}

	// Outcomes address the persisted key: an unknown identity is not found.
	if err := db.DeferAuditAttempt(ctx, AuditAttempt{TaskID: row.TaskID, Key: "review/run=999", Stage: AuditStageComment}, "x", "p", later, later); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deferred a missing row: %v", err)
	}
	if err := db.DeferAuditAttempt(ctx, AuditAttempt{TaskID: row.TaskID, Stage: AuditStageComment}, "x", "p", later, later); err == nil {
		t.Fatal("outcome accepted an identityless row")
	}
}

func TestAuditAttemptStateSiblingGate(t *testing.T) {
	ctx := t.Context()
	db := openAuditRetryStore(t, filepath.Join(t.TempDir(), "sibling.db"))
	seedAuditTask(t, db, "t-sibling")
	now := time.Now().UTC()
	event := AuditEvent{TaskID: "t-sibling", Key: "review/run=5", Kind: AuditReview, Round: 5, Decision: AuditApprove, Version: AuditEventVersion}
	if err := db.EnqueueAuditEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v %v", ok, err)
		}
		return tx.OpenAuditAttempts(claimed, []string{AuditStageReview, AuditStageComment}, now)
	}); err != nil {
		t.Fatal(err)
	}
	// The companion stage sees its review sibling pending...
	pending, err := db.AuditStagePending(ctx, event.TaskID, event.Key, AuditStageReview)
	if err != nil || !pending {
		t.Fatalf("sibling pending = %v, %v", pending, err)
	}
	// ...a deferred sibling keeps it parked...
	if err := db.Change(ctx, func(tx *Tx) error {
		rows, err := tx.auditAttemptsFor(event.TaskID, event.Key)
		if err != nil || len(rows) != 2 {
			t.Fatalf("rows: %+v, %v", rows, err)
		}
		return tx.DeferAuditAttempt(rows[0], "connection reset", "publish PR review", now.Add(time.Minute), now)
	}); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.AuditStagePending(ctx, event.TaskID, event.Key, AuditStageReview); err != nil || !pending {
		t.Fatalf("deferred sibling pending = %v, %v", pending, err)
	}
	// ...and a settled sibling reads as finished, the terminal state the
	// gate treats as "the review outcome is known".
	if err := db.SettleAuditAttempt(ctx, event.TaskID, event.Key, AuditStageReview); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.AuditStagePending(ctx, event.TaskID, event.Key, AuditStageReview); err != nil || pending {
		t.Fatalf("settled sibling pending = %v, %v", pending, err)
	}
	// A refused sibling is terminal too.
	if err := db.RefuseAuditAttempt(ctx, AuditAttempt{TaskID: event.TaskID, Key: event.Key, Stage: AuditStageReview, Kind: AuditReview},
		"conflicting evidence", "audit review read-back", now); err != nil {
		t.Fatal(err)
	}
	if pending, err := db.AuditStagePending(ctx, event.TaskID, event.Key, AuditStageReview); err != nil || pending {
		t.Fatalf("refused sibling pending = %v, %v", pending, err)
	}
	// The due selection orders review before comment within one identity and
	// never mixes identities out of creation order.
	if err := db.Change(ctx, func(tx *Tx) error {
		rows, err := tx.auditAttemptsDue(now, 8)
		if err != nil || len(rows) != 1 || rows[0].Stage != AuditStageComment {
			t.Fatalf("due after settle: %+v, %v", rows, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func stringsRepeat(text string, n int) string {
	out := make([]byte, 0, len(text)*n)
	for range n {
		out = append(out, text...)
	}
	return string(out)
}

// TestAuditReconcileAuthorizedPinsTheStoredClaimPredicate pins the predicate
// the dispatcher's claim and the durable replay share: only the exact open
// reconcile revision authorizes a milestone; a resolved attention, a
// replacement at a later revision, or an unrelated open kind all refuse.
func TestAuditReconcileAuthorizedPinsTheStoredClaimPredicate(t *testing.T) {
	ctx := t.Context()
	db := openAuditRetryStore(t, filepath.Join(t.TempDir(), "reconcile-gate.db"))
	seedAuditTask(t, db, "t-gate")
	requireNoErr := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	requireNoErr(db.SetAttention(ctx, "t-gate", Reviewing, Reconcile, AttentionReconcile, "pending operation"))
	attention, err := db.OpenAttention(ctx, "t-gate")
	if err != nil || attention.Kind != AttentionReconcile || attention.Revision <= 0 {
		t.Fatalf("seeded attention: %+v, %v", attention, err)
	}
	authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", attention.Revision)
	requireNoErr(err)
	if !authorized {
		t.Fatal("the exact open revision refused its own milestone")
	}
	// A different revision refuses.
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", attention.Revision+1); err != nil || authorized {
		t.Fatalf("wrong revision authorized: %v %v", authorized, err)
	}
	// Zero or negative revisions never authorize.
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", 0); err != nil || authorized {
		t.Fatalf("zero revision authorized: %v %v", authorized, err)
	}
	// Resolving the attention refuses the milestone.
	requireNoErr(db.Change(ctx, func(tx *Tx) error {
		return tx.ResolveAttention(attention, "fixture", "closed")
	}))
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", attention.Revision); err != nil || authorized {
		t.Fatalf("closed attention authorized: %v %v", authorized, err)
	}
	// A replacement at a later revision refuses the older milestone but
	// authorizes its own.
	requireNoErr(db.SetAttention(ctx, "t-gate", Reconcile, Reconcile, AttentionReconcile, "a different pending operation"))
	replacement, err := db.OpenAttention(ctx, "t-gate")
	requireNoErr(err)
	if replacement.Revision <= attention.Revision {
		t.Fatalf("replacement did not move the revision: %d", replacement.Revision)
	}
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", attention.Revision); err != nil || authorized {
		t.Fatalf("superseded revision authorized: %v %v", authorized, err)
	}
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", replacement.Revision); err != nil || !authorized {
		t.Fatalf("replacement revision refused: %v %v", authorized, err)
	}
	// An unrelated open kind refuses a reconcile milestone.
	requireNoErr(db.SetAttention(ctx, "t-gate", Reconcile, NeedsInput, NeedsInput, "needs input"))
	if authorized, err := db.AuditReconcileAuthorized(ctx, "t-gate", replacement.Revision); err != nil || authorized {
		t.Fatalf("unrelated attention kind authorized: %v %v", authorized, err)
	}
}
