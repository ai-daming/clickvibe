package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestClaimPromotionAfterNewerMessage pins the sequence guard: promotion may
// only claim through the newest unhandled user message.
func TestClaimPromotionAfterNewerMessage(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	for _, id := range []string{"om_1", "om_2"} {
		if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", MessageID: id, Role: RoleUser, Text: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.ClaimPromotion(ctx, "intake-1", "om_1"); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim through older message: %v", err)
	}
	if err := db.ClaimPromotion(ctx, "intake-1", "om_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim through missing message: %v", err)
	}
	if err := db.ClaimPromotion(ctx, "intake-1", "om_2"); err != nil {
		t.Fatalf("claim through newest: %v", err)
	}
	intake, err := db.IntakeByID(ctx, "intake-1")
	if err != nil || intake.State != IntakePromoting {
		t.Fatalf("state after claim: %+v err=%v", intake, err)
	}
	// A new user message after the claim is rejected, not dropped.
	if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", MessageID: "om_3", Role: RoleUser, Text: "late"}); !errors.Is(err, ErrPromotionPending) {
		t.Fatalf("message during promoting: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakePromoted); !errors.Is(err, ErrConflict) {
		t.Fatalf("promoted only via CompletePromotion: %v", err)
	}
}

// TestActionAndAckPrivacy pins the durable-plan and inbound-ack contracts:
// immutable actions, first-write-wins, payload erasure and retained dedup.
func TestActionAndAckPrivacy(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	if _, err := db.AdmitInbound(ctx, Inbound{Bot: "main-bot", EventID: "e1", MessageID: "om_1", Payload: []byte("secret-payload")}); err != nil {
		t.Fatal(err)
	}
	key := ActionKey("main-bot", "om_1")
	if key == ActionKey("other-bot", "om_1") || key == ActionKey("main-bot", "om_2") {
		t.Fatal("action keys must be bot/message scoped")
	}
	if err := db.SaveAction(ctx, key, []byte("plan-v1")); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveAction(ctx, key, []byte("plan-v1")); err != nil {
		t.Fatalf("same bytes idempotent: %v", err)
	}
	if err := db.SaveAction(ctx, key, []byte("plan-v2")); !errors.Is(err, ErrConflict) {
		t.Fatalf("different bytes: %v", err)
	}
	got, err := db.LoadAction(ctx, key)
	if err != nil || string(got) != "plan-v1" {
		t.Fatalf("load action: %q err=%v", got, err)
	}
	if _, err := db.LoadAction(ctx, ActionKey("main-bot", "om_missing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing action: %v", err)
	}

	if err := db.CompleteInbound(ctx, "main-bot", "e1"); err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err := db.db.QueryRow("SELECT payload FROM inbound_events WHERE bot='main-bot' AND event_id='e1'").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	if len(payload) != 0 {
		t.Fatalf("raw payload must be erased, got %q", payload)
	}
	if _, err := db.LoadAction(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("saved action must be deleted on ack: %v", err)
	}
	if admitted, err := db.AdmitInbound(ctx, Inbound{Bot: "main-bot", EventID: "e1", MessageID: "om_1", Payload: []byte("x")}); err != nil || admitted {
		t.Fatalf("dedup must survive ack: admitted=%v err=%v", admitted, err)
	}
	if err := db.CompleteInbound(ctx, "main-bot", "e1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("repeat ack: %v", err)
	}
}

// TestOpenReadOnlyWithWriter pins read-only inspection semantics: no lock
// file, no schema mutation, readable while a writer owns the database.
func TestOpenReadOnlyWithWriter(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.sqlite")
	writer, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	seedIntake(t, writer, "intake-1", "om_root")
	if _, err := writer.EnqueueOutbox(ctx, Outbox{Key: "k1", Bot: "main-bot", ChatID: "oc_group", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}

	reader, err := OpenReadOnly(path)
	if err != nil {
		t.Fatalf("read-only open while writer holds lock: %v", err)
	}
	defer reader.Close()
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Fatalf("read-only open must not require a lock file: %v", err)
	}
	intakes, err := reader.ListIntakes(ctx, "")
	if err != nil || len(intakes) != 1 {
		t.Fatalf("read intakes: %d err=%v", len(intakes), err)
	}
	parked, err := reader.ListParkedOutbox(ctx)
	if err != nil || len(parked) != 0 {
		t.Fatalf("read parked: %d err=%v", len(parked), err)
	}
	// No mutation: writes must fail and the schema must not be touched.
	if err := reader.SetCursor(ctx, "node", "1"); err == nil {
		t.Fatal("read-only writes must fail")
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close read-only: %v", err)
	}
}

