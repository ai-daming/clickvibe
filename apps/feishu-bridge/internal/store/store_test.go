package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

// seedIntake creates a collecting intake owned by requester in one chat.
func seedIntake(t *testing.T, db *Store, id, root string) *Intake {
	t.Helper()
	intake, err := db.CreateIntake(context.Background(), Intake{
		ID:              id,
		Bot:             "main-bot",
		ChatID:          "oc_group",
		Repo:            "1B-Coach/MR-1b",
		RootMessageID:   root,
		RequesterOpenID: "ou_requester",
	})
	if err != nil {
		t.Fatal(err)
	}
	return intake
}

func TestInboundDedupAndPendingOrder(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	admit := func(bot, event, message string) bool {
		t.Helper()
		ok, err := db.AdmitInbound(ctx, Inbound{
			Bot: bot, EventID: event, MessageID: message,
			Payload: []byte(fmt.Sprintf(`{"event":%q}`, event)),
		})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !admit("main-bot", "e1", "om_1") {
		t.Fatal("first admission must succeed")
	}
	if admit("main-bot", "e1", "om_1") {
		t.Fatal("duplicate event id must be rejected")
	}
	if admit("main-bot", "e2", "om_1") {
		t.Fatal("duplicate message id must be rejected")
	}
	if !admit("other-bot", "e1", "om_1") {
		t.Fatal("same ids under another bot are a distinct event")
	}
	if !admit("main-bot", "e2", "om_2") {
		t.Fatal("new event must be admitted")
	}

	if _, err := db.AdmitInbound(ctx, Inbound{Bot: "main-bot", EventID: "e3"}); err == nil {
		t.Fatal("admission without message id must fail")
	}
	if _, err := db.AdmitInbound(ctx, Inbound{Bot: "main-bot", EventID: "e3", MessageID: "om_3"}); err == nil {
		t.Fatal("admission without payload must fail")
	}

	pending, err := db.PendingInbound(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 3 {
		t.Fatalf("pending count: got %d, want 3", len(pending))
	}
	if pending[0].EventID != "e1" || pending[1].EventID != "e1" || pending[2].EventID != "e2" {
		t.Fatalf("pending must be oldest first: %+v", pending)
	}
	if string(pending[0].Payload) != `{"event":"e1"}` {
		t.Fatalf("durable payload lost: %q", pending[0].Payload)
	}

	if err := db.CompleteInbound(ctx, "main-bot", "e1"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteInbound(ctx, "main-bot", "e1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double completion: got %v", err)
	}
	pending, err = db.PendingInbound(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending after completion: got %d", len(pending))
	}
	if admit("main-bot", "e1", "om_1") {
		t.Fatal("completed events must keep deduplicating")
	}
	if _, err := db.PendingInbound(ctx, 0); err == nil {
		t.Fatal("non-positive limit must fail")
	}
}

// TestAdmitInboundObservedAtomicEvidence is the issue #417 review F6 store
// contract: admission and its topic-timeline evidence commit or roll back
// together in one Change transaction. A failed evidence insert leaves neither
// an inbox row nor evidence behind, so the redelivery Feishu already performs
// re-admits both atomically. One observation instant stamps both rows; the
// normalized server time and both aliases ride along. Alias-free observations
// keep the original admission behavior, a repeated event ID for a different
// message invents no observation, and a matching duplicate repairs evidence a
// legacy two-step admission lost — preserving the stored admission instant,
// never rewriting an existing observation and never re-enqueuing a completed
// event.
func TestAdmitInboundObservedAtomicEvidence(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const bot = "main-bot"

	countEvidence := func(messageID string) int {
		t.Helper()
		var n int
		if err := db.Change(ctx, func(tx *Tx) error {
			return tx.QueryRow("SELECT count(*) FROM topic_messages WHERE bot=? AND message_id=?", bot, messageID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	countInbox := func(eventID string) int {
		t.Helper()
		var n int
		if err := db.Change(ctx, func(tx *Tx) error {
			return tx.QueryRow("SELECT count(*) FROM inbound_events WHERE bot=? AND event_id=?", bot, eventID).Scan(&n)
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	execSQL := func(statement string) {
		t.Helper()
		if err := db.Change(ctx, func(tx *Tx) error {
			_, err := tx.Exec(statement)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Alias-free observations keep the original admission behavior: no
	// evidence row, and identity mismatches fail validation without
	// admitting anything.
	aliasFree := &TopicMessage{Bot: bot, ChatID: "oc_chat", MessageID: "om_af"}
	if ok, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-af", MessageID: "om_af", Payload: []byte("{}")}, aliasFree); err != nil || !ok {
		t.Fatalf("alias-free admission = %v, %v", ok, err)
	}
	if n := countEvidence("om_af"); n != 0 {
		t.Fatalf("alias-free admission recorded %d evidence rows", n)
	}
	mismatch := &TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", MessageID: "om_other"}
	if _, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-af2", MessageID: "om_af2", Payload: []byte("{}")}, mismatch); err == nil {
		t.Fatal("observation identity mismatch must fail validation")
	}
	if n := countInbox("e-af2"); n != 0 {
		t.Fatalf("rejected observation admitted an inbox row: %d", n)
	}

	// The atomic success path: one observation instant on both rows, the
	// normalized server time and both aliases preserved.
	remote := time.UnixMilli(1700000000000)
	ok, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-ok", MessageID: "om_ok", Payload: []byte("{}")},
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_root", ThreadID: "om_thread", MessageID: "om_ok", Source: "inbound", RemoteCreatedAt: remote})
	if err != nil || !ok {
		t.Fatalf("atomic admission = %v, %v", ok, err)
	}
	var inboxAt, evidenceAt, evidenceRemote int64
	var rootID, threadID, source string
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.QueryRow("SELECT created_at FROM inbound_events WHERE bot=? AND event_id=?", bot, "e-ok").Scan(&inboxAt); err != nil {
			return err
		}
		return tx.QueryRow("SELECT created_at, remote_created_at, root_id, thread_id, source FROM topic_messages WHERE bot=? AND message_id=?",
			bot, "om_ok").Scan(&evidenceAt, &evidenceRemote, &rootID, &threadID, &source)
	}); err != nil {
		t.Fatal(err)
	}
	if inboxAt == 0 || inboxAt != evidenceAt {
		t.Fatalf("observation instants diverged: inbox=%d evidence=%d", inboxAt, evidenceAt)
	}
	if evidenceRemote != remote.UnixMilli() || rootID != "om_root" || threadID != "om_thread" || source != "inbound" {
		t.Fatalf("evidence facts lost: remote=%d %q %q %q", evidenceRemote, rootID, threadID, source)
	}

	// An injected evidence write failure rolls BOTH writes back and returns
	// the classified bounded cause; the redelivery then persists both once.
	execSQL(`CREATE TRIGGER fail_f6_evidence BEFORE INSERT ON topic_messages
		WHEN NEW.message_id = 'om_rb'
		BEGIN SELECT RAISE(ABORT, 'private multiline
trigger text'); END`)
	_, err = db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-rb", MessageID: "om_rb", Payload: []byte("{}")},
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", ThreadID: "om_t", MessageID: "om_rb", Source: "inbound", RemoteCreatedAt: remote})
	execSQL("DROP TRIGGER fail_f6_evidence")
	if err == nil {
		t.Fatal("injected evidence failure must fail admission")
	}
	if cause := RootReactionPersistenceCause(err); cause != "constraint violation" || strings.ContainsAny(cause, "\n") || strings.Contains(cause, "private") {
		t.Fatalf("admission failure cause not bounded and redacted: %q", cause)
	}
	if n := countInbox("e-rb"); n != 0 {
		t.Fatalf("failed admission left %d inbox rows", n)
	}
	if n := countEvidence("om_rb"); n != 0 {
		t.Fatalf("failed admission left %d evidence rows", n)
	}
	if ok, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-rb", MessageID: "om_rb", Payload: []byte("{}")},
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", ThreadID: "om_t", MessageID: "om_rb", Source: "inbound", RemoteCreatedAt: remote}); err != nil || !ok {
		t.Fatalf("redelivery after recovery = %v, %v", ok, err)
	}
	if n := countEvidence("om_rb"); n != 1 {
		t.Fatalf("recovered redelivery recorded %d evidence rows", n)
	}

	// A repeated event ID for a different message invents no observation and
	// admits nothing.
	if ok, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-ok", MessageID: "om_ok_b", Payload: []byte("{}")},
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", ThreadID: "om_t", MessageID: "om_ok_b", Source: "inbound", RemoteCreatedAt: remote}); err != nil || ok {
		t.Fatalf("reused event ID for another message = %v, %v", ok, err)
	}
	if n := countEvidence("om_ok_b"); n != 0 {
		t.Fatalf("reused event ID invented evidence: %d rows", n)
	}
	// A duplicate by message ID under a new event ID invents no observation.
	if ok, err := db.AdmitInboundObserved(ctx, Inbound{Bot: bot, EventID: "e-ok-new", MessageID: "om_ok", Payload: []byte("{}")},
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", ThreadID: "om_t", MessageID: "om_ok", Source: "inbound", RemoteCreatedAt: remote}); err != nil || ok {
		t.Fatalf("duplicate message ID under a new event = %v, %v", ok, err)
	}

	// Legacy repair: a row the prior two-step implementation admitted without
	// evidence is healed by the matching redelivery, keeping the stored
	// admission instant, the original aliases (first-write-wins) and never
	// re-enqueuing a completed event.
	legacy := Inbound{Bot: bot, EventID: "e-legacy", MessageID: "om_legacy", Payload: []byte("{}")}
	if ok, err := db.AdmitInbound(ctx, legacy); err != nil || !ok {
		t.Fatalf("legacy admission = %v, %v", ok, err)
	}
	if n := countEvidence("om_legacy"); n != 0 {
		t.Fatalf("legacy admission invented evidence: %d rows", n)
	}
	repair := &TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_lr", ThreadID: "om_lt", MessageID: "om_legacy", Source: "inbound", RemoteCreatedAt: remote}
	if ok, err := db.AdmitInboundObserved(ctx, legacy, repair); err != nil || ok {
		t.Fatalf("legacy repair redelivery = %v, %v", ok, err)
	}
	var storedAt, legacyEvidenceAt int64
	var legacyRoot string
	if err := db.Change(ctx, func(tx *Tx) error {
		if err := tx.QueryRow("SELECT created_at FROM inbound_events WHERE bot=? AND event_id=?", bot, "e-legacy").Scan(&storedAt); err != nil {
			return err
		}
		return tx.QueryRow("SELECT created_at, root_id FROM topic_messages WHERE bot=? AND message_id=?", bot, "om_legacy").Scan(&legacyEvidenceAt, &legacyRoot)
	}); err != nil {
		t.Fatal(err)
	}
	if storedAt == 0 || legacyEvidenceAt != storedAt {
		t.Fatalf("repair lost the stored admission instant: evidence=%d stored=%d", legacyEvidenceAt, storedAt)
	}
	if legacyRoot != "om_lr" {
		t.Fatalf("repair lost the aliases: %q", legacyRoot)
	}
	// First-write-wins: a redelivery with different aliases changes nothing.
	moved := *repair
	moved.RootID, moved.ThreadID = "om_moved", "om_moved_t"
	if ok, err := db.AdmitInboundObserved(ctx, legacy, &moved); err != nil || ok {
		t.Fatalf("moved-alias redelivery = %v, %v", ok, err)
	}
	if n := countEvidence("om_legacy"); n != 1 {
		t.Fatalf("moved-alias redelivery grew the evidence to %d rows", n)
	}
	// A completed legacy event is never re-enqueued by the repair.
	if err := db.CompleteInbound(ctx, bot, "e-legacy"); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.AdmitInboundObserved(ctx, legacy, repair); err != nil || ok {
		t.Fatalf("completed redelivery = %v, %v", ok, err)
	}
	if n := countInbox("e-legacy"); n != 1 {
		t.Fatalf("completed redelivery re-enqueued the event: %d rows", n)
	}
	var status string
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.QueryRow("SELECT status FROM inbound_events WHERE bot=? AND event_id=?", bot, "e-legacy").Scan(&status)
	}); err != nil {
		t.Fatal(err)
	}
	if status != InboundComplete {
		t.Fatalf("completed redelivery changed the stored status to %q", status)
	}
	if n := countEvidence("om_legacy"); n != 1 {
		t.Fatalf("completed redelivery changed the evidence: %d rows", n)
	}

	// A canceled context keeps the state safe: whatever the admission had
	// already written rolls back, leaving neither an inbox row nor evidence
	// behind (issue #417 review — the failure class the callback reports as
	// "cancelled" before any ack).
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	canceled := Inbound{Bot: bot, EventID: "e-cancel", MessageID: "om_cancel", Payload: []byte("{}")}
	if ok, err := db.AdmitInboundObserved(cancelCtx, canceled,
		&TopicMessage{Bot: bot, ChatID: "oc_chat", RootID: "om_r", ThreadID: "om_t", MessageID: "om_cancel", Source: "inbound"}); err == nil || ok {
		t.Fatalf("canceled admission = %v, %v", ok, err)
	} else if cause := RootReactionPersistenceCause(err); cause != "cancelled" {
		t.Fatalf("canceled admission cause = %q, want cancelled", cause)
	}
	if n := countInbox("e-cancel"); n != 0 {
		t.Fatalf("canceled admission left %d inbox rows", n)
	}
	if n := countEvidence("om_cancel"); n != 0 {
		t.Fatalf("canceled admission left %d evidence rows", n)
	}
}

func TestIntakeLifecycleAndTransitions(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	intake := seedIntake(t, db, "intake-1", "om_root")
	if intake.State != IntakeCollecting {
		t.Fatalf("initial state: %s", intake.State)
	}
	if intake.Repo != "1b-coach/mr-1b" {
		t.Fatalf("repo must be canonical lower case: %s", intake.Repo)
	}

	same, err := db.CreateIntake(ctx, Intake{
		ID: "intake-1", Bot: "main-bot", ChatID: "oc_group",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root", RequesterOpenID: "ou_requester",
	})
	if err != nil {
		t.Fatalf("idempotent re-create: %v", err)
	}
	if same.ID != "intake-1" {
		t.Fatal("idempotent re-create must return the stored row")
	}

	if _, err := db.CreateIntake(ctx, Intake{
		ID: "intake-1", Bot: "main-bot", ChatID: "oc_other",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root", RequesterOpenID: "ou_requester",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-create with different chat: %v", err)
	}
	if _, err := db.CreateIntake(ctx, Intake{
		ID: "intake-2", Bot: "main-bot", ChatID: "oc_group",
		Repo: "1b-coach/mr-1b", RootMessageID: "om_root", RequesterOpenID: "ou_requester",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("second intake on same root: %v", err)
	}

	// Thread lookup semantics.
	byRoot, err := db.IntakeByThread(ctx, "main-bot", "oc_group", "om_root", "")
	if err != nil {
		t.Fatal(err)
	}
	if byRoot.ID != "intake-1" {
		t.Fatalf("lookup by root: %+v", byRoot)
	}
	if _, err := db.IntakeByThread(ctx, "main-bot", "oc_group", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty lookup must not match: %v", err)
	}
	if _, err := db.IntakeByThread(ctx, "", "oc_group", "om_root", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty bot must not match: %v", err)
	}
	if _, err := db.IntakeByThread(ctx, "main-bot", "oc_elsewhere", "om_root", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scope must match chat: %v", err)
	}

	if err := db.SetIntakeThread(ctx, "intake-1", "", "ot_thread"); err != nil {
		t.Fatal(err)
	}
	byThread, err := db.IntakeByThread(ctx, "main-bot", "oc_group", "", "ot_thread")
	if err != nil {
		t.Fatal(err)
	}
	if byThread.ID != "intake-1" {
		t.Fatalf("lookup by thread: %+v", byThread)
	}
	if err := db.SetIntakeThread(ctx, "intake-missing", "om_x", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("set thread on missing intake: %v", err)
	}

	// Transition model.
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoted); err == nil {
		t.Fatal("collecting -> promoted must be rejected")
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakeCancelled); !errors.Is(err, ErrConflict) {
		t.Fatalf("wrong current state: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakeCollecting); err != nil {
		t.Fatalf("promoting -> collecting (caller certainty): %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromotionUnknown, IntakePromoted); err == nil {
		t.Fatal("promotion_unknown -> promoted must be rejected")
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromotionUnknown, IntakeCollecting); err != nil {
		t.Fatal(err)
	}

	seedIntake(t, db, "intake-2", "om_root2")
	if err := db.TransitionIntake(ctx, "intake-2", IntakeCollecting, IntakeCancelled); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-2", IntakeCancelled, IntakeCollecting); err == nil {
		t.Fatal("cancelled is terminal")
	}
	if err := db.TransitionIntake(ctx, "intake-2", IntakeCancelled, IntakeCollecting); !errors.Is(err, ErrConflict) {
		t.Fatalf("terminal transition error: %v", err)
	}

	collecting, err := db.ListIntakes(ctx, IntakeCollecting)
	if err != nil {
		t.Fatal(err)
	}
	if len(collecting) != 1 || collecting[0].ID != "intake-1" {
		t.Fatalf("list collecting: %+v", collecting)
	}
	cancelled, err := db.ListIntakes(ctx, IntakeCancelled)
	if err != nil {
		t.Fatal(err)
	}
	if len(cancelled) != 1 {
		t.Fatalf("list cancelled: %+v", cancelled)
	}
}

func TestCompletePromotionAtomic(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	seedIntake(t, db, "intake-1", "om_root")
	// Only promoting / promotion_unknown intakes may complete.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("complete on collecting: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}

	// Real promoted intake: the link is a normal reply reusing the original
	// root, not a new topic placeholder.
	rootItem := Outbox{Key: "reply:intake-1:link", Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"issue created"}`)}
	scanItem := Outbox{Key: "scan:1b-coach/mr-1b:7", Payload: []byte(`{"op":"discovery"}`)}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1B-Coach/MR-1B#7", Bot: "main-bot", ChatID: "oc_group",
		DaemonNodeID: "daming-ubuntu", TaskID: "task-1",
	}, rootItem, scanItem); err != nil {
		t.Fatalf("complete promotion: %v", err)
	}

	intake, err := db.IntakeByID(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if intake.State != IntakePromoted || intake.IssueKey != "1b-coach/mr-1b#7" {
		t.Fatalf("promoted intake: %+v", intake)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#7")
	if err != nil {
		t.Fatal(err)
	}
	if binding.RootMessageID != "om_root" || binding.RequesterOpenID != "ou_requester" {
		t.Fatalf("binding must inherit intake scope: %+v", binding)
	}
	if binding.DaemonNodeID != "daming-ubuntu" || binding.TaskID != "task-1" {
		t.Fatalf("binding task fields: %+v", binding)
	}

	// Idempotent replay: same intake + issue re-enqueues nothing new.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#7", Bot: "main-bot", ChatID: "oc_group",
	}, rootItem, scanItem); err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}

	// Conflicting replay: different issue on the same intake.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#8", Bot: "main-bot", ChatID: "oc_group",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("different issue replay: %v", err)
	}

	// Binding cannot move to another bot/chat.
	seedIntake(t, db, "intake-2", "om_root2")
	if err := db.TransitionIntake(ctx, "intake-2", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-2", Binding{
		IssueKey: "1b-coach/mr-1b#8", Bot: "main-bot", ChatID: "oc_elsewhere",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("binding already owned by issue 7 chat scope conflict expected; got %v", err)
	}

	// Outbox deduped, transactionally complete.
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("pending outbox after replays: %d items (%+v)", len(pending), pending)
	}

	if err := db.CompletePromotion(ctx, "intake-missing", Binding{
		IssueKey: "1b-coach/mr-1b#9", Bot: "main-bot", ChatID: "oc_group",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing intake: %v", err)
	}
	if err := db.CompletePromotion(ctx, "intake-2", Binding{
		IssueKey: "nonsense", Bot: "main-bot", ChatID: "oc_group",
	}); err == nil {
		t.Fatal("invalid issue key must fail")
	}
}

func TestMessagesAndPendingIntakes(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")

	for _, m := range []Message{
		{IntakeID: "intake-1", MessageID: "om_1", SenderOpenID: "ou_requester", Role: RoleUser, Text: "第一句"},
		{IntakeID: "intake-1", MessageID: "om_2", SenderOpenID: "ou_other", Role: RoleUser, Text: "补充"},
	} {
		if added, err := db.AddMessage(ctx, m); err != nil || !added {
			t.Fatalf("add %s: added=%v err=%v", m.MessageID, added, err)
		}
	}
	if added, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-1", MessageID: "om_1", SenderOpenID: "ou_requester", Role: RoleUser, Text: "重复",
	}); err != nil || added {
		t.Fatalf("duplicate message must be idempotent: added=%v err=%v", added, err)
	}
	if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", Role: RoleUser, Text: "no id"}); err == nil {
		t.Fatal("user message without id must fail")
	}
	if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-missing", MessageID: "om_x", Role: RoleUser}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("message on missing intake: %v", err)
	}
	if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", Role: "system"}); err == nil {
		t.Fatal("unknown role must fail")
	}

	// Assistant messages are handled immediately and stay distinct.
	for i := range 2 {
		added, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", Role: RoleAssistant, Text: fmt.Sprintf("回复%d", i)})
		if err != nil || !added {
			t.Fatalf("assistant add %d: added=%v err=%v", i, added, err)
		}
	}

	messages, err := db.Messages(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 4 {
		t.Fatalf("message count: %d", len(messages))
	}
	if messages[0].MessageID != "om_1" || messages[3].Role != RoleAssistant || !messages[3].Handled {
		t.Fatalf("messages ordering/handling: %+v", messages)
	}
	if messages[2].MessageID == messages[3].MessageID {
		t.Fatal("assistant messages must stay distinct")
	}

	pending, err := db.ListPendingIntakes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending intakes with unhandled messages: %d", len(pending))
	}

	through := messages[1].MessageID
	if err := db.MarkMessagesHandled(ctx, "intake-1", through); err != nil {
		t.Fatal(err)
	}
	messages, err = db.Messages(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if !messages[0].Handled || !messages[1].Handled {
		t.Fatalf("user messages through target must be handled: %+v", messages)
	}
	if !messages[2].Handled || !messages[3].Handled {
		t.Fatalf("assistant messages are always handled: %+v", messages)
	}
	if err := db.MarkMessagesHandled(ctx, "intake-1", "om_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mark through missing message: %v", err)
	}
	// Messages added after the sweep must never be swept in.
	if _, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-1", MessageID: "om_3", SenderOpenID: "ou_requester", Role: RoleUser, Text: "later",
	}); err != nil {
		t.Fatal(err)
	}
	messages, err = db.Messages(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if messages[len(messages)-1].Handled {
		t.Fatal("message added after the sweep must stay unhandled")
	}
	pending, err = db.ListPendingIntakes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "intake-1" {
		t.Fatalf("intake with unhandled user message stays pending: %+v", pending)
	}
	if err := db.MarkMessagesHandled(ctx, "intake-1", "om_3"); err != nil {
		t.Fatal(err)
	}
	pending, err = db.ListPendingIntakes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("no pending intakes after full sweep: %+v", pending)
	}
}

func TestAttachmentChronology(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if _, err := db.AddMessage(ctx, Message{IntakeID: "intake-1", MessageID: "om_1", SenderOpenID: "ou_x", Role: RoleUser}); err != nil {
		t.Fatal(err)
	}

	att := Attachment{IntakeID: "intake-1", MessageID: "om_1", FileType: "image", FileName: "a.png",
		LocalPath: "/tmp/att/a.png", SizeBytes: 100}
	if err := db.AddAttachment(ctx, att); err != nil {
		t.Fatal(err)
	}
	if err := db.AddAttachment(ctx, att); err != nil {
		t.Fatalf("duplicate attachment must be silent: %v", err)
	}
	later := att
	later.MessageID, later.LocalPath, later.FileName = "om_1", "/tmp/att/b.png", "b.png"
	if err := db.AddAttachment(ctx, later); err != nil {
		t.Fatal(err)
	}
	if err := db.AddAttachment(ctx, Attachment{IntakeID: "intake-missing", MessageID: "om_x", FileType: "file", LocalPath: "/x"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("attachment on missing intake: %v", err)
	}
	if err := db.AddAttachment(ctx, Attachment{IntakeID: "intake-1", MessageID: "om_1", FileType: "file"}); err == nil {
		t.Fatal("attachment without path must fail")
	}

	list, err := db.Attachments(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("attachment count: %d", len(list))
	}
	if list[0].LocalPath != "/tmp/att/a.png" || list[1].LocalPath != "/tmp/att/b.png" {
		t.Fatalf("attachments must keep insertion order: %+v", list)
	}
	if list[0].SizeBytes != 100 {
		t.Fatalf("size bytes: %d", list[0].SizeBytes)
	}
}

func TestExternalReserveBlockedByPromotionStates(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")

	rootNotification := Outbox{Key: "root:1b-coach/mr-1b:12", Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"daemon discovered issue"}`)}
	reserve := func() (*Binding, error) {
		return db.ReserveExternalBinding(ctx, Binding{
			IssueKey: "1B-Coach/MR-1B#12", Bot: "main-bot", ChatID: "oc_group",
			DaemonNodeID: "daming-ubuntu", TaskID: "task-12",
		}, rootNotification)
	}

	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(); !errors.Is(err, ErrPromotionPending) {
		t.Fatalf("reserve during promoting: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromoting, IntakePromotionUnknown); err != nil {
		t.Fatal(err)
	}
	if _, err := reserve(); !errors.Is(err, ErrPromotionPending) {
		t.Fatalf("reserve during promotion_unknown: %v", err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakePromotionUnknown, IntakeCancelled); err != nil {
		t.Fatal(err)
	}

	binding, err := reserve()
	if err != nil {
		t.Fatalf("reserve after intake resolved: %v", err)
	}
	if binding.IssueKey != "1b-coach/mr-1b#12" {
		t.Fatalf("canonical issue key: %s", binding.IssueKey)
	}
	// Placeholder: empty root/thread allowed.
	if binding.RootMessageID != "" || binding.ThreadID != "" {
		t.Fatalf("external placeholder should start with empty locator: %+v", binding)
	}

	// Idempotent reuse.
	again, err := reserve()
	if err != nil {
		t.Fatal(err)
	}
	if again.CreatedAt != binding.CreatedAt {
		t.Fatal("reserve must reuse the existing binding")
	}

	// Root notification enqueued exactly once, always eligible.
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Root || pending[0].IssueKey != "1b-coach/mr-1b#12" {
		t.Fatalf("root notification pending: %+v", pending)
	}

	// A different issue cannot claim the same task binding context and the
	// placeholder locator stays unique once filled.
	other := rootNotification
	other.Key = "root:1b-coach/mr-1b:13"
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "1b-coach/mr-1b#13", Bot: "main-bot", ChatID: "oc_group",
	}, other); err != nil {
		t.Fatal(err)
	}
	bindings, err := db.BindingByThread(ctx, "main-bot", "oc_group", "", "")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty root/thread must never match: %v", err)
	}
	_ = bindings

	// Fill locator through root completion, then thread lookup resolves it.
	if err := db.CompleteOutbox(ctx, "root:1b-coach/mr-1b:12", "om_root12"); err != nil {
		t.Fatal(err)
	}
	binding, err = db.BindingByThread(ctx, "main-bot", "oc_group", "om_root12", "")
	if err != nil {
		t.Fatalf("binding by filled root: %v", err)
	}
	if binding.IssueKey != "1b-coach/mr-1b#12" {
		t.Fatalf("binding issue: %s", binding.IssueKey)
	}
	if binding.ThreadID != "om_root12" {
		t.Fatalf("thread must default to root message id: %s", binding.ThreadID)
	}

	// Another issue claiming the now-filled locator conflicts.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{}); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancelled intake complete: %v", err)
	}
}

func TestBindingTaskUpdateAndNotifications(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.SetIntakeThread(ctx, "intake-1", "", "ot_thread5"); err != nil {
		t.Fatal(err)
	}
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#5", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.UpdateBindingTask(ctx, "1b-coach/mr-1b#5", "daming-ubuntu", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBindingTask(ctx, "1b-coach/mr-1b#5", "", "task-5"); err != nil {
		t.Fatal(err)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#5")
	if err != nil {
		t.Fatal(err)
	}
	if binding.DaemonNodeID != "daming-ubuntu" || binding.TaskID != "task-5" {
		t.Fatalf("task fields not filled: %+v", binding)
	}
	if err := db.UpdateBindingTask(ctx, "1b-coach/mr-1b#5", "other-node", "task-5"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting node: %v", err)
	}
	if err := db.UpdateBindingTask(ctx, "1b-coach/mr-1b#5", "daming-ubuntu", "task-5"); err != nil {
		t.Fatalf("same values accepted: %v", err)
	}
	if err := db.UpdateBindingTask(ctx, "1b-coach/mr-1b#9999", "n", "t"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing binding: %v", err)
	}

	if err := db.RecordNotification(ctx, "1b-coach/mr-1b#5", "running", 7, Outbox{
		Key: "notify:1b-coach/mr-1b:running:7", Payload: []byte(`{"text":"进展"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordNotification(ctx, "1b-coach/mr-1b#5", "running", 3, Outbox{}); err != nil {
		t.Fatal(err)
	}
	binding, err = db.BindingByIssue(ctx, "1b-coach/mr-1b#5")
	if err != nil {
		t.Fatal(err)
	}
	if binding.LastNotifiedState != "running" || binding.LastAttentionID != 7 {
		t.Fatalf("notification state: %+v", binding)
	}
	if err := db.RecordNotification(ctx, "1b-coach/mr-1b#9999", "running", 1, Outbox{Key: "k"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("record on missing binding: %v", err)
	}
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Key != "notify:1b-coach/mr-1b:running:7" {
		t.Fatalf("notification outbox: %+v", pending)
	}
	if pending[0].Bot != "main-bot" || pending[0].ChatID != "oc_group" {
		t.Fatalf("destination must fill from binding: %+v", pending[0])
	}
	if pending[0].ThreadID == "" || pending[0].RootMessageID == "" {
		t.Fatalf("locator must fill from binding: %+v", pending[0])
	}

	// Deferred task bookkeeping.
	if err := db.MarkDeferredTask(ctx, "daming-ubuntu", "task-5"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDeferredTask(ctx, "daming-ubuntu", "task-5"); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDeferredTask(ctx, "daming-ubuntu", "task-6"); err != nil {
		t.Fatal(err)
	}
	tasks, err := db.DeferredTasks(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 || tasks[0] != "task-5" || tasks[1] != "task-6" {
		t.Fatalf("deferred tasks: %v", tasks)
	}
	if err := db.ClearDeferredTask(ctx, "daming-ubuntu", "task-5"); err != nil {
		t.Fatal(err)
	}
	if err := db.ClearDeferredTask(ctx, "daming-ubuntu", "task-5"); err != nil {
		t.Fatalf("clear is idempotent: %v", err)
	}
	tasks, err = db.DeferredTasks(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0] != "task-6" {
		t.Fatalf("deferred tasks after clear: %v", tasks)
	}
}

func TestOutboxDedupAndDestinationRules(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	// Explicit destination items are never blocked, duplicates dedup by key.
	queued, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "cli:discovery:daming-ubuntu", Payload: []byte(`{"op":"scan"}`),
		Bot: "main-bot", ChatID: "oc_group",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !queued {
		t.Fatal("first enqueue must insert")
	}
	if queued, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "cli:discovery:daming-ubuntu", Payload: []byte(`{"op":"scan"}`),
		Bot: "main-bot", ChatID: "oc_group",
	}); err != nil || queued {
		t.Fatalf("re-enqueue must dedup: queued=%v err=%v", queued, err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: "", Payload: []byte(`{}`)}); err == nil {
		t.Fatal("enqueue without key must fail")
	}

	// Issue-specific reply with no destination waits for a binding root.
	if _, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "reply:1b-coach/mr-1b:1", IssueKey: "1b-coach/mr-1b#1",
		Payload: []byte(`{"text":"hi"}`),
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Key != "cli:discovery:daming-ubuntu" {
		t.Fatalf("undestinationed reply must wait: %+v", pending)
	}

	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#1", Bot: "main-bot", ChatID: "oc_group",
	}); err != nil {
		t.Fatal(err)
	}
	pending, err = db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 {
		t.Fatalf("reply must be eligible after binding root exists: %+v", pending)
	}
	for _, item := range pending {
		if item.IssueKey == "1b-coach/mr-1b#1" && (item.Bot != "main-bot" || item.ChatID != "oc_group" ||
			item.RootMessageID != "om_root") {
			t.Fatalf("binding destination fill: %+v", item)
		}
	}
}

func TestOutboxResumptionAndExpiry(t *testing.T) {
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.now = func() time.Time { return base }
	key := "notify:1b-coach/mr-1b:ready_to_merge:9"
	if _, err := db.EnqueueOutbox(ctx, Outbox{
		Key: key, Bot: "main-bot", ChatID: "oc_group", Payload: []byte(`{"text":"ready"}`),
	}); err != nil {
		t.Fatal(err)
	}

	eligible, err := db.BeginOutbox(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if !eligible {
		t.Fatal("first attempt must be eligible")
	}
	// Durable first attempt: restart and retry quickly is still eligible.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.now = func() time.Time { return base.Add(54 * time.Minute) }
	if eligible, err = db.BeginOutbox(ctx, key); err != nil || !eligible {
		t.Fatalf("retry inside deadline: eligible=%v err=%v", eligible, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.now = func() time.Time { return base.Add(56 * time.Minute) }
	if eligible, err = db.BeginOutbox(ctx, key); err != nil || eligible {
		t.Fatalf("retry past deadline must park: eligible=%v err=%v", eligible, err)
	}
	parked, err := db.ListParkedOutbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(parked) != 1 || parked[0].Key != key {
		t.Fatalf("parked list: %+v", parked)
	}
	if err := db.CompleteOutbox(ctx, key, "om_done"); !errors.Is(err, ErrConflict) {
		t.Fatalf("completing a parked item: %v", err)
	}
	if _, err := db.BeginOutbox(ctx, "missing-key"); err != nil {
		t.Fatalf("begin on missing item: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOutboxRootCompletionFillsBinding(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	// Real promoted intakes always reuse the original root, so the link
	// reply is a normal reply into the intake's own topic, not a topic
	// placeholder: only external discovery forms root records.
	if err := db.CompletePromotion(ctx, "intake-1", Binding{
		IssueKey: "1b-coach/mr-1b#2", Bot: "main-bot", ChatID: "oc_group",
	}, Outbox{Key: "reply:root:2", Payload: []byte(`{"text":"link"}`)}); err != nil {
		t.Fatal(err)
	}
	// A normal reply may complete without a message id (action-only ack).
	if err := db.CompleteOutbox(ctx, "reply:root:2", ""); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, "reply:root:2", "om_reply"); err != nil {
		t.Fatal(err)
	}
	binding, err := db.BindingByIssue(ctx, "1b-coach/mr-1b#2")
	if err != nil {
		t.Fatal(err)
	}
	if binding.RootMessageID != "om_root" {
		t.Fatalf("trusted locator must never be overwritten: %+v", binding)
	}
	if err := db.CompleteOutbox(ctx, "reply:root:2", "om_reply"); err != nil {
		t.Fatalf("idempotent completion: %v", err)
	}
	if err := db.CompleteOutbox(ctx, "reply:root:2", "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting completion: %v", err)
	}

	// External placeholder with an empty locator: root completion fills the
	// locator atomically, with an explicit thread override when provided.
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "1b-coach/mr-1b#3", Bot: "main-bot", ChatID: "oc_group",
	}, Outbox{Key: "root:3", Payload: []byte(`{"text":"new topic"}`)}); err != nil {
		t.Fatal(err)
	}
	// External root records are real topic placeholders: they require a
	// message id to complete.
	if err := db.CompleteOutbox(ctx, "root:3", ""); err == nil {
		t.Fatal("root completion without message id must fail")
	}
	if err := db.CompleteOutbox(ctx, "root:3", "om_root3", "ot_thread3"); err != nil {
		t.Fatal(err)
	}
	binding, err = db.BindingByThread(ctx, "main-bot", "oc_group", "om_root3", "ot_thread3")
	if err != nil {
		t.Fatal(err)
	}
	if binding.IssueKey != "1b-coach/mr-1b#3" || binding.RootMessageID != "om_root3" || binding.ThreadID != "ot_thread3" {
		t.Fatalf("thread override: %+v", binding)
	}
}

// TestCompleteOutboxPreflightReceipt: confirmed delivery of a specific
// preflight notice (nonempty remote id) atomically records exactly one
// handled internal assistant receipt keyed to the outbox item. Empty
// acknowledgements, progress-style keys and replay completions never
// duplicate it, and a receipt write failure rolls the whole completion
// back so the item stays pending.
func TestCompleteOutboxPreflightReceipt(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-pf", "om_root")

	noticeKey := "notice:intake:intake-pf:preflight:om_1"
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: noticeKey, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"notice"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, noticeKey, "om_notice_1"); err != nil {
		t.Fatalf("complete preflight notice: %v", err)
	}
	receiptID := PreflightReceiptMessageID(noticeKey)
	rows, err := db.Messages(ctx, "intake-pf")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].MessageID != receiptID || rows[0].Intent != PreflightReceiptIntent ||
		rows[0].Role != RoleAssistant || !rows[0].Handled {
		t.Fatalf("receipt row = %+v, want one handled %s row %s", rows, PreflightReceiptIntent, receiptID)
	}
	// Replay completion (same remote id) is idempotent and never duplicates.
	if err := db.CompleteOutbox(ctx, noticeKey, "om_notice_1"); err != nil {
		t.Fatalf("replay completion: %v", err)
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 1 {
		t.Fatalf("receipt rows after replay = %d, want 1", n)
	}

	// A conflicting remote id stays ErrConflict.
	if err := db.CompleteOutbox(ctx, noticeKey, "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting completion = %v, want ErrConflict", err)
	}

	// An empty acknowledgement (rejected card) completes without a receipt.
	ackKey := "notice:intake:intake-pf:preflight:om_2"
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: ackKey, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"notice"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, ackKey, ""); err != nil {
		t.Fatalf("empty ack completion: %v", err)
	}
	item, err := db.OutboxItem(ctx, ackKey)
	if err != nil || item.Status != OutboxSent || item.MessageID != "" {
		t.Fatalf("empty ack item = %+v (err=%v), want sent with empty id", item, err)
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 1 {
		t.Fatalf("empty ack must not write a receipt, got %d", n)
	}

	// Upgrade regression: completing the sent-empty notice with the real
	// remote id fills the id and commits the receipt in that SAME
	// transaction — the receipt exists immediately after the upgrade.
	if err := db.CompleteOutbox(ctx, ackKey, "om_notice_2"); err != nil {
		t.Fatalf("upgrade completion: %v", err)
	}
	item, err = db.OutboxItem(ctx, ackKey)
	if err != nil || item.Status != OutboxSent || item.MessageID != "om_notice_2" {
		t.Fatalf("upgraded item = %+v (err=%v), want sent with the real id", item, err)
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 2 {
		t.Fatalf("receipt rows after upgrade = %d, want 2 (first notice + upgrade)", n)
	}
	// Replaying the upgrade with the same id stays idempotent.
	if err := db.CompleteOutbox(ctx, ackKey, "om_notice_2"); err != nil {
		t.Fatalf("upgrade replay: %v", err)
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 2 {
		t.Fatalf("upgrade replay must not duplicate the receipt, got %d", n)
	}

	// A whitespace-only remote id proves nothing: no receipt.
	wsKey := "notice:intake:intake-pf:preflight:om_3"
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: wsKey, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"notice"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, wsKey, "   "); err != nil {
		t.Fatalf("whitespace completion: %v", err)
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 2 {
		t.Fatalf("whitespace-only id must not write a receipt, got %d", n)
	}

	// Progress-style and ordinary reply keys never write receipts.
	for _, key := range []string{
		"notice:intake:intake-pf:card:om_1/update/1",
		"notice:intake:intake-pf:card:om_1",
		"notice:intake:intake-pf:reply:om_1",
	} {
		if _, err := db.EnqueueOutbox(ctx, Outbox{Key: key, Bot: "main-bot", ChatID: "oc_group",
			Payload: []byte(`{"text":"x"}`)}); err != nil {
			t.Fatal(err)
		}
		if err := db.CompleteOutbox(ctx, key, "om_x"); err != nil {
			t.Fatalf("complete %s: %v", key, err)
		}
	}
	if n := countReceiptRows(t, db, "intake-pf"); n != 2 {
		t.Fatalf("non-preflight keys must not write receipts, got %d", n)
	}

	// A receipt write failure fails the WHOLE completion atomically: the
	// item stays pending and can be completed once the failure clears.
	brokenKey := "notice:intake:intake-ghost:preflight:om_1"
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: brokenKey, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"notice"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, brokenKey, "om_ghost"); err == nil {
		t.Fatal("completion without a backing intake must fail")
	}
	item, err = db.OutboxItem(ctx, brokenKey)
	if err != nil || item.Status != OutboxPending {
		t.Fatalf("failed receipt must roll the completion back, got %+v (err=%v)", item, err)
	}
	if _, err := db.CreateIntake(ctx, Intake{
		ID: "intake-ghost", Bot: "main-bot", ChatID: "oc_group", Repo: "1B-Coach/MR-1b",
		RootMessageID: "om_ghost", RequesterOpenID: "ou_requester",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, brokenKey, "om_ghost"); err != nil {
		t.Fatalf("completion after recovery: %v", err)
	}
	if n := countReceiptRows(t, db, "intake-ghost"); n != 1 {
		t.Fatalf("receipt rows after recovery = %d, want 1", n)
	}
}

func countReceiptRows(t *testing.T, db *Store, intakeID string) int {
	t.Helper()
	rows, err := db.Messages(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range rows {
		if r.Intent == PreflightReceiptIntent {
			n++
		}
	}
	return n
}

func TestCursorPersistenceAndValidation(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	cursor, err := db.Cursor(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "" {
		t.Fatalf("missing cursor: %q", cursor)
	}
	if err := db.SetCursor(ctx, "daming-ubuntu", "42"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCursor(ctx, "daming-ubuntu", "17"); err != nil {
		t.Fatalf("snapshot rewind must be permitted: %v", err)
	}
	if err := db.SetCursor(ctx, "daming-ubuntu", "abc"); err == nil {
		t.Fatal("non-decimal cursor must fail")
	}
	if err := db.SetCursor(ctx, "", "1"); err == nil {
		t.Fatal("cursor without node must fail")
	}
	cursor, err = db.Cursor(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "17" {
		t.Fatalf("stored cursor: %q", cursor)
	}
}

func TestRestartPreservesOpenRecordsAndLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AdmitInbound(ctx, Inbound{Bot: "main-bot", EventID: "e1", MessageID: "om_1", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	seedIntake(t, db, "intake-1", "om_root")
	if err := db.TransitionIntake(ctx, "intake-1", IntakeCollecting, IntakePromoting); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: "k1", Bot: "main-bot", ChatID: "oc_group", Payload: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkDeferredTask(ctx, "daming-ubuntu", "task-1"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCursor(ctx, "daming-ubuntu", "99"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	recovered, err := reopened.RecoverPromotions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if recovered != 1 {
		t.Fatalf("recoveries: %d", recovered)
	}
	intake, err := reopened.IntakeByID(ctx, "intake-1")
	if err != nil {
		t.Fatal(err)
	}
	if intake.State != IntakePromotionUnknown {
		t.Fatalf("recovered state: %s", intake.State)
	}
	pending, err := reopened.PendingInbound(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("inbound after restart: %d", len(pending))
	}
	outbox, err := reopened.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(outbox) != 1 || outbox[0].Key != "k1" {
		t.Fatalf("outbox after restart: %+v", outbox)
	}
	tasks, err := reopened.DeferredTasks(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0] != "task-1" {
		t.Fatalf("deferred tasks after restart: %v", tasks)
	}
	cursor, err := reopened.Cursor(ctx, "daming-ubuntu")
	if err != nil {
		t.Fatal(err)
	}
	if cursor != "99" {
		t.Fatalf("cursor after restart: %q", cursor)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	// Second process cannot take the lock while the first holds it.
	first, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if _, err := Open(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("concurrent open: %v", err)
	}
}

func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := Open(""); err == nil {
		t.Fatal("empty path must fail")
	}
}

func TestOpenModesAndPragmas(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{path, path + ".lock"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Fatalf("%s permissions: got %o, want 600", name, got)
		}
	}
	var mode, foreignKeys string
	if err := db.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" {
		t.Fatalf("journal mode: %s", mode)
	}
	if err := db.db.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != "1" {
		t.Fatalf("foreign_keys pragma: %s", foreignKeys)
	}
}

// The sender-side Feishu time rides the reserved versioned USER intent
// payload: known stamps round-trip with the exact millisecond, unknown,
// malformed and future-relative values read back as unknown, assistant
// intents are untouched, and a replay with a different stamp keeps the
// first one. No schema change: the payload lives in the existing intent
// column of the base intake_messages table.
func TestMessageSentAtIntentRoundTripAndUnknown(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, "intake-sentat", "om_sentat")

	sent := time.UnixMilli(1719000000123)
	admitted := sent.Add(time.Minute)
	db.now = func() time.Time { return admitted }
	if _, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-sentat", MessageID: "u_known", SenderOpenID: "ou", Role: RoleUser,
		Text: "有源时间", SentAt: sent,
	}); err != nil {
		t.Fatal(err)
	}
	// Unknown source time: persists as the empty intent (legacy row shape).
	if _, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-sentat", MessageID: "u_legacy", SenderOpenID: "ou", Role: RoleUser,
		Text: "无源时间",
	}); err != nil {
		t.Fatal(err)
	}
	// A future stamp (relative to the local admission clock) is not
	// persisted at all: the write path encodes only stamps that do not
	// exceed the local admission time, so the row keeps the legacy empty
	// intent and reads back as unknown.
	if _, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-sentat", MessageID: "u_future", SenderOpenID: "ou", Role: RoleUser,
		Text: "未来源时间", SentAt: admitted.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	// Assistant intents are never rewritten by the USER payload.
	receiptID := PreflightReceiptMessageID("notice:intake:intake-sentat:preflight:om_sentat")
	if _, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-sentat", MessageID: receiptID,
		Role: RoleAssistant, Intent: PreflightReceiptIntent, Text: PreflightReceiptText,
	}); err != nil {
		t.Fatal(err)
	}

	byID := map[string]Message{}
	for _, r := range mustMessages(t, db, "intake-sentat") {
		byID[r.MessageID] = r
	}
	known := byID["u_known"]
	if known.Intent != sentAtIntentPrefix+"1719000000123" {
		t.Fatalf("known stamp intent = %q, want %q", known.Intent, sentAtIntentPrefix+"1719000000123")
	}
	if known.SentAt.UnixMilli() != 1719000000123 || !known.SentAt.Equal(sent) {
		t.Fatalf("known stamp roundtrip = %v, want %v", known.SentAt, sent)
	}
	if !known.CreatedAt.Equal(admitted) {
		t.Fatalf("admission time = %v, want store time %v", known.CreatedAt, admitted)
	}
	legacy := byID["u_legacy"]
	if legacy.Intent != "" || !legacy.SentAt.IsZero() {
		t.Fatalf("legacy row = intent %q sent_at %v, want empty/unknown", legacy.Intent, legacy.SentAt)
	}
	future := byID["u_future"]
	if future.Intent != "" || !future.SentAt.IsZero() {
		t.Fatalf("future row = intent %q sent_at %v, want empty intent reading as unknown", future.Intent, future.SentAt)
	}
	if receipt := byID[receiptID]; receipt.Intent != PreflightReceiptIntent || !receipt.SentAt.IsZero() {
		t.Fatalf("assistant intent changed: %q sent_at %v", receipt.Intent, receipt.SentAt)
	}

	// A malformed reserved payload reads as unknown without an error, and
	// the raw intent stays untouched on the row.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE intake_messages SET intent=? WHERE intake_id=? AND message_id=?",
			sentAtIntentPrefix+"not-a-number", "intake-sentat", "u_legacy")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range mustMessages(t, db, "intake-sentat") {
		if r.MessageID == "u_legacy" &&
			(!r.SentAt.IsZero() || r.Intent != sentAtIntentPrefix+"not-a-number") {
			t.Fatalf("malformed payload row = intent %q sent_at %v, want raw payload with unknown stamp", r.Intent, r.SentAt)
		}
	}

	// A canonical but FUTURE injected payload reads as unknown too: the
	// read path demotes stamps above the local admission time, so a skewing
	// sender clock can never advance eligibility through a hand-written row.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE intake_messages SET intent=? WHERE intake_id=? AND message_id=?",
			sentAtIntentPrefix+"99999999999999", "intake-sentat", "u_legacy")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, r := range mustMessages(t, db, "intake-sentat") {
		if r.MessageID == "u_legacy" &&
			(!r.SentAt.IsZero() || r.Intent != sentAtIntentPrefix+"99999999999999") {
			t.Fatalf("injected future payload row = intent %q sent_at %v, want raw payload with unknown stamp", r.Intent, r.SentAt)
		}
	}

	// Replay with a different stamp is a no-op: the first stamp wins.
	added, err := db.AddMessage(ctx, Message{
		IntakeID: "intake-sentat", MessageID: "u_known", SenderOpenID: "ou", Role: RoleUser,
		Text: "有源时间", SentAt: sent.Add(time.Minute),
	})
	if err != nil || added {
		t.Fatalf("replay added=%v err=%v, want idempotent no-op", added, err)
	}
	for _, r := range mustMessages(t, db, "intake-sentat") {
		if r.MessageID == "u_known" && r.SentAt.UnixMilli() != 1719000000123 {
			t.Fatalf("replay changed the persisted stamp to %v", r.SentAt)
		}
	}
}

func mustMessages(t *testing.T, db *Store, intakeID string) []Message {
	t.Helper()
	rows, err := db.Messages(context.Background(), intakeID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
