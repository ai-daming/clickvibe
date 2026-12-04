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

func TestAuditEnqueueClaimFIFO(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")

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

func TestAuditEnqueueOvercap(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t, 25)
	seedAuditTask(t, db, "t-audit")
	if err := db.Change(ctx, func(tx *Tx) error {
		for round := 1; round <= maxAuditPending; round++ {
			if err := tx.EnqueueAuditEvent(AuditEvent{TaskID: "t-audit",
				Key: "review/run=" + itoa(round), Kind: AuditReview, Round: int64(round)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("fill to cap: %v", err)
	}
	over := AuditEvent{TaskID: "t-audit", Key: "review/run=" + itoa(maxAuditPending+1), Kind: AuditReview,
		Round: int64(maxAuditPending + 1)}
	if err := db.EnqueueAuditEvent(ctx, over); !errors.Is(err, ErrAuditOvercap) {
		t.Fatalf("overcap err = %v, want ErrAuditOvercap", err)
	}
	// Freeing one slot (claim) makes room again; the cap counts pending rows.
	if _, ok, err := db.ClaimAuditEvent(ctx); err != nil || !ok {
		t.Fatalf("claim under cap: ok=%v, %v", ok, err)
	}
	if err := db.EnqueueAuditEvent(ctx, over); err != nil {
		t.Fatalf("enqueue after claim: %v", err)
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

func TestAuditConcurrentClaims(t *testing.T) {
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
		go func() {
			defer wg.Done()
			for {
				event, ok, err := db.ClaimAuditEvent(ctx)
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
		}()
	}
	wg.Wait()
	if len(claimed) != total {
		t.Fatalf("concurrent claims = %d distinct events, want %d", len(claimed), total)
	}
}