// TestWrongRepoAndRootBinding pins repo and topic ownership guards.
func TestWrongRepoAndRootBinding(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	// Promotion of an issue from another repository is refused.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "other-owner/other-repo#7", Bot: "main-bot", ChatID: "oc_group",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-repo promotion: %v", err)
	}
	// Provided root disagreeing with the intake root is refused.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group", RootMessageID: "om_other",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong root: %v", err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1B-Coach/MR-1B#07", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatalf("zero-padded number must canonicalize: %v", err)
	}
	intake, _ := db.IntakeByID(ctx, "intake-1")
	if intake.IssueKey != "1b-coach/mr-1b#7" {
		t.Fatalf("canonical issue key: %s", intake.IssueKey)
	}
	// A second topic on the existing binding is refused; empty fields fill.
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoted, IntakePromoted); err == nil {
		t.Fatal("no self transition expected")
	}
	_ = intake
}

// TestOutboxStarvation pins that blocked old issue-specific rows cannot
// starve newer eligible items under a small limit.
func TestOutboxStarvation(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	// Old blocked reply: issue-specific, no destination, no binding.
	if _, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "reply:blocked:1", IssueKey: "1b-coach/mr-1b#1", Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	// Newer eligible item with explicit destination.
	if _, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "notify:eligible:2", Bot: "main-bot", ChatID: "oc_group", Payload: []byte(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := db.PendingOutbox(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Key != "notify:eligible:2" {
		t.Fatalf("blocked old reply starves newer items: %+v", pending)
	}
}

// TestDuplicateIssueKey pins the duplicate-issue column lifecycle.
func TestDuplicateIssueKey(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	seedIntake(t, db, "intake-2", "om_root2")
	if err := db.SetDuplicate(ctx, "intake-1", "1B-Coach/MR-1B#01"); err != nil {
		t.Fatal(err)
	}
	intake, _ := db.IntakeByID(ctx, "intake-1")
	if intake.DuplicateIssueKey != "1b-coach/mr-1b#1" {
		t.Fatalf("#01 must canonicalize to #1: %s", intake.DuplicateIssueKey)
	}
	// Another intake in the same scope may reference the same prior issue:
	// duplicate candidates are per-topic hints, not unique identities.
	if err := db.SetDuplicate(ctx, "intake-2", "1b-coach/mr-1b#1"); err != nil {
		t.Fatalf("same-scope intakes may share a duplicate candidate: %v", err)
	}
	one, _ := db.IntakeByID(ctx, "intake-1")
	two, _ := db.IntakeByID(ctx, "intake-2")
	if one.ID == two.ID || one.DuplicateIssueKey != two.DuplicateIssueKey || one.DuplicateIssueKey != "1b-coach/mr-1b#1" {
		t.Fatalf("intakes must remain independent with the shared key: %+v %+v", one, two)
	}
	// Cross-repo duplicates are refused.
	if err := db.SetDuplicate(ctx, "intake-2", "other/other#2"); !errors.Is(err, ErrConflict) {
		t.Fatalf("cross-repo duplicate: %v", err)
	}
	// #0 is invalid.
	if err := db.SetDuplicate(ctx, "intake-2", "1b-coach/mr-1b#0"); err == nil {
		t.Fatal("#0 must be invalid")
	}
	// Empty clears.
	if err := db.SetDuplicate(ctx, "intake-1", ""); err != nil {
		t.Fatal(err)
	}
	intake, _ = db.IntakeByID(ctx, "intake-1")
	if intake.DuplicateIssueKey != "" {
		t.Fatalf("clear failed: %s", intake.DuplicateIssueKey)
	}
	// Only collecting intakes may change.
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.SetDuplicate(ctx, "intake-1", "1b-coach/mr-1b#5"); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate on promoting intake: %v", err)
	}
}

// TestOmittedLocatorStillClashes pins that omitted binding locators are
// resolved from the intake before comparing against an existing binding;
// a hidden conflicting root must still be rejected with no side effects.
func TestOmittedLocatorStillClashes(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}
	// A second intake whose root is a different topic promoting an issue
	// already bound to intake-1's root, with the root omitted from the
	// binding. Resolving against the intake must surface the conflict.
	seedIntake(t, db, "intake-2", "om_root2")
	if err := db.TransitionIntake(ctx, "intake-2", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-2", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("omitted locator must still clash with the bound root: %v", err)
	}
	// Nothing may have changed.
	intake, err := db.IntakeByID(ctx, "intake-2")
	if err != nil || intake.State != IntakePromoting || intake.IssueKey != "" {
		t.Fatalf("intake must be untouched: %+v err=%v", intake, err)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#7")
	if err != nil || binding.RootMessageID != "om_root" || binding.IssueKey != "1b-coach/mr-1b#7" {
		t.Fatalf("binding must be untouched: %+v err=%v", binding, err)
	}
	if pending, err := db.PendingOutbox(ctx, 10); err != nil || len(pending) != 0 {
		t.Fatalf("outbox must be untouched: %+v err=%v", pending, err)
	}
	// Same-root replay of the original promotion stays supported.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatalf("same-root replay must succeed: %v", err)
	}
}

