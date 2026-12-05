package store

// Tests for the durable audit enforcement boundary: identity validation,
// FIFO claim+retire semantics, claimed/uncertain milestones never retrying
// across restart, attempted-ref transaction composition, stale-head
// retirement, and the pending-queue cap.

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const auditFixtureSHA = "abcdef0123456789abcdef0123456789abcdef01"

// seedAuditTask inserts one task so outbox rows satisfy the foreign key.
func seedAuditTask(t *testing.T, db *Store, id string) {
	t.Helper()
	ctx := context.Background()
	now := ns(time.Now().UTC())
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES (?,'audit/'||?||'#1','org/repo',1,'audit fixture','reviewing',?,?)`, id, id, now, now)
		return err
	}); err != nil {
		t.Fatalf("seed audit task: %v", err)
	}
}

func seedAuditReconcile(t *testing.T, db *Store, revision int64) {
	t.Helper()
	ctx := t.Context()
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`UPDATE tasks SET revision=? WHERE id='t-audit'`, revision-1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, "t-audit", Reviewing, Reconcile, AttentionReconcile, "pending operation"); err != nil {
		t.Fatal(err)
	}
}

func TestAuditEventValidation(t *testing.T) {
	valid := AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1}
	for _, tc := range []struct {
		name  string
		event AuditEvent
		want  string
	}{
		{"valid review", valid, ""},
		{"valid review with evidence", AuditEvent{TaskID: "t", Key: "review/run=2", Kind: AuditReview, Round: 2,
			Decision: AuditChangesRequired, Evidence: `{"summary":"sanitized"}`, Version: AuditEventVersion}, ""},
		{"valid merge", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
			PRNumber: 7, HeadSHA: auditFixtureSHA}, ""},
		{"valid reconcile", AuditEvent{TaskID: "t", Key: "reconcile/rev=9", Kind: AuditReconcile, Round: 9}, ""},
		{"missing task", AuditEvent{Key: "review/run=1", Kind: AuditReview, Round: 1}, "requires a task id"},
		{"malformed key", AuditEvent{TaskID: "t", Key: "junk", Kind: AuditReview}, "invalid audit marker key"},
		{"zero round key", AuditEvent{TaskID: "t", Key: "review/run=0", Kind: AuditReview, Round: 0}, "invalid audit marker key"},
		{"kind mismatch", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditMerge, PRNumber: 1}, "does not match marker key"},
		{"unknown kind", AuditEvent{TaskID: "t", Key: "reconcile/rev=9", Kind: "report", Round: 9}, "invalid audit kind"},
		{"review with pr", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1, PRNumber: 3}, "disagrees"},
		{"review with sha", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1, HeadSHA: auditFixtureSHA}, "disagrees"},
		{"review round mismatch", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 2}, "disagrees"},
		{"merge without pr", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
			HeadSHA: auditFixtureSHA}, "disagrees"},
		{"merge sha mismatch", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
			PRNumber: 7, HeadSHA: strings.Repeat("0", 40)}, "disagrees"},
		{"merge round", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
			PRNumber: 7, HeadSHA: auditFixtureSHA, Round: 3}, "disagrees"},
		{"merge unknown head placeholder", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=unknown", Kind: AuditMerge, PRNumber: 7}, ""},
		{"merge unknown head with sha", AuditEvent{TaskID: "t", Key: "merge/pr=7:head=unknown", Kind: AuditMerge,
			PRNumber: 7, HeadSHA: auditFixtureSHA}, "disagrees"},
		{"reconcile mismatch", AuditEvent{TaskID: "t", Key: "reconcile/rev=9", Kind: AuditReconcile, Round: 10}, "disagrees"},
		{"free-form decision", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Decision: "looks good to me"}, "invalid audit decision"},
		{"negative version", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1, Version: -1},
			"invalid audit event version"},
		{"legacy version with evidence", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Evidence: `{}`}, "no evidence"},
		{"prior version with evidence", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Evidence: `{"summary":"stale"}`, Version: AuditEventVersion - 1}, "current evidence version"},
		{"prior version metadata-only", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Version: AuditEventVersion - 1}, ""},
		{"scalar evidence", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Evidence: `"just text"`, Version: AuditEventVersion}, "JSON object"},
		{"broken evidence", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Evidence: `{"summary":`, Version: AuditEventVersion}, "JSON object"},
		{"oversize evidence", AuditEvent{TaskID: "t", Key: "review/run=1", Kind: AuditReview, Round: 1,
			Evidence: `{"summary":"` + strings.Repeat("a", maxAuditEvidenceRunes) + `"}`,
			Version:  AuditEventVersion}, "exceeds"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.event.validate()
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validate: %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// TestReservedCauseRefImmutable pins the reserved-ref contract: the pause
// cause ref is written only inside the creating pause transaction
// (NewReconcileAttention) and can never be rewritten through the update path, so
// the safe evidence stays tied to the exact attention revision.
func TestReservedCauseRefImmutable(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 10)
	seedAuditTask(t, db, "t-cause")
	if err := db.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task("t-cause")
		if err != nil {
			return err
		}
		task.State, task.ResumeState = Reconcile, Reviewing
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		// Binding the ref inside the creating transaction is the one
		// allowed write; it commits atomically with the attention row.
		refs := map[string]string{AttentionCauseRef: `{"v":2,"phase":"reviewing"}`}
		return tx.NewReconcileAttention(task, "paused", refs)
	}); err != nil {
		t.Fatalf("creating transaction with refs: %v", err)
	}
	bound, err := db.OpenAttention(ctx, "t-cause")
	if err != nil || bound.ExternalRefs[AttentionCauseRef] != `{"v":2,"phase":"reviewing"}` {
		t.Fatalf("bound ref = %+v, %v", bound.ExternalRefs, err)
	}
	if err := db.AttentionRef(ctx, bound.ID, AttentionCauseRef, `{"v":1}`); !errors.Is(err, ErrConflict) {
		t.Fatalf("cause ref rewrite = %v, want ErrConflict", err)
	}
	// Ordinary comment refs stay writable; the reserved ref is untouched.
	if err := db.AttentionRef(ctx, bound.ID, AttentionCommentRef, "12"); err != nil {
		t.Fatalf("comment ref update: %v", err)
	}
	again, err := db.OpenAttention(ctx, "t-cause")
	if err != nil || again.ExternalRefs[AttentionCauseRef] != `{"v":2,"phase":"reviewing"}` ||
		again.ExternalRefs[AttentionCommentRef] != "12" {
		t.Fatalf("refs after updates = %+v, %v", again.ExternalRefs, err)
	}
}

// TestTxResolvedRepliesSharesEnvelopeRead pins the transaction-scoped read
// the pause producers use: the reply history is visible to the envelope
// INSIDE the caller's transaction (satisfying the audit ReplySource), so the
// sanitized pause evidence can be bound atomically with the attention.
func TestTxResolvedRepliesSharesEnvelopeRead(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 10)
	seedAuditTask(t, db, "t-history")
	if err := db.Change(ctx, func(tx *Tx) error {
		task, err := tx.Task("t-history")
		if err != nil {
			return err
		}
		for _, reply := range []string{"older private reply", "newer private reply"} {
			if err := tx.NewAttention(task, NeedsInput, "question"); err != nil {
				return err
			}
			attention, err := tx.OpenAttention("t-history")
			if err != nil {
				return err
			}
			if err := tx.ResolveAttention(attention, "control_api", reply); err != nil {
				return err
			}
		}
		replies, err := tx.ResolvedReplies(ctx, "t-history", 10)
		if err != nil || len(replies) != 2 || replies[0] != "newer private reply" || replies[1] != "older private reply" {
			t.Fatalf("in-transaction replies = %v, %v", replies, err)
		}
		bounded, err := tx.ResolvedReplies(ctx, "t-history", 1)
		if err != nil || len(bounded) != 1 || bounded[0] != "newer private reply" {
			t.Fatalf("bounded in-transaction replies = %v, %v", bounded, err)
		}
		if open, err := tx.ResolvedReplies(ctx, "t-history", 0); open != nil || err != nil {
			t.Fatalf("zero limit = %v, %v", open, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// An open attention's prompt is never part of the reply history.
	if err := db.SetAttention(ctx, "t-history", Reviewing, Reconcile, AttentionReconcile, "open prompt text"); err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		replies, err := tx.ResolvedReplies(ctx, "t-history", 10)
		if err != nil || len(replies) != 2 || strings.Contains(strings.Join(replies, " "), "open prompt") {
			t.Fatalf("resolved replies after open attention = %v, %v", replies, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditEnqueueClaimFIFO(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	seedAuditReconcile(t, db, 4)

	evidence := `{"summary":"sanitized bounded evidence"}`
	fixtures := []AuditEvent{
		{TaskID: "t-audit", Key: "review/run=1", Kind: AuditReview, Round: 1, Decision: AuditApprove,
			Evidence: evidence, Version: AuditEventVersion},
		{TaskID: "t-audit", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
			PRNumber: 7, HeadSHA: auditFixtureSHA},
		{TaskID: "t-audit", Key: "reconcile/rev=4", Kind: AuditReconcile, Round: 4},
	}
	for _, event := range fixtures {
		if err := db.EnqueueAuditEvent(ctx, event); err != nil {
			t.Fatalf("enqueue %s: %v", event.Key, err)
		}
	}
	// Duplicate identity is idempotently ignored.
	if err := db.EnqueueAuditEvent(ctx, fixtures[1]); err != nil {
		t.Fatalf("duplicate enqueue: %v", err)
	}

	events, err := db.AuditEvents(ctx, 10)
	if err != nil {
		t.Fatalf("FIFO read: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("FIFO read = %d rows, want 3: %+v", len(events), events)
	}
	for i, event := range fixtures {
		if events[i].Key != event.Key || events[i].Kind != event.Kind || events[i].Round != event.Round ||
			events[i].Decision != event.Decision || events[i].Evidence != event.Evidence ||
			events[i].Version != event.Version {
			t.Fatalf("FIFO row %d = %+v, want %+v", i, events[i], event)
		}
	}
	for i := 1; i < len(events); i++ {
		if events[i-1].ID >= events[i].ID {
			t.Fatalf("FIFO order violated: %d then %d", events[i-1].ID, events[i].ID)
		}
	}

	// Claims come back in FIFO order with full metadata, each journaled and
	// retired in the same transaction.
	for i, event := range fixtures {
		claimed, ok, err := db.ClaimAuditEvent(ctx)
		if err != nil || !ok {
			t.Fatalf("claim %d: ok=%v, %v", i, ok, err)
		}
		if claimed.Key != event.Key || claimed.Evidence != event.Evidence || claimed.ID == 0 {
			t.Fatalf("claim %d = %+v, want %s", i, claimed, event.Key)
		}
		if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != len(fixtures)-i-1 {
			t.Fatalf("rows after claim %d = %d, %v", i, len(events), err)
		}
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("drained queue: ok=%v, %v", ok, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		for _, event := range fixtures {
			attempted, err := tx.AuditAttempted(event.TaskID, event.Key)
			if err != nil {
				return err
			}
			if !attempted {
				t.Fatalf("claim did not journal %s", event.Key)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAuditClaimedUncertainNeverRetriedAcrossRestart(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "audit.db")
	db, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	seedAuditTask(t, db, "t-audit")
	seedAuditReconcile(t, db, 2)
	first := AuditEvent{TaskID: "t-audit", Key: "review/run=1", Kind: AuditReview, Round: 1, Version: AuditEventVersion}
	second := AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=2", Kind: AuditReconcile, Round: 2}
	for _, event := range []AuditEvent{first, second} {
		if err := db.EnqueueAuditEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	// Claim the first milestone and simulate an uncertain POST outcome:
	// the process stops right here, with the identity journaled and the row
	// retired by the committed claim transaction.
	claimed, ok, err := db.ClaimAuditEvent(ctx)
	if err != nil || !ok || claimed.Key != first.Key {
		t.Fatalf("claim: %+v ok=%v %v", claimed, ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 25)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	events, err := reopened.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Key != second.Key {
		t.Fatalf("pending rows after uncertain restart: %+v, %v", events, err)
	}
	// The claimed identity is honored forever: claiming continues with the
	// next event, and re-enqueueing the claimed identity is silently
	// skipped so no sendable row can reappear.
	if _, ok, err := reopened.ClaimAuditEvent(ctx); err != nil || !ok || events[0].Key == "" {
		t.Fatalf("second claim: ok=%v, %v", ok, err)
	}
	if _, ok, err := reopened.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("drained: ok=%v, %v", ok, err)
	}
	if err := reopened.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted(first.TaskID, first.Key)
		if err != nil {
			return err
		}
		if !attempted {
			t.Fatal("uncertain milestone lost its journal entry")
		}
		return tx.EnqueueAuditEvent(first)
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = reopened.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("claimed identity re-enqueued: %+v, %v", events, err)
	}
}

func TestAuditClaimInsideAttemptedRefTransaction(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	event := AuditEvent{TaskID: "t-audit", Key: "review/run=1", Kind: AuditReview, Round: 1, Version: AuditEventVersion}
	if err := db.EnqueueAuditEvent(ctx, event); err != nil {
		t.Fatal(err)
	}

	// A caller composing the claim with its own attempted-ref write can
	// roll the whole thing back: neither the journal entry nor the retire
	// survives, so the milestone stays claimable.
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, ok, err := tx.ClaimAuditEvent(); err != nil || !ok {
			t.Fatalf("claim inside tx: ok=%v, %v", ok, err)
		}
		return errors.New("caller failure after claim")
	}); err == nil {
		t.Fatal("expected caller failure to roll back")
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("rollback lost the event: %+v, %v", events, err)
	}
	if attempted, err := func() (bool, error) {
		var attempted bool
		err := db.Change(ctx, func(tx *Tx) error {
			var err error
			attempted, err = tx.AuditAttempted(event.TaskID, event.Key)
			return err
		})
		return attempted, err
	}(); err != nil || attempted {
		t.Fatalf("rollback journaled the claim: attempted=%v, %v", attempted, err)
	}

	// Committing the composed transaction claims and retires atomically.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, ok, err := tx.ClaimAuditEvent()
		if err != nil || !ok {
			t.Fatalf("claim inside tx: ok=%v, %v", ok, err)
		}
		_, err = tx.Exec(`UPDATE tasks SET review_rounds=1 WHERE id=?`, event.TaskID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("composed claim did not retire: %+v, %v", events, err)
	}
}

func TestAuditClaimSkipsStaleHead(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	stale := AuditEvent{TaskID: "t-audit", Key: "review/run=9", Kind: AuditReview, Round: 9}
	fresh := AuditEvent{TaskID: "t-audit", Key: "review/run=10", Kind: AuditReview, Round: 10, Version: AuditEventVersion}
	// Simulate the only legacy anomaly that can leave a stale head: a row
	// whose identity was attempted before its row was written.
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO audit_comments(task_id,marker_key,claimed_at) VALUES (?,?,?)`,
			stale.TaskID, stale.Key, ns(time.Now().UTC())); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO audit_events
			(task_id,marker_key,kind,pr_number,head_sha,round,decision,evidence_json,version,created_at)
			VALUES ('t-audit','review/run=9','review',0,'',9,'','',0,1)`); err != nil {
			return err
		}
		return tx.EnqueueAuditEvent(fresh)
	}); err != nil {
		t.Fatal(err)
	}
	// The stale head is retired, never delivered; the fresh row is served.
	claimed, ok, err := db.ClaimAuditEvent(ctx)
	if err != nil || !ok || claimed.Key != fresh.Key {
		t.Fatalf("stale head not skipped: %+v ok=%v %v", claimed, ok, err)
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("stale row left pending: ok=%v, %v", ok, err)
	}
}

// Backlog beyond the removed global cap persists: the outbox has no global
// pending cap (bounded per-event evidence and bounded claim batches instead),
// so a sustained backlog never discards valid accepted milestones.
func TestAuditEnqueueBeyond256Persists(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	const backlog = 300 // > the removed 256 cap
	if err := db.Change(ctx, func(tx *Tx) error {
		for round := 1; round <= backlog; round++ {
			if err := tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-audit",
				Key: "review/run=" + itoa(round), Kind: AuditReview, Round: int64(round)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("fill backlog: %v", err)
	}
	// The bounded read serves bounded batches of the whole backlog FIFO.
	batch, err := db.AuditEvents(ctx, 50)
	if err != nil || len(batch) != 50 || batch[0].Key != "review/run=1" || batch[49].Key != "review/run=50" {
		t.Fatalf("bounded batch = %d rows, %v", len(batch), err)
	}
	// Every accepted milestone stays claimable, FIFO, exactly once.
	for round := 1; round <= backlog; round++ {
		claimed, ok, err := db.ClaimAuditEvent(ctx)
		if err != nil || !ok {
			t.Fatalf("claim %d: ok=%v, %v", round, ok, err)
		}
		if claimed.Key != "review/run="+itoa(round) {
			t.Fatalf("claim %d = %s, want review/run=%d", round, claimed.Key, round)
		}
	}
	if _, ok, err := db.ClaimAuditEvent(ctx); ok || err != nil {
		t.Fatalf("drained backlog: ok=%v, %v", ok, err)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for ; n > 0; n /= 10 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
	}
	return string(digits)
}

func TestAuditLookup(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	event := AuditEvent{TaskID: "t-audit", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
		PRNumber: 7, HeadSHA: auditFixtureSHA, Version: AuditEventVersion}
	if err := db.EnqueueAuditEvent(ctx, event); err != nil {
		t.Fatal(err)
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 {
		t.Fatalf("FIFO: %+v, %v", events, err)
	}
	got, err := db.AuditEvent(ctx, events[0].ID)
	if err != nil || got.Key != event.Key || got.PRNumber != 7 {
		t.Fatalf("lookup: %+v, %v", got, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		txGot, err := tx.AuditEvent(events[0].ID)
		if err != nil || txGot.HeadSHA != auditFixtureSHA {
			t.Fatalf("tx lookup: %+v, %v", txGot, err)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AuditEvent(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing lookup err = %v, want ErrNotFound", err)
	}
	// The outbox enforces the tasks foreign key: no task, no row.
	if err := db.EnqueueAuditEvent(ctx, AuditEvent{TaskID: "ghost", Key: "review/run=1",
		Kind: AuditReview, Round: 1}); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("ghost task enqueue err = %v, want foreign-key failure", err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 1 {
		t.Fatalf("ghost row created: %+v, %v", events, err)
	}
	if _, err := db.AuditEvents(ctx, 0); err == nil {
		t.Fatal("zero limit accepted")
	}
}

// TestAuditClaimMarkerConcurrentSharesJournal pins that the marker claim and
// the plain claim drain the same journal-gated queue without double delivery.
func TestAuditClaimMarkerConcurrentSharesJournal(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	const total = 12
	if err := db.Change(ctx, func(tx *Tx) error {
		for round := 1; round <= total; round++ {
			if err := tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-audit",
				Key: "review/run=" + itoa(round), Kind: AuditReview, Round: int64(round)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	const workers = 4
	var mu sync.Mutex
	claimed := map[string]bool{}
	var wg sync.WaitGroup
	for worker := 0; worker < workers; worker++ {
		wg.Add(1)
		go func(marker bool) {
			defer wg.Done()
			for {
				var event AuditEvent
				var ok bool
				var err error
				if marker {
					event, ok, err = db.ClaimAuditMarker(ctx)
				} else {
					event, ok, err = db.ClaimAuditEvent(ctx)
				}
				if err != nil {
					t.Errorf("concurrent claim: %v", err)
					return
				}
				if !ok {
					return
				}
				mu.Lock()
				if claimed[event.Key] {
					t.Errorf("concurrent claims delivered %s twice", event.Key)
				}
				claimed[event.Key] = true
				mu.Unlock()
			}
		}(worker%2 == 0)
	}
	wg.Wait()
	if len(claimed) != total {
		t.Fatalf("concurrent claims = %d distinct events, want %d", len(claimed), total)
	}
}

// TestAuditClaimMarkerReconcile pins the shared reconcile claim contract:
// exact open-attention revision/kind validation, legacy comment-ref honor,
// stale retirement without head-of-line blocking, and composition with the
// attention attempted ref in one transaction.
func TestAuditClaimMarkerReconcile(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")

	seedAuditReconcile(t, db, 7)
	attention := mustOpenAttention(t, ctx, db)
	enqueue := func(events ...AuditEvent) {
		t.Helper()
		for _, event := range events {
			if err := db.EnqueueAuditEvent(ctx, event); err != nil {
				t.Fatalf("enqueue %s: %v", event.Key, err)
			}
		}
	}
	review := AuditEvent{TaskID: "t-audit", Key: "review/run=1", Kind: AuditReview, Round: 1}
	merge := AuditEvent{TaskID: "t-audit", Key: "merge/pr=3:head=" + auditFixtureSHA, Kind: AuditMerge,
		PRNumber: 3, HeadSHA: auditFixtureSHA}
	match := AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=" + itoa(int(attention.Revision)),
		Kind: AuditReconcile, Round: attention.Revision}
	stale := AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=5", Kind: AuditReconcile, Round: 5}
	enqueue(stale, review, match, merge)

	// FIFO head first: the stale reconcile (revision mismatch) is retired
	// without delivery and without journaling, and the queue head moves on.
	claimed, ok, err := db.ClaimAuditMarker(ctx)
	if err != nil || !ok || claimed.Key != review.Key {
		t.Fatalf("claim past stale reconcile = %+v ok=%v, %v", claimed, ok, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-audit", stale.Key)
		if err != nil {
			return err
		}
		if attempted {
			t.Fatal("stale reconcile must not be journaled: no attempt was made")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// The matching reconcile claim composes with the attention attempted ref
	// in ONE transaction; rolling the caller's work back rolls the claim back.
	rolledBack := errors.New("caller failure")
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok || claimed.Key != match.Key {
			t.Fatalf("marker claim = %+v ok=%v, %v", claimed, ok, err)
		}
		attention, err := tx.OpenAttention("t-audit")
		if err != nil {
			return err
		}
		if attention.ExternalRefs == nil {
			attention.ExternalRefs = map[string]string{}
		}
		attention.ExternalRefs[AttentionCommentRef] = AttentionRefAttempted
		refs, err := encode(attention.ExternalRefs)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'`,
			refs, attention.ID); err != nil {
			return err
		}
		return rolledBack
	}); !errors.Is(err, rolledBack) {
		t.Fatalf("composed rollback err = %v", err)
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 2 || events[0].Key != match.Key {
		t.Fatalf("rollback must restore the claim: %+v, %v", events, err)
	}

	// Committed composition claims the reconcile milestone atomically with
	// the attempted ref; the following merge head is then served untouched.
	if err := db.Change(ctx, func(tx *Tx) error {
		claimed, ok, err := tx.ClaimAuditMarker()
		if err != nil || !ok || claimed.Key != match.Key {
			t.Fatalf("marker claim = %+v ok=%v, %v", claimed, ok, err)
		}
		attention, err := tx.OpenAttention("t-audit")
		if err != nil {
			return err
		}
		if attention.ExternalRefs == nil {
			attention.ExternalRefs = map[string]string{}
		}
		attention.ExternalRefs[AttentionCommentRef] = AttentionRefAttempted
		refs, err := encode(attention.ExternalRefs)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE attentions SET external_refs_json=? WHERE id=? AND status='open'`,
			refs, attention.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if claimed, ok, err = db.ClaimAuditMarker(ctx); err != nil || !ok || claimed.Key != merge.Key {
		t.Fatalf("claim after reconcile = %+v ok=%v, %v", claimed, ok, err)
	}
	if _, ok, err := db.ClaimAuditMarker(ctx); ok || err != nil {
		t.Fatalf("drained: ok=%v, %v", ok, err)
	}

	// A reconcile identity whose attention already carries a comment ref
	// (the HITL receiver won the race, legacy shape included) is honored:
	// journaled without a second delivery.
	second := AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=" + itoa(int(attention.Revision)),
		Kind: AuditReconcile, Round: attention.Revision}
	enqueue(second)
	if claimed, ok, err = db.ClaimAuditMarker(ctx); err != nil || ok {
		t.Fatalf("attempted reconcile delivered again: %+v ok=%v, %v", claimed, ok, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		attempted, err := tx.AuditAttempted("t-audit", second.Key)
		if err != nil {
			return err
		}
		if !attempted {
			t.Fatal("ref-honored reconcile identity must be journaled: no second claim")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// A reconcile milestone for a task with a non-reconcile open attention
	// (wrong kind) is stale too: retired, never delivered.
	if err := db.Change(ctx, func(tx *Tx) error {
		attention, err := tx.OpenAttention("t-audit")
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "control", "/resume")
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetAttention(ctx, "t-audit", Reconcile, NeedsInput, "needs_input", "question"); err != nil {
		t.Fatal(err)
	}
	enqueue(AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=1", Kind: AuditReconcile, Round: 1},
		AuditEvent{TaskID: "t-audit", Key: "review/run=2", Kind: AuditReview, Round: 2})
	if claimed, ok, err = db.ClaimAuditMarker(ctx); err != nil || !ok || claimed.Key != "review/run=2" {
		t.Fatalf("wrong-kind reconcile not skipped: %+v ok=%v, %v", claimed, ok, err)
	}
}

func mustOpenAttention(t *testing.T, ctx context.Context, db *Store) Attention {
	t.Helper()
	var attention Attention
	if err := db.Change(ctx, func(tx *Tx) error {
		var err error
		attention, err = tx.OpenAttention("t-audit")
		return err
	}); err != nil {
		t.Fatalf("open attention: %v", err)
	}
	return attention
}

func TestExactReconcileClaimSharesJournalAcrossReopen(t *testing.T) {
	for _, first := range []string{"HITL", "FIFO", "legacy-ref"} {
		t.Run(first, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "audit.db")
			db, err := Open(path, 25)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			seedAuditTask(t, db, "t-audit")
			seedAuditReconcile(t, db, 7)
			const taskID = "t-audit"
			event := AuditEvent{TaskID: taskID, Key: "reconcile/rev=7", Kind: AuditReconcile, Round: 7}
			unrelated := AuditEvent{TaskID: taskID, Key: "review/run=1", Kind: AuditReview, Round: 1}
			if err := db.EnqueueAuditEvent(ctx, unrelated); err != nil {
				t.Fatal(err)
			}

			tryExact := func(db *Store, revision int64, want bool, rollback error) error {
				return db.Change(ctx, func(tx *Tx) error {
					got, err := tx.ClaimReconcileAuditMarker(taskID, revision)
					if err != nil {
						return err
					}
					if got != want {
						t.Errorf("claim revision %d = %v, want %v", revision, got, want)
					}
					if !got {
						return nil
					}
					_, err = tx.Exec(`UPDATE attentions SET external_refs_json='{"github_comment":"attempted"}'
						WHERE task_id=? AND status='open'`, taskID)
					if err != nil {
						return err
					}
					return rollback
				})
			}
			if err := tryExact(db, 6, false, nil); err != nil {
				t.Fatal(err)
			}

			if first == "HITL" {
				rollback := errors.New("abort attempted ref transaction")
				if err := tryExact(db, 7, true, rollback); !errors.Is(err, rollback) {
					t.Fatalf("rollback result = %v", err)
				}
				if ref := mustOpenAttention(t, ctx, db).ExternalRefs[AttentionCommentRef]; ref != "" {
					t.Fatalf("rollback retained ref %q", ref)
				}
				if err := tryExact(db, 7, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			if first == "legacy-ref" {
				attention := mustOpenAttention(t, ctx, db)
				if err := db.AttentionRef(ctx, attention.ID, AttentionCommentRef, "123"); err != nil {
					t.Fatal(err)
				}
			}
			if err := db.EnqueueAuditEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			if first != "legacy-ref" {
				if err := tryExact(db, 7, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			if claimed, ok, err := db.ClaimAuditMarker(ctx); err != nil || !ok || claimed.Key != unrelated.Key {
				t.Fatalf("exact claim touched the unrelated FIFO head: %+v, %v, %v", claimed, ok, err)
			}
			if claimed, ok, err := db.ClaimAuditMarker(ctx); err != nil || ok != (first == "FIFO") ||
				(ok && claimed.Key != event.Key) {
				t.Fatalf("FIFO reconcile claim: %+v, %v, %v", claimed, ok, err)
			}

			// Stop before recording any POST result, then verify both paths
			// continue to suppress duplicate writes after a fresh Store open.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(path, 25)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			if err := tryExact(reopened, 7, false, nil); err != nil {
				t.Fatal(err)
			}
			if err := reopened.EnqueueAuditEvent(ctx, event); err != nil {
				t.Fatal(err)
			}
			if events, err := reopened.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
				t.Fatalf("uncertain attempt requeued after reopening: %+v, %v", events, err)
			}
		})
	}
}

func TestExactReconcileClaimRacesFIFO(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	seedAuditReconcile(t, db, 7)
	event := AuditEvent{TaskID: "t-audit", Key: "reconcile/rev=7", Kind: AuditReconcile, Round: 7}

	type result struct {
		claimed bool
		err     error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	go func() {
		<-start
		var claimed bool
		err := db.Change(ctx, func(tx *Tx) error {
			var err error
			claimed, err = tx.ClaimReconcileAuditMarker(event.TaskID, event.Round)
			if err != nil || !claimed {
				return err
			}
			_, err = tx.Exec(`UPDATE attentions SET external_refs_json='{"github_comment":"attempted"}'
				WHERE task_id=? AND status='open'`, event.TaskID)
			return err
		})
		results <- result{claimed, err}
	}()
	go func() {
		<-start
		if err := db.EnqueueAuditEvent(ctx, event); err != nil {
			results <- result{err: err}
			return
		}
		_, claimed, err := db.ClaimAuditMarker(ctx)
		results <- result{claimed, err}
	}()
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.claimed == second.claimed {
		t.Fatalf("wanted exactly one claimant: %+v %+v", first, second)
	}
}

// TestTxEnqueueAuditEventJoinsCallerTransaction pins the composition
// contract the terminal merged transition relies on (issue #224): the
// transaction-aware enqueue commits or rolls back together with the
// caller's other writes, keeps a pending duplicate idempotent, and silently
// skips an identity the claim journal already holds.
func TestTxEnqueueAuditEventJoinsCallerTransaction(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	merge := AuditEvent{TaskID: "t-audit", Key: "merge/pr=7:head=" + auditFixtureSHA, Kind: AuditMerge,
		PRNumber: 7, HeadSHA: auditFixtureSHA, Evidence: "{}", Version: AuditEventVersion}

	// The milestone joins the caller's other writes on commit.
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`UPDATE tasks SET state='merged' WHERE id='t-audit'`); err != nil {
			return err
		}
		return tx.EnqueueAuditEvent(merge)
	}); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.QueryRow(`SELECT state FROM tasks WHERE id='t-audit'`).Scan(&state)
	}); err != nil {
		t.Fatal(err)
	}
	if state != Merged {
		t.Fatalf("task state = %q, want %q", state, Merged)
	}
	events, err := db.AuditEvents(ctx, 10)
	if err != nil || len(events) != 1 || events[0].Key != merge.Key || events[0].Version != AuditEventVersion ||
		events[0].PRNumber != 7 || events[0].HeadSHA != auditFixtureSHA {
		t.Fatalf("committed outbox = %+v, %v", events, err)
	}

	// A caller rollback discards the milestone together with the rest of the
	// transaction: no partial audit write survives.
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-audit", Kind: AuditReview, Key: "review/run=1",
			Round: 1, Evidence: "{}", Version: AuditEventVersion}); err != nil {
			return err
		}
		return errors.New("caller rollback")
	}); err == nil {
		t.Fatal("expected the caller error to fail the transaction")
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 1 {
		t.Fatalf("rolled-back outbox = %+v, %v", events, err)
	}

	// A pending duplicate is idempotently ignored inside a transaction.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.EnqueueAuditEvent(merge)
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 1 {
		t.Fatalf("duplicate-pending outbox = %+v, %v", events, err)
	}

	// An identity the claim journal already holds is silently skipped.
	if _, ok, err := db.ClaimAuditEvent(ctx); err != nil || !ok {
		t.Fatalf("claim merge milestone: ok=%v, %v", ok, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.EnqueueAuditEvent(merge)
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("attempted-identity outbox = %+v, %v", events, err)
	}

	// The isolated savepoint helper preserves the enqueue cause and undoes a
	// partially inserted row without aborting the surrounding transition.
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`CREATE TRIGGER reject_audit_fixture AFTER INSERT ON audit_events
			BEGIN SELECT RAISE(FAIL, 'fixture insert rejected'); END`); err != nil {
			return err
		}
		err := tx.EnqueueAuditEventIsolated(AuditEvent{TaskID: "t-audit", Kind: AuditReview,
			Key: "review/run=2", Round: 2, Evidence: "{}", Version: AuditEventVersion})
		if err == nil || !strings.Contains(err.Error(), "fixture insert rejected") {
			t.Fatalf("isolated enqueue error = %v, want the trigger failure", err)
		}
		_, err = tx.Exec(`UPDATE tasks SET title='merged-despite-audit-failure' WHERE id='t-audit'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("isolated failure left outbox rows: %+v, %v", events, err)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`DROP TRIGGER reject_audit_fixture`); err != nil {
			return err
		}
		var title string
		if err := tx.QueryRow(`SELECT title FROM tasks WHERE id='t-audit'`).Scan(&title); err != nil {
			return err
		}
		if title != "merged-despite-audit-failure" {
			t.Fatalf("companion write did not survive the isolated failure: %q", title)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// On success the isolated enqueue behaves like the plain one.
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.EnqueueAuditEventIsolated(AuditEvent{TaskID: "t-audit", Kind: AuditReview,
			Key: "review/run=3", Round: 3, Evidence: "{}", Version: AuditEventVersion})
	}); err != nil {
		t.Fatal(err)
	}
	if events, err = db.AuditEvents(ctx, 10); err != nil || len(events) != 1 || events[0].Key != "review/run=3" {
		t.Fatalf("isolated success outbox = %+v, %v", events, err)
	}
}