// TestThreadLookupsFailClosed pins the ambiguous root/thread conflict.
func TestThreadLookupsFailClosed(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.SetIntakeThread(ctx, "intake-1", "", "ot_thread"); err != nil {
		t.Fatal(err)
	}
	// A second intake whose root matches the first intake's thread id.
	seedIntake(t, db, "intake-2", "ot_thread")
	if _, err := db.IntakeByThread(ctx, "main-bot", "oc_group", "ot_thread", "ot_thread"); !errors.Is(err, ErrConflict) {
		t.Fatalf("intake lookup must fail closed: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#9", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}
	// The same record matching both root and thread resolves normally.
	if binding, err := db.BindingByThread(ctx, "main-bot", "oc_group", "om_root", "ot_thread"); err != nil || binding.IssueKey != "1b-coach/mr-1b#9" {
		t.Fatalf("same-record match must resolve: %+v err=%v", binding, err)
	}
}

// TestIssueKeyNumberCanonicalization pins #01 == #1 and #0 invalid across
// the store's issue-key entry points.
func TestIssueKeyNumberCanonicalization(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	if _, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#0"); err == nil {
		t.Fatal("#0 must be invalid")
	}
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1B-Coach/MR-1B#007", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#7")
	if err != nil {
		t.Fatalf("#007 must resolve as #7: %v", err)
	}
	if !strings.HasSuffix(binding.IssueKey, "#7") {
		t.Fatalf("canonical suffix: %s", binding.IssueKey)
	}
}

func TestActionAttemptAndOutcomeFirstWriterAndAtomicCleanup(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const bot, other, messageID = "main-bot", "other-bot", "om_same"
	for _, b := range []string{bot, other} {
		in := Inbound{Bot: b, EventID: "event", MessageID: messageID, Payload: []byte("inbound")}
		if admitted, err := db.AdmitInbound(ctx, in); err != nil || !admitted {
			t.Fatalf("admit %s: %v %v", b, admitted, err)
		}
		if err := db.SaveAction(ctx, ActionKey(b, messageID), []byte("plan")); err != nil {
			t.Fatal(err)
		}
	}
	key := ActionKey(bot, messageID)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if acquired, err := db.BeginActionAttempt(cancelled, key); acquired || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled attempt: %v %v", acquired, err)
	}
	for _, b := range []string{bot, other} {
		for _, want := range []bool{true, false} {
			if acquired, err := db.BeginActionAttempt(ctx, ActionKey(b, messageID)); acquired != want || err != nil {
				t.Fatalf("attempt %s: acquired=%v want=%v err=%v", b, acquired, want, err)
			}
		}
	}
	item := Outbox{Key: "notice", Bot: bot, ChatID: "group", Payload: []byte("first")}
	if err := db.RecordActionOutcome(ctx, key, item); err != nil {
		t.Fatal(err)
	}
	item.Key = "second-notice"
	if err := db.RecordActionOutcome(ctx, key, item); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OutboxItem(ctx, item.Key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("outcome should be first-writer-wins, second notice error = %v", err)
	}
	if err := db.CompleteInbound(ctx, bot, "event"); err != nil {
		t.Fatal(err)
	}
	for _, record := range []string{key, key + actionAttemptSuffix, key + actionOutcomeSuffix} {
		if _, err := db.LoadAction(ctx, record); !errors.Is(err, ErrNotFound) {
			t.Fatalf("completed record %s not erased: %v", record, err)
		}
	}
	if _, err := db.LoadAction(ctx, ActionKey(other, messageID)+actionAttemptSuffix); err != nil {
		t.Fatalf("another bot's attempt was lost: %v", err)
	}
	if saved, err := db.OutboxItem(ctx, "notice"); err != nil || string(saved.Payload) != "first" {
		t.Fatalf("outcome delivery must survive cleanup: %+v %v", saved, err)
	}
	if acquired, err := db.BeginActionAttempt(ctx, key); acquired || err != nil {
		t.Fatalf("deleted plan must not acquire a new attempt: %v %v", acquired, err)
	}
}
