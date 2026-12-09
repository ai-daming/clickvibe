package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
)

const (
	executionTestAnchor    = "execution-card:1b-coach/mr-1b#23"
	executionTestUpdateKey = executionTestAnchor + "/update/501"
	executionTestCardMsg   = "om_anchor_card"
)

// seedOutboxRow enqueues one pending row, defaulting to an execution-card
// update payload for executionTestUpdateKey's anchor.
func seedOutboxRow(t *testing.T, db *Store, key string, payload []byte) {
	t.Helper()
	if payload == nil {
		var err error
		payload, err = json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", IntakeCard: &IntakeCard{
			Anchor: executionTestAnchor, Phase: "running", Timeline: []string{"已派发 Worker #7"},
			ExecutionSteps: []ExecutionStep{{Text: "运行测试", At: time.UnixMilli(1700000000000).UTC(), Count: 2}},
			Workers:        []ExecutionWorker{{RunID: 7, Title: "Worker #7", Status: "running"}},
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	queued, err := db.EnqueueOutbox(context.Background(), Outbox{
		Key: key, IssueKey: "1b-coach/mr-1b#23", Bot: "main-bot", ChatID: "oc_group",
		RootMessageID: "om_topic_root", Payload: payload,
	})
	if err != nil || !queued {
		t.Fatalf("seed %s: queued=%v err=%v", key, queued, err)
	}
}

// claimedMarker reads a row's journaled patch marker back.
func claimedMarker(t *testing.T, db *Store, key string) string {
	t.Helper()
	item, err := db.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return p.ExecutionCardPatchMessageID
}

func TestBeginExecutionCardPatchClaimDurabilityAndReceipts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedOutboxRow(t, db, executionTestUpdateKey, nil)

	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	// Payload-only checkpoint: status and receipt fields stay untouched.
	if p.ExecutionCardPatchMessageID != executionTestCardMsg || item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("claimed row: %s %+v", p.ExecutionCardPatchMessageID, item)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || claimed {
		t.Fatalf("duplicate claim: claimed=%v err=%v", claimed, err)
	}
	// The committed claim survives a restart and re-verifies read-only.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || claimed {
		t.Fatalf("restarted claim: claimed=%v err=%v", claimed, err)
	}
	// Only a confirmed PATCH completes the row and sets its message id.
	if err := db.CompleteOutbox(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim past completion: %v", err)
	}
	if item, err = db.OutboxItem(ctx, executionTestUpdateKey); err != nil {
		t.Fatal(err)
	}
	if item.Status != OutboxSent || item.MessageID != executionTestCardMsg {
		t.Fatalf("confirmed receipt: %+v", item)
	}
}

func TestBeginExecutionCardPatchRefusals(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedOutboxRow(t, db, executionTestUpdateKey, nil)

	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, "om_card_a"); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// A stale caller with a different target is refused without mutation.
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, "om_card_b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target: %v", err)
	}
	if marker := claimedMarker(t, db, executionTestUpdateKey); marker != "om_card_a" {
		t.Fatalf("refusal mutated the row: %s", marker)
	}

	// Non-update, non-execution and broken rows never claim.
	seedOutboxRow(t, db, executionTestAnchor, nil)
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor, "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("anchor card: %v", err)
	}
	seedOutboxRow(t, db, "hint:1b-coach/mr-1b#23:stale:om_9/update/1",
		[]byte(`{"intake_card":{"anchor":"hint:1b-coach/mr-1b#23:stale:om_9"}}`))
	if _, err := db.BeginExecutionCardPatch(ctx, "hint:1b-coach/mr-1b#23:stale:om_9/update/1", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-execution anchor: %v", err)
	}
	seedOutboxRow(t, db, executionTestAnchor+"/resume/2",
		[]byte(`{"intake_card":{"anchor":"`+executionTestAnchor+`"}}`))
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor+"/resume/2", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-update key: %v", err)
	}
	seedOutboxRow(t, db, "reply:text", []byte(`{"text":"hi","reply_to":"om_topic_root"}`))
	if _, err := db.BeginExecutionCardPatch(ctx, "reply:text", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("text-only row: %v", err)
	}
	seedOutboxRow(t, db, "broken", []byte("not json"))
	if _, err := db.BeginExecutionCardPatch(ctx, "broken", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("undecodable payload: %v", err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, "missing/update/1", "om_x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, ""); err == nil {
		t.Fatal("empty target message id must fail")
	}
}

func TestBeginExecutionCardPatchConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedOutboxRow(t, db, executionTestUpdateKey, nil)

	const claimers = 8
	wins, failures := make(chan bool, claimers), make(chan error, claimers)
	for i := 0; i < claimers; i++ {
		go func() {
			claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg)
			wins <- claimed
			failures <- err
		}()
	}
	claimedOnce := 0
	for i := 0; i < claimers; i++ {
		if err := <-failures; err != nil {
			t.Fatalf("concurrent claim: %v", err)
		}
		if <-wins {
			claimedOnce++
		}
	}
	if claimedOnce != 1 {
		t.Fatalf("exactly one concurrent claim must win, got %d", claimedOnce)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || claimed {
		t.Fatalf("post-race verification: claimed=%v err=%v", claimed, err)
	}
}

func TestParkExecutionCardPatchHumanReconciliation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedOutboxRow(t, db, executionTestUpdateKey, nil)
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}

	// Park refusals while the checkpoint is pending: unclaimed, non-card,
	// mismatched and invalid targets never mutate anything.
	unclaimed := executionTestAnchor + "/update/502"
	seedOutboxRow(t, db, unclaimed, nil)
	if err := db.ParkExecutionCardPatch(ctx, unclaimed, executionTestCardMsg); !errors.Is(err, ErrConflict) {
		t.Fatalf("unclaimed row: %v", err)
	}
	seedOutboxRow(t, db, "reply:text", []byte(`{"text":"hi","reply_to":"om_topic_root"}`))
	if err := db.ParkExecutionCardPatch(ctx, "reply:text", executionTestCardMsg); !errors.Is(err, ErrConflict) {
		t.Fatalf("text-only row: %v", err)
	}
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target: %v", err)
	}
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, ""); err == nil {
		t.Fatal("empty target must fail")
	}
	if err := db.ParkExecutionCardPatch(ctx, "missing/update/9", executionTestCardMsg); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if item, err := db.OutboxItem(ctx, executionTestUpdateKey); err != nil {
		t.Fatal(err)
	} else if item.Status != OutboxPending || claimedMarker(t, db, executionTestUpdateKey) != executionTestCardMsg {
		t.Fatalf("refusal mutated the row: %+v marker=%s", item, claimedMarker(t, db, executionTestUpdateKey))
	}

	// The committed checkpoint survives a restart and then parks.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatalf("park committed checkpoint: %v", err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	// Parked rows keep the journaled target and an empty receipt.
	if item.Status != OutboxParked || item.MessageID != "" ||
		claimedMarker(t, db, executionTestUpdateKey) != executionTestCardMsg {
		t.Fatalf("parked row: %+v marker=%s", item, claimedMarker(t, db, executionTestUpdateKey))
	}

	// Parked rows leave PendingOutbox and show up in ListParkedOutbox.
	pending, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range pending {
		if p.Key == executionTestUpdateKey {
			t.Fatalf("parked row still pending: %+v", p)
		}
	}
	parked, err := db.ListParkedOutbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(parked) != 1 || parked[0].Key != executionTestUpdateKey {
		t.Fatalf("parked listing: %+v", parked)
	}

	// Parking the same already-parked row with the same target is idempotent;
	// a stale target on the parked row is still refused.
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatalf("idempotent park: %v", err)
	}
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target on parked row: %v", err)
	}

	// A confirmed send is never overwritten by parking.
	confirmed := executionTestAnchor + "/update/503"
	seedOutboxRow(t, db, confirmed, nil)
	if claimed, err := db.BeginExecutionCardPatch(ctx, confirmed, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("claim confirmed: claimed=%v err=%v", claimed, err)
	}
	if err := db.CompleteOutbox(ctx, confirmed, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	if err := db.ParkExecutionCardPatch(ctx, confirmed, executionTestCardMsg); !errors.Is(err, ErrConflict) {
		t.Fatalf("park a sent row: %v", err)
	}
	if item, err = db.OutboxItem(ctx, confirmed); err != nil {
		t.Fatal(err)
	}
	if item.Status != OutboxSent || item.MessageID != executionTestCardMsg {
		t.Fatalf("park disturbed the sent row: %+v", item)
	}
}

func TestBeginExecutionCardPatchPreservesUnknownPayloadKeys(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	// A pre-marker payload from an older binary, with unknown keys/numbers.
	seedOutboxRow(t, db, executionTestUpdateKey, []byte(`{"text":"","reply_to":"om_topic_root",`+
		`"intake_card":{"anchor":"`+executionTestAnchor+`","phase":"running"},`+
		`"legacy_hint":{"n":42,"s":"keep"},"legacy_steps":[{"t":"a","v":7}]}`))

	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("claim on legacy payload: claimed=%v err=%v", claimed, err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields[executionCardPatchMarker]) != `"`+executionTestCardMsg+`"` {
		t.Fatalf("marker: %s", fields[executionCardPatchMarker])
	}
	if string(fields["legacy_hint"]) != `{"n":42,"s":"keep"}` || string(fields["legacy_steps"]) != `[{"t":"a","v":7}]` {
		t.Fatalf("unknown keys must survive byte-exact: %s %s", fields["legacy_hint"], fields["legacy_steps"])
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.ExecutionCardPatchMessageID != executionTestCardMsg || p.IntakeCard == nil ||
		p.IntakeCard.Anchor != executionTestAnchor {
		t.Fatalf("struct decode of stamped payload: %+v", p)
	}
}

const intakeTestAnchor = "notice:intake:in_9:card:om_latest"

// TestCardPatchMethodsAcceptIntakeUpdateRows generalizes the durable claim
// and park to ordinary Intake progress rows: anchor-suffixed final rows,
// <anchor>/update/ rows, reply keys and promote receipts (the shapes
// internal/intake/runner.go writes) all claim, re-verify and park like
// execution-card updates, while anchor rows and non-recognized anchors stay
// refused.
func TestCardPatchMethodsAcceptIntakeUpdateRows(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	anchorJSON := `"intake_card":{"anchor":"` + intakeTestAnchor + `"`
	shapes := []struct{ key, payload string }{
		{intakeTestAnchor + "/dedupe-retry", `{"text":"相似 Issue 核对未完成","reply_to":"om_root",` + anchorJSON + `,"finished":true,"card_only":true}}`},
		{intakeTestAnchor + "/update/1", `{"reply_to":"om_root",` + anchorJSON + `,"phase":"intake","timeline":["已派发"]}}`},
		{"notice:intake:in_9:reply:om_latest", `{"text":"收到","reply_to":"om_root",` + anchorJSON + `,"finished":true}}`},
		{"notify:1b-coach/mr-1b#23:promoted", `{"text":"已创建 Issue","reply_to":"om_root",` + anchorJSON + `,"finished":true}}`},
	}
	for i, s := range shapes {
		seedOutboxRow(t, db, s.key, []byte(s.payload))
		target := fmt.Sprintf("om_intake_card_%d", i)
		if claimed, err := db.BeginExecutionCardPatch(ctx, s.key, target); err != nil || !claimed {
			t.Fatalf("claim %s: claimed=%v err=%v", s.key, claimed, err)
		}
		if claimed, err := db.BeginExecutionCardPatch(ctx, s.key, target); err != nil || claimed {
			t.Fatalf("re-verify %s: claimed=%v err=%v", s.key, claimed, err)
		}
		item, err := db.OutboxItem(ctx, s.key)
		if err != nil {
			t.Fatal(err)
		}
		if item.Status != OutboxPending || item.MessageID != "" || claimedMarker(t, db, s.key) != target {
			t.Fatalf("claim must only journal the marker %s: %+v marker=%s", s.key, item, claimedMarker(t, db, s.key))
		}
		if err := db.ParkExecutionCardPatch(ctx, s.key, target); err != nil {
			t.Fatalf("park %s: %v", s.key, err)
		}
		if item, err = db.OutboxItem(ctx, s.key); err != nil {
			t.Fatal(err)
		}
		if item.Status != OutboxParked || item.MessageID != "" || claimedMarker(t, db, s.key) != target {
			t.Fatalf("parked %s must keep marker and empty receipt: %+v marker=%s",
				s.key, item, claimedMarker(t, db, s.key))
		}
	}

	// The Intake anchor row itself is sent once, never patched or parked.
	seedOutboxRow(t, db, intakeTestAnchor,
		[]byte(`{"reply_to":"om_root",`+anchorJSON+`,"phase":"intake"}}`))
	if _, err := db.BeginExecutionCardPatch(ctx, intakeTestAnchor, "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("intake anchor row claim: %v", err)
	}
	if err := db.ParkExecutionCardPatch(ctx, intakeTestAnchor, "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("intake anchor row park: %v", err)
	}
	// An unrecognized anchor shape (no :card: component) is still refused.
	const replyAnchor = "notice:intake:in_9:reply:om_other"
	seedOutboxRow(t, db, replyAnchor+"/x", []byte(`{"text":"hi","intake_card":{"anchor":"`+replyAnchor+`"}}`))
	if _, err := db.BeginExecutionCardPatch(ctx, replyAnchor+"/x", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("unrecognized anchor: %v", err)
	}
}

// TestPrepareCardPatchTextFallback covers the durable conversion of a
// claimed, pending, finished text-bearing Intake final row into an ordinary
// text row (only intake_card and the patch marker leave the payload, the
// row key/routing/status stay), the refusals for every other row, and
// prior-key compatibility with rows journaled by older binaries.
func TestPrepareCardPatchTextFallback(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const fallbackKey = intakeTestAnchor + "/dedupe-retry"
	const target = "om_final_card"
	seedOutboxRow(t, db, fallbackKey, []byte(`{"text":"最终答复：已修复","reply_to":"om_root","mention_open_ids":["ou_a"],`+
		`"intake_card":{"anchor":"`+intakeTestAnchor+`","finished":true},"legacy_hint":{"n":42}}`))
	if claimed, err := db.BeginExecutionCardPatch(ctx, fallbackKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}

	// Guards: mismatched/empty target and missing rows never convert.
	if err := db.PrepareCardPatchTextFallback(ctx, fallbackKey, "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target: %v", err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, fallbackKey, ""); err == nil {
		t.Fatal("empty target must fail")
	}
	if err := db.PrepareCardPatchTextFallback(ctx, "missing", target); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if got := claimedMarker(t, db, fallbackKey); got != target {
		t.Fatalf("refusal mutated the row: %s", got)
	}

	// Other shapes are refused: unclaimed, CardOnly, unfinished, text-less,
	// parked, sent, anchor-keyed and plain-text rows.
	claim := func(key, payload string) string {
		t.Helper()
		seedOutboxRow(t, db, key, []byte(payload))
		target := "om_" + key
		if claimed, err := db.BeginExecutionCardPatch(ctx, key, target); err != nil || !claimed {
			t.Fatalf("claim %s: claimed=%v err=%v", key, claimed, err)
		}
		return target
	}
	card := func(extra string) string {
		return `{"text":"x","reply_to":"om_root","intake_card":{"anchor":"` + intakeTestAnchor + `"` + extra + `}}`
	}
	unclaimed := intakeTestAnchor + "/issue-unknown"
	seedOutboxRow(t, db, unclaimed, []byte(card(",\"finished\":true")))
	if err := db.PrepareCardPatchTextFallback(ctx, unclaimed, "om_any"); !errors.Is(err, ErrConflict) {
		t.Fatalf("unclaimed row: %v", err)
	}
	cardOnly := intakeTestAnchor + "/hold"
	claim(cardOnly, card(",\"finished\":true,\"card_only\":true"))
	if err := db.PrepareCardPatchTextFallback(ctx, cardOnly, "om_"+cardOnly); !errors.Is(err, ErrConflict) {
		t.Fatalf("card-only row: %v", err)
	}
	progress := intakeTestAnchor + "/update/2"
	claim(progress, card(""))
	if err := db.PrepareCardPatchTextFallback(ctx, progress, "om_"+progress); !errors.Is(err, ErrConflict) {
		t.Fatalf("unfinished row: %v", err)
	}
	textless := intakeTestAnchor + "/dedupe-retry-2"
	claim(textless, `{"reply_to":"om_root","intake_card":{"anchor":"`+intakeTestAnchor+`","finished":true}}`)
	if err := db.PrepareCardPatchTextFallback(ctx, textless, "om_"+textless); !errors.Is(err, ErrConflict) {
		t.Fatalf("text-less row: %v", err)
	}
	parked := intakeTestAnchor + "/parked"
	parkedTarget := claim(parked, card(",\"finished\":true"))
	if err := db.ParkExecutionCardPatch(ctx, parked, parkedTarget); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, parked, parkedTarget); !errors.Is(err, ErrConflict) {
		t.Fatalf("parked row: %v", err)
	}
	sent := intakeTestAnchor + "/sent"
	sentTarget := claim(sent, card(",\"finished\":true"))
	if err := db.CompleteOutbox(ctx, sent, sentTarget); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, sent, sentTarget); !errors.Is(err, ErrConflict) {
		t.Fatalf("sent row: %v", err)
	}
	seedOutboxRow(t, db, "plain:text", []byte(`{"text":"hi","reply_to":"om_root"}`))
	if err := db.PrepareCardPatchTextFallback(ctx, "plain:text", "om_any"); !errors.Is(err, ErrConflict) {
		t.Fatalf("plain text row: %v", err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, intakeTestAnchor, "om_any"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("anchor row not seeded: %v", err)
	}

	// The claimed finished text-bearing row converts durably: only
	// intake_card and the marker leave the payload; text, routing, unknown
	// fields, the row key, status pending and the receipt stay.
	if err := db.PrepareCardPatchTextFallback(ctx, fallbackKey, target); err != nil {
		t.Fatalf("fallback: %v", err)
	}
	item, err := db.OutboxItem(ctx, fallbackKey)
	if err != nil {
		t.Fatal(err)
	}
	if item.Status != OutboxPending || item.MessageID != "" || item.Bot != "main-bot" ||
		item.ChatID != "oc_group" || item.RootMessageID != "om_topic_root" || item.IssueKey != "1b-coach/mr-1b#23" {
		t.Fatalf("converted row must keep status/routing/receipt: %+v", item)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(item.Payload, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields[intakeCardMarker]; ok || string(fields[executionCardPatchMarker]) != "" {
		t.Fatalf("conversion must remove only intake_card and the marker: %s", item.Payload)
	}
	if string(fields["text"]) != `"最终答复：已修复"` || string(fields["reply_to"]) != `"om_root"` ||
		string(fields["mention_open_ids"]) != `["ou_a"]` || string(fields["legacy_hint"]) != `{"n":42}` {
		t.Fatalf("converted payload must keep the rest byte-exact: %s", item.Payload)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.Text != "最终答复：已修复" {
		t.Fatalf("converted row must decode as ordinary text: %+v", p)
	}
	// No second card PATCH is possible and the conversion is one-shot.
	if _, err := db.BeginExecutionCardPatch(ctx, fallbackKey, target); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim a converted row: %v", err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, fallbackKey, target); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-fallback: %v", err)
	}

	// Prior-key compatibility: a row journaled by an older binary (marker
	// already in the payload under the same JSON key) re-verifies read-only
	// and converts through the identical path.
	const legacyKey = intakeTestAnchor + "/legacy"
	seedOutboxRow(t, db, legacyKey, []byte(`{"text":"旧版结果","reply_to":"om_root","intake_card":{"anchor":"`+
		intakeTestAnchor+`","finished":true},"execution_card_patch_message_id":"om_legacy_target"}`))
	if claimed, err := db.BeginExecutionCardPatch(ctx, legacyKey, "om_legacy_target"); err != nil || claimed {
		t.Fatalf("legacy journaled row re-verify: claimed=%v err=%v", claimed, err)
	}
	if err := db.PrepareCardPatchTextFallback(ctx, legacyKey, "om_legacy_target"); err != nil {
		t.Fatalf("legacy fallback: %v", err)
	}
	item, err = db.OutboxItem(ctx, legacyKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != "旧版结果" || item.Status != OutboxPending {
		t.Fatalf("legacy converted row: %+v payload=%s", item, item.Payload)
	}
}

// outboxEvidenceRow enqueues one pending row with an explicit recipient and
// an anchored-card payload, for supersession evidence scenarios.
func outboxEvidenceRow(t *testing.T, db *Store, key, anchor, bot, chatID string, cardOnly bool) {
	t.Helper()
	payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root",
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: cardOnly, Phase: "reviewing"}})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.EnqueueOutbox(context.Background(), Outbox{
		Key: key, Bot: bot, ChatID: chatID, Payload: payload,
	})
	if err != nil || !queued {
		t.Fatalf("seed evidence %s: queued=%v err=%v", key, queued, err)
	}
}

// TestBeginExecutionCardPatchSupersededEvidence pins the authoritative
// supersession leg of the common PATCH checkpoint transaction: a first claim
// is refused with ErrOutboxSuperseded — distinctly from an already-claimed
// re-verify and from storage errors — when a strictly newer row of the same
// anchored card, same recipient and same durable target carries a confirmed
// receipt or a journaled dispatch checkpoint, under the real production
// final-key shapes. Queued, failed pre-dispatch, receipt-less,
// differently-targeted, differently-anchored, differently-addressed and
// LIKE-adjacent rows are never evidence, and a refusal never mutates the row.
func TestBeginExecutionCardPatchSupersededEvidence(t *testing.T) {
	ctx := context.Background()
	const otherAnchor = "execution-card:1b-coach/mr-1b#24"

	// Superseding evidence: refused with ErrOutboxSuperseded, row untouched.
	for _, tc := range []struct {
		name      string
		anchor    string
		evidence  func(db *Store, target string)
		wantProof string // bounded cause fragment naming the evidence kind
	}{
		{"newer sent receipt", executionTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", target); err != nil {
				t.Fatal(err)
			}
		}, supersededByReceipt},
		{"intake card-only hold sent receipt", intakeTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, intakeTestAnchor+"/hold", intakeTestAnchor, "main-bot", "oc_group", true)
			if err := db.CompleteOutbox(ctx, intakeTestAnchor+"/hold", target); err != nil {
				t.Fatal(err)
			}
		}, supersededByReceipt},
		{"newer journaled pending row", executionTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor+"/update/900", target); err != nil || !claimed {
				t.Fatalf("journal evidence: claimed=%v err=%v", claimed, err)
			}
		}, supersededByJournal},
		{"newer parked journaled row", executionTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor+"/update/900", target); err != nil || !claimed {
				t.Fatalf("journal evidence: claimed=%v err=%v", claimed, err)
			}
			if err := db.ParkExecutionCardPatch(ctx, executionTestAnchor+"/update/900", target); err != nil {
				t.Fatal(err)
			}
		}, supersededByJournal},
		{"intake reply-key sent receipt", intakeTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, "notice:intake:in_9:reply:om_latest", intakeTestAnchor, "main-bot", "oc_group", false)
			if err := db.CompleteOutbox(ctx, "notice:intake:in_9:reply:om_latest", target); err != nil {
				t.Fatal(err)
			}
		}, supersededByReceipt},
		{"promote receipt sent", intakeTestAnchor, func(db *Store, target string) {
			outboxEvidenceRow(t, db, "notify:1b-coach/mr-1b#23:promoted", intakeTestAnchor, "main-bot", "oc_group", false)
			if err := db.CompleteOutbox(ctx, "notify:1b-coach/mr-1b#23:promoted", target); err != nil {
				t.Fatal(err)
			}
		}, supersededByReceipt},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			db := openTestStore(t)
			seedOutboxRow(t, db, executionTestUpdateKey, nil)
			if tc.anchor != executionTestAnchor {
				// Re-anchor the candidate row for the Intake-anchor shapes.
				seedIntakeStaleRow(t, db, executionTestUpdateKey, tc.anchor)
			}
			tc.evidence(db, executionTestCardMsg)

			_, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg)
			if !errors.Is(err, ErrOutboxSuperseded) {
				t.Fatalf("claim error %v, want ErrOutboxSuperseded", err)
			}
			if !strings.Contains(err.Error(), tc.wantProof) || !strings.Contains(err.Error(), executionTestCardMsg) {
				t.Fatalf("refusal must name the evidence kind and target: %v", err)
			}
			if err != nil && errors.Is(err, ErrConflict) {
				t.Fatal("supersession must stay distinct from ErrConflict")
			}
			item, err := db.OutboxItem(ctx, executionTestUpdateKey)
			if err != nil {
				t.Fatal(err)
			}
			if item.Status != OutboxPending || item.MessageID != "" || claimedMarker(t, db, executionTestUpdateKey) != "" {
				t.Fatalf("refusal mutated the row: %+v marker=%s", item, claimedMarker(t, db, executionTestUpdateKey))
			}
			// A later first claim still fails: the evidence is durable.
			if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
				t.Fatalf("repeated claim: %v", err)
			}
		})
	}

	// A stale ordinary finished TEXT-BEARING row is durably converted to an
	// ordinary text row inside the refusing transaction: the refusal reports
	// ErrOutboxSuperseded only after the conversion committed.
	t.Run("text-bearing stale row converts", func(t *testing.T) {
		db := openTestStore(t)
		seedOutboxRow(t, db, executionTestUpdateKey, []byte(`{"text":"评审完成，可合并。","reply_to":"om_topic_root",`+
			`"intake_card":{"anchor":"`+executionTestAnchor+`","finished":true}}`))
		outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
		if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
			t.Fatal(err)
		}
		if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
			t.Fatalf("claim error %v, want ErrOutboxSuperseded", err)
		}
		item, err := db.OutboxItem(ctx, executionTestUpdateKey)
		if err != nil {
			t.Fatal(err)
		}
		var p OutboundPayload
		if err := json.Unmarshal(item.Payload, &p); err != nil {
			t.Fatal(err)
		}
		if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != "评审完成，可合并。" ||
			item.Status != OutboxPending || item.MessageID != "" {
			t.Fatalf("converted row: %+v payload=%s", item, item.Payload)
		}
	})

	// A binding defines the effective recipient: evidence from the bound
	// bot/chat supersedes a row whose raw columns point elsewhere, and rows
	// outside the bound scope are not evidence.
	t.Run("binding defines effective recipient", func(t *testing.T) {
		db := openTestStore(t)
		seedOutboxRow(t, db, executionTestUpdateKey, nil)
		// Re-scope the candidate row: raw obsolete recipient, but the issue
		// is bound to the seed recipient (main-bot / oc_group).
		if err := db.Change(ctx, func(tx *Tx) error {
			if _, err := tx.Exec("UPDATE outbox SET bot='obsolete-bot', chat_id='obsolete-chat', issue_key='1b-coach/mr-1b#23' WHERE key=?", executionTestUpdateKey); err != nil {
				return err
			}
			_, err := tx.Exec("INSERT INTO thread_bindings(issue_key,bot,chat_id,created_at,updated_at) VALUES ('1b-coach/mr-1b#23','main-bot','oc_group',1,1)")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
		if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
			t.Fatal(err)
		}
		if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
			t.Fatalf("binding-scoped evidence: %v", err)
		}
		// A candidate outside the bound scope is not evidence.
		db2 := openTestStore(t)
		seedOutboxRow(t, db2, executionTestUpdateKey, nil)
		if err := db2.Change(ctx, func(tx *Tx) error {
			_, err := tx.Exec("UPDATE outbox SET bot='obsolete-bot', chat_id='obsolete-chat', issue_key='1b-coach/mr-1b#23' WHERE key=?", executionTestUpdateKey)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db2.Change(ctx, func(tx *Tx) error {
			_, err := tx.Exec("INSERT INTO thread_bindings(issue_key,bot,chat_id,created_at,updated_at) VALUES ('1b-coach/mr-1b#23','main-bot','oc_group',1,1)")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		outboxEvidenceRow(t, db2, executionTestAnchor+"/update/900", executionTestAnchor, "other-bot", "oc_other", true)
		if err := db2.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
			t.Fatal(err)
		}
		if claimed, err := db2.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
			t.Fatalf("out-of-scope evidence must not supersede: claimed=%v err=%v", claimed, err)
		}
	})

	// Non-evidence newer rows: the first claim succeeds.
	for _, tc := range []struct {
		name     string
		evidence func(db *Store)
	}{
		{"queued unclaimed newer row", func(db *Store) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
		}},
		{"newer sent receipt-less row", func(db *Store) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", ""); err != nil {
				t.Fatal(err)
			}
		}},
		{"newer sent different target", func(db *Store) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", "om_other_target"); err != nil {
				t.Fatal(err)
			}
		}},
		{"newer row of another anchor", func(db *Store) {
			outboxEvidenceRow(t, db, otherAnchor+"/update/900", otherAnchor, "main-bot", "oc_group", true)
			if err := db.CompleteOutbox(ctx, otherAnchor+"/update/900", executionTestCardMsg); err != nil {
				t.Fatal(err)
			}
		}},
		{"newer row other recipient", func(db *Store) {
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "other-bot", "oc_other", true)
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
				t.Fatal(err)
			}
		}},
		{"newer wrong-topic row same recipient", func(db *Store) {
			// Same bot/chat, but the newer row's topic (payload reply) is a
			// different thread: its receipt must never suppress a snapshot
			// recovered for the original topic.
			payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_other_topic",
				IntakeCard: &IntakeCard{Anchor: executionTestAnchor, CardOnly: true, Phase: "reviewing"}})
			if err != nil {
				t.Fatal(err)
			}
			queued, err := db.EnqueueOutbox(ctx, Outbox{Key: executionTestAnchor + "/update/900",
				Bot: "main-bot", ChatID: "oc_group", RootMessageID: "om_other_topic", Payload: payload})
			if err != nil || !queued {
				t.Fatalf("seed wrong-topic evidence: queued=%v err=%v", queued, err)
			}
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
				t.Fatal(err)
			}
		}},
		{"LIKE-adjacent marker never matches", func(db *Store) {
			// The journaled marker differs only where the target carries an
			// underscore; an unescaped LIKE would treat `_` as a wildcard and
			// false-positive on "om_anchorXcard".
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor+"/update/900", "om_anchorXcard"); err != nil || !claimed {
				t.Fatalf("adjacent-marker claim: claimed=%v err=%v", claimed, err)
			}
		}},
		{"definite rejection is not evidence despite old marker", func(db *Store) {
			// The newer row was claimed, Feishu definitively refused the
			// PATCH, and the row completed with an empty receipt: its old
			// marker never means the write landed.
			outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
			if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil || !claimed {
				t.Fatalf("rejection claim: claimed=%v err=%v", claimed, err)
			}
			if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", ""); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			db := openTestStore(t)
			seedOutboxRow(t, db, executionTestUpdateKey, nil)
			tc.evidence(db)
			claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg)
			if err != nil || !claimed {
				t.Fatalf("claim must succeed: claimed=%v err=%v", claimed, err)
			}
			if marker := claimedMarker(t, db, executionTestUpdateKey); marker != executionTestCardMsg {
				t.Fatalf("claim marker: %s", marker)
			}
		})
	}

	// Positive control for the wrong-topic regression above: the same
	// receipt delivered under the SAME topic is evidence and refuses the
	// claim.
	t.Run("same-topic receipt is evidence (positive control)", func(t *testing.T) {
		db := openTestStore(t)
		seedOutboxRow(t, db, executionTestUpdateKey, nil)
		outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
		if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
			t.Fatal(err)
		}
		if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
			t.Fatalf("same-topic receipt: %v, want ErrOutboxSuperseded", err)
		}
	})
}

// TestCardPatchRootScoping pins the shared root rules: the effective topic
// (ordinary payload reply, execution raw-then-binding fallback), the anchor
// eligibility (durable raw root equality, or the execution blank-anchor-root
// same-issue exception), and blank-root binding support in the evidence
// probe — an execution row whose topic only exists in the binding is
// superseded by evidence carrying the same binding root, not by evidence
// from another topic.
func TestCardPatchRootScoping(t *testing.T) {
	ctx := context.Background()
	card := func(replyTo, anchor string) OutboundPayload {
		return OutboundPayload{ReplyTo: replyTo, IntakeCard: &IntakeCard{Anchor: anchor}}
	}
	if got := EffectiveCardPatchRoot(card("om_r", executionTestAnchor), "om_raw", "om_bind"); got != "om_r" {
		t.Fatalf("ordinary effective root: %q", got)
	}
	if got := EffectiveCardPatchRoot(card("", executionTestAnchor), "om_raw", "om_bind"); got != "om_raw" {
		t.Fatalf("execution raw root fallback: %q", got)
	}
	if got := EffectiveCardPatchRoot(card("", executionTestAnchor), "", "om_bind"); got != "om_bind" {
		t.Fatalf("execution binding root fallback: %q", got)
	}
	if got := EffectiveCardPatchRoot(card("", intakeTestAnchor), "", "om_bind"); got != "" {
		t.Fatalf("ordinary blank reply stays blank: %q", got)
	}
	anchor := Outbox{RootMessageID: "om_root", IssueKey: "r#1"}
	if !CardPatchRootEligible(anchor, "om_root", false, "r#1") {
		t.Fatal("raw root equality must be eligible")
	}
	if CardPatchRootEligible(anchor, "om_other", true, "r#1") {
		t.Fatal("different root must not be eligible")
	}
	blank := Outbox{RootMessageID: "", IssueKey: "r#1"}
	if !CardPatchRootEligible(blank, "om_any", true, "r#1") {
		t.Fatal("execution blank-anchor same-issue exception must be eligible")
	}
	if CardPatchRootEligible(blank, "om_any", true, "r#2") {
		t.Fatal("different issue must not use the exception")
	}
	if CardPatchRootEligible(blank, "om_any", false, "r#1") {
		t.Fatal("ordinary rows never use the exception")
	}

	// Blank-root binding support in the evidence probe.
	db := openTestStore(t)
	blankRoot, err := json.Marshal(OutboundPayload{IntakeCard: &IntakeCard{
		Anchor: executionTestAnchor, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	seedOutboxRow(t, db, executionTestUpdateKey, blankRoot)
	if err := db.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec("UPDATE outbox SET root_message_id='' WHERE key=?", executionTestUpdateKey); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO thread_bindings(issue_key,bot,chat_id,root_message_id,created_at,updated_at)" +
			" VALUES ('1b-coach/mr-1b#23','main-bot','oc_group','om_bound_root',1,1)")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	bound, err := json.Marshal(OutboundPayload{IntakeCard: &IntakeCard{
		Anchor: executionTestAnchor, CardOnly: true, Phase: "reviewing"}})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.EnqueueOutbox(ctx, Outbox{Key: executionTestAnchor + "/update/900",
		IssueKey: "1b-coach/mr-1b#23", Payload: bound})
	if err != nil || !queued {
		t.Fatalf("seed bound candidate: queued=%v err=%v", queued, err)
	}
	if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
		t.Fatalf("binding blank-root evidence: %v, want ErrOutboxSuperseded", err)
	}
}

// seedIntakeStaleRow re-seeds the stale candidate row with an Intake anchor
// payload (same key, same recipient) for the Intake-shape supersession cases.
func seedIntakeStaleRow(t *testing.T, db *Store, key, anchor string) {
	t.Helper()
	payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root",
		IntakeCard: &IntakeCard{Anchor: anchor, Phase: "intake"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec("UPDATE outbox SET payload=? WHERE key=?", payload, key)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestBeginExecutionCardPatchSupersededAcrossRestart pins the reopen legs
// through the checkpoint transaction only: an unclaimed stale row is refused
// across an open/close cycle by a newer journaled checkpoint (possibly
// dispatched) and, once the receipt lands after the reopen, by the confirmed
// receipt; an already-claimed re-verify stays read-only (already claimed —
// never a new claim nor a supersession error).
func TestBeginExecutionCardPatchSupersededAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedOutboxRow(t, db, executionTestUpdateKey, nil)
	const newer = executionTestAnchor + "/update/901"
	outboxEvidenceRow(t, db, newer, executionTestAnchor, "main-bot", "oc_group", true)
	if claimed, err := db.BeginExecutionCardPatch(ctx, newer, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("newer claim: claimed=%v err=%v", claimed, err)
	}
	// The stale row is overdue: its attempt clock started two hours ago.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE outbox SET first_attempt_at=? WHERE key=?",
			time.Now().Add(-2*time.Hour).UnixMilli(), executionTestUpdateKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Before the receipt: the newer journaled checkpoint is already
	// possibly-dispatched evidence, even though the stale row is overdue.
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrOutboxSuperseded) {
		t.Fatalf("journal evidence across restart: %v", err)
	}

	// The receipt lands after the reopen: the evidence upgrades, and the
	// refusal keeps reporting the stronger kind.
	if err := db.CompleteOutbox(ctx, newer, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	_, err = db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg)
	if !errors.Is(err, ErrOutboxSuperseded) || !strings.Contains(err.Error(), supersededByReceipt) {
		t.Fatalf("receipt evidence after reopen: %v", err)
	}
}

// ---------------------------------------------------------------------------
// F5 recovery: an ambiguous journaled claimed preflight evidence final PATCH
// parks the original (journaled target kept, remote receipt empty) and
// stages ONE distinct plain-text recovery row in the separate exact
// recovery namespace, atomically. Legacy parked rows lazily stage the same
// recovery idempotently; only a recovery completed with a nonempty genuine
// remote id commits its matching handled internal receipt.

const recoveryTestIntake = "in_f5_store"

// seedPreflightNoticeRow enqueues one pending preflight notice row exactly
// as enqueuePreflightNotice persists it: finished Intake card on the
// expected same-batch anchor, nonempty trusted text, same-topic reply.
func seedPreflightNoticeRow(t *testing.T, db *Store, intakeID, through, root string) string {
	t.Helper()
	noticeKey := PreflightNoticeKey(intakeID, through)
	payload, err := json.Marshal(OutboundPayload{
		Text:    "点点核对了当前分支，发现已有对应功能。\n核对到的依据：\n- web/src/export.ts：导出入口已实装\n如果不需要再建 Issue，请回复确认关闭。",
		ReplyTo: root,
		IntakeCard: &IntakeCard{
			Anchor:   PreflightNoticeCardAnchor(noticeKey),
			Finished: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.EnqueueOutbox(context.Background(), Outbox{
		Key: noticeKey, Bot: "main-bot", ChatID: "oc_group",
		ThreadID: root, RootMessageID: root, Payload: payload,
	})
	if err != nil || !queued {
		t.Fatalf("seed notice %s: queued=%v err=%v", noticeKey, queued, err)
	}
	return noticeKey
}

// recoveryPayload decodes a row's payload for assertions.
func recoveryPayload(t *testing.T, db *Store, key string) (Outbox, OutboundPayload) {
	t.Helper()
	item, err := db.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return item, p
}

func TestPreflightRecoveryKeyNamespaceIsSeparateAndExact(t *testing.T) {
	notice := PreflightNoticeKey("in_x", "om_1")
	recovery := PreflightRecoveryKey("in_x", "om_1")
	if IsPreflightNoticeKey(recovery) || IsPreflightRecoveryKey(notice) {
		t.Fatalf("namespaces collide: notice=%s recovery=%s", notice, recovery)
	}
	if strings.HasPrefix(recovery, notice) {
		t.Fatalf("recovery key %s must never extend the notice key %s", recovery, notice)
	}
	if got := PreflightNoticeCardAnchor(notice); got != "notice:intake:in_x:card:om_1" {
		t.Fatalf("anchor derivation = %q", got)
	}
	if got := PreflightNoticeCardAnchor(recovery); got != "" {
		t.Fatalf("recovery key must derive no notice anchor, got %q", got)
	}
	if !IsPreflightNoticeKey(notice) || !IsPreflightRecoveryKey(recovery) {
		t.Fatal("own-namespace parses must hold")
	}
}

func TestParkPreflightNoticeWithRecoveryStagesPlainRecoveryAtomically(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	noticeKey := seedPreflightNoticeRow(t, db, recoveryTestIntake, through, root)
	if claimed, err := db.BeginExecutionCardPatch(ctx, noticeKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}

	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err != nil {
		t.Fatalf("park with recovery: %v", err)
	}
	item, err := db.OutboxItem(ctx, noticeKey)
	if err != nil {
		t.Fatal(err)
	}
	// Original stays parked with the journaled target and an empty receipt.
	if item.Status != OutboxParked || item.MessageID != "" ||
		claimedMarker(t, db, noticeKey) != target {
		t.Fatalf("parked notice = %+v marker=%s", item, claimedMarker(t, db, noticeKey))
	}
	// Exactly one plain-text recovery row, in the separate exact namespace.
	recoveryKey := PreflightRecoveryKey(recoveryTestIntake, through)
	rec, rp := recoveryPayload(t, db, recoveryKey)
	if rec.Status != OutboxPending || rec.MessageID != "" {
		t.Fatalf("recovery row = %+v, want pending without receipt", rec)
	}
	if rp.IntakeCard != nil || rp.ExecutionCardPatchMessageID != "" || rp.Reaction != "" {
		t.Fatalf("recovery payload must be plain text, got %+v", rp)
	}
	if rp.Text != "点点核对了当前分支，发现已有对应功能。\n核对到的依据：\n- web/src/export.ts：导出入口已实装\n如果不需要再建 Issue，请回复确认关闭。" {
		t.Fatalf("recovery text must be the original evidence/question byte-exact (no prefix): %q", rp.Text)
	}
	if rp.ReplyTo != root {
		t.Fatalf("recovery topic = %q, want %q", rp.ReplyTo, root)
	}
	// Route/recipient/thread guards ride the copied original routing.
	if rec.Bot != "main-bot" || rec.ChatID != "oc_group" || rec.ThreadID != root || rec.RootMessageID != root {
		t.Fatalf("recovery routing = %+v", rec)
	}

	// Re-parking the parked row with the same target re-stages idempotently.
	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err != nil {
		t.Fatalf("idempotent park: %v", err)
	}
	parked, err := db.ListParkedOutbox(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(parked) != 1 || parked[0].Key != noticeKey {
		t.Fatalf("parked listing = %+v", parked)
	}

	// Refusals never mutate: a stale target on the parked row is conflict.
	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, "om_other"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale target = %v, want ErrConflict", err)
	}
	if item, _ = db.OutboxItem(ctx, noticeKey); item.Status != OutboxParked || item.MessageID != "" {
		t.Fatalf("refusal disturbed the parked row: %+v", item)
	}
}

func TestParkPreflightNoticeWithRecoveryNarrowPredicate(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	noticeKey := seedPreflightNoticeRow(t, db, recoveryTestIntake, through, root)

	// Non-notice card rows park exactly like ParkExecutionCardPatch, with
	// no recovery staged for anything.
	seedOutboxRow(t, db, executionTestUpdateKey, nil)
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("execution claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkPreflightNoticeWithRecovery(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatalf("execution plain park: %v", err)
	}
	if item, _ := db.OutboxItem(ctx, executionTestUpdateKey); item.Status != OutboxParked {
		t.Fatalf("execution row = %+v, want plain parked", item)
	}

	// Unfinished, card-only and text-less notice shapes stay plain parks
	// without a recovery row.
	pristine, err := db.OutboxItem(ctx, noticeKey)
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(f func(p *OutboundPayload)) {
		t.Helper()
		var p OutboundPayload
		if err := json.Unmarshal(pristine.Payload, &p); err != nil {
			t.Fatal(err)
		}
		f(&p)
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		// Reset to a fresh unclaimed pending row with the mutated payload.
		stripped, err := removePayloadKeys(encoded, executionCardPatchMarker)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *Tx) error {
			_, err := tx.Exec("UPDATE outbox SET payload=?, status='pending' WHERE key=?", stripped, noticeKey)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if claimed, err := db.BeginExecutionCardPatch(ctx, noticeKey, target); err != nil || !claimed {
			t.Fatalf("re-claim mutated row: claimed=%v err=%v", claimed, err)
		}
		if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err != nil {
			t.Fatalf("plain park of non-qualifying notice: %v", err)
		}
		if parked, err := db.OutboxItem(ctx, noticeKey); err != nil || parked.Status != OutboxParked {
			t.Fatalf("non-qualifying notice = %+v (err=%v), want plain parked", parked, err)
		}
		if _, err := db.OutboxItem(ctx, PreflightRecoveryKey(recoveryTestIntake, through)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("recovery staged for a non-qualifying notice: %v", err)
		}
	}
	mutate(func(p *OutboundPayload) { p.IntakeCard.Finished = false })
	mutate(func(p *OutboundPayload) { p.IntakeCard.CardOnly = true })
	mutate(func(p *OutboundPayload) { p.Text = "   " })
	mutate(func(p *OutboundPayload) {
		p.IntakeCard.Anchor = PreflightNoticeCardAnchor(PreflightNoticeKey(recoveryTestIntake, "om_other_batch"))
	})
	mutate(func(p *OutboundPayload) { p.ReplyTo = "om_other_topic" })

	// A sent (receipted) notice row never parks nor stages.
	if err := db.CompleteOutbox(ctx, noticeKey, "om_sent"); !errors.Is(err, ErrConflict) {
		t.Fatalf("completing a parked row must refuse: %v", err)
	}
}

func TestStagePreflightRecoveryLegacyParkedRowIdempotent(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	noticeKey := seedPreflightNoticeRow(t, db, recoveryTestIntake, through, root)

	// Legacy park (old code path): parked without any recovery row.
	if claimed, err := db.BeginExecutionCardPatch(ctx, noticeKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkExecutionCardPatch(ctx, noticeKey, target); err != nil {
		t.Fatal(err)
	}
	if _, err := db.OutboxItem(ctx, PreflightRecoveryKey(recoveryTestIntake, through)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy park must not stage: %v", err)
	}

	if item, err := db.OutboxItem(ctx, noticeKey); err != nil {
		t.Fatalf("parked notice row: %v", err)
	} else if !item.CanStagePreflightRecovery() {
		t.Fatal("qualifying parked notice must report CanStagePreflightRecovery")
	}
	// Lazy staging on a later intake turn: staged once, then idempotent.
	staged, err := db.StagePreflightRecovery(ctx, noticeKey)
	if err != nil || !staged {
		t.Fatalf("lazy staging: staged=%v err=%v", staged, err)
	}
	staged, err = db.StagePreflightRecovery(ctx, noticeKey)
	if err != nil || staged {
		t.Fatalf("re-staging must dedupe: staged=%v err=%v", staged, err)
	}
	if _, err := db.OutboxItem(ctx, PreflightRecoveryKey(recoveryTestIntake, through)); err != nil {
		t.Fatalf("recovery row: %v", err)
	}

	// Narrow shapes: pending rows and missing rows never stage.
	noticeKey2 := seedPreflightNoticeRow(t, db, recoveryTestIntake, "om_m2", root)
	if item2, err := db.OutboxItem(ctx, noticeKey2); err != nil || item2.CanStagePreflightRecovery() {
		t.Fatalf("pending notice = %+v (err=%v), must not report stageable", item2, err)
	}
	if _, err := db.StagePreflightRecovery(ctx, noticeKey2); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending row staging = %v, want ErrConflict", err)
	}
	if _, err := db.StagePreflightRecovery(ctx, PreflightNoticeKey(recoveryTestIntake, "om_missing")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row staging = %v, want ErrNotFound", err)
	}
	// A parked non-notice row is never a recovery source.
	seedOutboxRow(t, db, executionTestUpdateKey, nil)
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("execution claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	if execItem, err := db.OutboxItem(ctx, executionTestUpdateKey); err != nil || execItem.CanStagePreflightRecovery() {
		t.Fatalf("parked non-notice row = %+v (err=%v), must not report stageable", execItem, err)
	}
	if _, err := db.StagePreflightRecovery(ctx, executionTestUpdateKey); !errors.Is(err, ErrConflict) {
		t.Fatalf("non-notice parked row staging = %v, want ErrConflict", err)
	}
}

// TestParkPreflightNoticeWithRecoveryRollbackRecovers proves the atomic
// contract on the real method: a staging failure (injected via a SQLite
// trigger refusing exactly the recovery-key INSERT) rolls the park back, so
// the row stays pending under its journal checkpoint; dropping the trigger
// lets the next park+stage succeed — the journal checkpoint recovers.
func TestParkPreflightNoticeWithRecoveryRollbackRecovers(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	noticeKey := seedPreflightNoticeRow(t, db, recoveryTestIntake, through, root)
	recoveryKey := PreflightRecoveryKey(recoveryTestIntake, through)
	if claimed, err := db.BeginExecutionCardPatch(ctx, noticeKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if _, err := db.db.ExecContext(ctx,
		"CREATE TRIGGER block_recovery_insert BEFORE INSERT ON outbox"+
			" WHEN NEW.key = '"+recoveryKey+"' BEGIN SELECT RAISE(ABORT, 'injected staging failure'); END"); err != nil {
		t.Fatal(err)
	}

	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err == nil {
		t.Fatal("staging failure must abort the whole park")
	}
	item, err := db.OutboxItem(ctx, noticeKey)
	if err != nil {
		t.Fatal(err)
	}
	// Rolled back: still pending under the journal checkpoint, receiptless.
	if item.Status != OutboxPending || item.MessageID != "" ||
		claimedMarker(t, db, noticeKey) != target {
		t.Fatalf("post-rollback row = %+v marker=%s", item, claimedMarker(t, db, noticeKey))
	}
	if _, err := db.OutboxItem(ctx, recoveryKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("staging failure must not leave the recovery row: %v", err)
	}

	// The journaled checkpoint recovers: without the trigger the same call
	// parks AND stages in one transaction.
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER block_recovery_insert"); err != nil {
		t.Fatal(err)
	}
	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err != nil {
		t.Fatalf("recovery after rollback: %v", err)
	}
	if item, err = db.OutboxItem(ctx, noticeKey); err != nil || item.Status != OutboxParked || item.MessageID != "" {
		t.Fatalf("recovered park = %+v (err=%v)", item, err)
	}
	if rec, err := db.OutboxItem(ctx, recoveryKey); err != nil || rec.Status != OutboxPending {
		t.Fatalf("recovered staging = %+v (err=%v)", rec, err)
	}
}

// TestCompleteOutboxPreflightRecoveryReceipt pins the hardened recovery
// completion contract: only a nonblank genuine remote id, distinct from the
// original journal target, completes the EXACT derived recovery row of a
// qualifying PARKED original — atomically writing ITS matching handled
// internal receipt. Blank ids, journal-target ids, fabricated recovery rows
// and missing originals are refused without touching any row; a receipt
// write failure rolls the whole completion back.
func TestCompleteOutboxPreflightRecoveryReceipt(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, recoveryTestIntake, "om_root_f5")
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	noticeKey := seedPreflightNoticeRow(t, db, recoveryTestIntake, through, root)
	if claimed, err := db.BeginExecutionCardPatch(ctx, noticeKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkPreflightNoticeWithRecovery(ctx, noticeKey, target); err != nil {
		t.Fatal(err)
	}
	recoveryKey := PreflightRecoveryKey(recoveryTestIntake, through)
	recItem, _ := recoveryPayload(t, db, recoveryKey)

	// A blank remote id never completes a recovery row.
	if err := db.CompleteOutbox(ctx, recoveryKey, "  "); !errors.Is(err, ErrConflict) {
		t.Fatalf("blank-id completion = %v, want ErrConflict", err)
	}
	if item, _ := db.OutboxItem(ctx, recoveryKey); item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("blank-id completion mutated the row: %+v", item)
	}
	// A remote id equal to the original journal target is refused.
	if err := db.CompleteOutbox(ctx, recoveryKey, target); !errors.Is(err, ErrConflict) {
		t.Fatalf("journal-target id completion = %v, want ErrConflict", err)
	}

	// A fabricated recovery-shaped row (arbitrary text) is rejected: no
	// sent state, no receipt.
	fabricated := PreflightRecoveryKey(recoveryTestIntake, "om_fake")
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: fabricated, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"fabricated text"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, fabricated, "om_fake_post"); !errors.Is(err, ErrConflict) {
		t.Fatalf("fabricated recovery completion = %v, want ErrConflict", err)
	}
	if item, _ := db.OutboxItem(ctx, fabricated); item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("fabricated recovery mutated: %+v", item)
	}
	// An existing original does not validate arbitrary routing or text.
	if _, err := db.db.ExecContext(ctx, "UPDATE outbox SET chat_id=? WHERE key=?", "oc_other", recoveryKey); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_route_post"); !errors.Is(err, ErrConflict) {
		t.Fatalf("routing-mismatch completion = %v, want ErrConflict", err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE outbox SET chat_id=?, payload=? WHERE key=?",
		recItem.ChatID, []byte(`{"text":"other evidence"}`), recoveryKey); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_other_post"); !errors.Is(err, ErrConflict) {
		t.Fatalf("payload-mismatch completion = %v, want ErrConflict", err)
	}
	if _, err := db.db.ExecContext(ctx, "UPDATE outbox SET payload=? WHERE key=?", recItem.Payload, recoveryKey); err != nil {
		t.Fatal(err)
	}
	if n := countReceiptRows(t, db, recoveryTestIntake); n != 0 {
		t.Fatalf("refusals wrote %d receipts, want 0", n)
	}

	// A receipt write failure fails the WHOLE completion atomically: the
	// recovery row stays pending and nothing is marked sent.
	receiptID := PreflightReceiptMessageID(recoveryKey)
	if _, err := db.db.ExecContext(ctx,
		"CREATE TRIGGER block_recovery_receipt BEFORE INSERT ON intake_messages"+
			" WHEN NEW.message_id = '"+receiptID+"' BEGIN SELECT RAISE(ABORT, 'injected receipt failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_recovery_post"); err == nil {
		t.Fatal("receipt failure must abort the whole recovery completion")
	}
	if item, _ := db.OutboxItem(ctx, recoveryKey); item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("failed receipt rolled back, got %+v", item)
	}
	if _, err := db.db.ExecContext(ctx, "DROP TRIGGER block_recovery_receipt"); err != nil {
		t.Fatal(err)
	}

	// The genuine recovery with a real POST remote id: sent + its own
	// matching receipt in the same transaction.
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_recovery_post"); err != nil {
		t.Fatalf("recovery completion: %v", err)
	}
	if item, _ := db.OutboxItem(ctx, recoveryKey); item.Status != OutboxSent || item.MessageID != "om_recovery_post" {
		t.Fatalf("completed recovery = %+v", item)
	}
	rows, err := db.Messages(ctx, recoveryTestIntake)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, r := range rows {
		if r.Intent == PreflightReceiptIntent {
			found++
			if r.MessageID != receiptID || !r.Handled || r.Role != RoleAssistant {
				t.Fatalf("receipt row = %+v, want handled assistant %s", r, receiptID)
			}
		}
	}
	if found != 1 {
		t.Fatalf("receipt rows = %d, want exactly the recovery receipt", found)
	}
	if err := db.CompleteOutbox(ctx, recoveryKey, "om_other_id"); !errors.Is(err, ErrConflict) {
		t.Fatalf("conflicting replay completion = %v, want ErrConflict", err)
	}
}

// Oversized persisted proof fails closed everywhere: completion of the
// original notice is refused while pending AND on the legacy already-sent
// path, oversized originals never stage a recovery, and fabricated
// recovery-shaped rows with oversized text are refused without receipts.
func TestCompleteOutboxRefusesOversizedPreflightProof(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedIntake(t, db, recoveryTestIntake, "om_root_f5")
	const through, root, target = "om_m1", "om_root_f5", "om_card_target"
	oversized := strings.Repeat("预检", 2000) // 4000 runes > budget
	noticeKey := PreflightNoticeKey(recoveryTestIntake, through)
	payload, err := json.Marshal(OutboundPayload{Text: oversized, ReplyTo: root,
		IntakeCard: &IntakeCard{Anchor: PreflightNoticeCardAnchor(noticeKey), Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: noticeKey, Bot: "main-bot", ChatID: "oc_group",
		ThreadID: root, RootMessageID: root, Payload: payload}); err != nil || !queued {
		t.Fatalf("seed oversized notice: queued=%v err=%v", queued, err)
	}

	// Pending completion refused; the row is untouched.
	if err := db.CompleteOutbox(ctx, noticeKey, "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("oversized completion = %v, want ErrConflict", err)
	}
	if item, _ := db.OutboxItem(ctx, noticeKey); item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("refusal mutated the row: %+v", item)
	}

	// The legacy already-sent path is refused too: no replay or upgrade can
	// record clipped proof as delivered.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.Exec("UPDATE outbox SET status='sent', message_id='om_legacy' WHERE key=?", noticeKey)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, noticeKey, "om_legacy"); !errors.Is(err, ErrConflict) {
		t.Fatalf("already-sent oversized proof replay = %v, want ErrConflict", err)
	}
	if item, _ := db.OutboxItem(ctx, noticeKey); item.Status != OutboxSent || item.MessageID != "om_legacy" {
		t.Fatalf("replay refusal mutated the row: %+v", item)
	}

	// An oversized original never stages a recovery: the qualifying
	// predicate refuses, so the row parks plain under its journal (fresh
	// pending row: the first one is already sent above).
	pendingKey := PreflightNoticeKey(recoveryTestIntake, "om_m2")
	payload2, err := json.Marshal(OutboundPayload{Text: oversized, ReplyTo: root,
		IntakeCard: &IntakeCard{Anchor: PreflightNoticeCardAnchor(pendingKey), Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: pendingKey, Bot: "main-bot", ChatID: "oc_group",
		ThreadID: root, RootMessageID: root, Payload: payload2}); err != nil || !queued {
		t.Fatalf("seed second oversized notice: queued=%v err=%v", queued, err)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, pendingKey, target); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if err := db.ParkPreflightNoticeWithRecovery(ctx, pendingKey, target); err != nil {
		t.Fatalf("plain park of oversized original: %v", err)
	}
	if item, _ := db.OutboxItem(ctx, pendingKey); item.Status != OutboxParked || item.MessageID != "" {
		t.Fatalf("oversized original = %+v, want plain parked", item)
	}
	if _, err := db.OutboxItem(ctx, PreflightRecoveryKey(recoveryTestIntake, "om_m2")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("recovery staged for an oversized original: %v", err)
	}

	// A fabricated recovery-shaped row with oversized text is refused.
	fake := PreflightRecoveryKey(recoveryTestIntake, through)
	if queued, err := db.EnqueueOutbox(ctx, Outbox{Key: fake, Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"` + oversized + `"}`)}); err != nil || !queued {
		t.Fatalf("seed fabricated recovery: queued=%v err=%v", queued, err)
	}
	if err := db.CompleteOutbox(ctx, fake, "om_rec"); !errors.Is(err, ErrConflict) {
		t.Fatalf("oversized recovery completion = %v, want ErrConflict", err)
	}
	if item, _ := db.OutboxItem(ctx, fake); item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("fabricated recovery mutated: %+v", item)
	}
	if n := countReceiptRows(t, db, recoveryTestIntake); n != 0 {
		t.Fatalf("oversized proofs produced %d receipts, want 0", n)
	}
}

// --- Issue #288: the exact rendered fallback text persists inside the
// existing conversion transactions, so the ordinary send now and on every
// retry delivers that identical text. ---

// TestPrepareCardPatchTextFallbackPersistsExactText pins the optional
// fallback text: it replaces the payload text inside the definite-rejection
// conversion transaction, the card and marker keys are removed, unknown
// payload keys survive byte-exact and the row stays a pending ordinary
// text row with its routing intact.
func TestPrepareCardPatchTextFallbackPersistsExactText(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedOutboxRow(t, db, executionTestUpdateKey, []byte(`{"text":"评审完成，可合并。","reply_to":"om_topic_root",`+
		`"unknown_future":{"keep":"me"},`+
		`"intake_card":{"anchor":"`+executionTestAnchor+`","finished":true}}`))
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	const fallback = "评审完成，可合并。\n🛠️ 组件接入\n23:46:14 · 已完成 · 交付"
	if err := db.PrepareCardPatchTextFallback(ctx, executionTestUpdateKey, executionTestCardMsg, CardPatchFallback{Text: fallback}); err != nil {
		t.Fatal(err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.ReplyTo != "om_topic_root" {
		t.Fatalf("converted payload lost routing or kept card data: %+v payload=%s", p, item.Payload)
	}
	if p.Text != fallback {
		t.Fatalf("persisted fallback text = %q, want the exact rendered text %q", p.Text, fallback)
	}
	if !strings.Contains(string(item.Payload), `"unknown_future":{"keep":"me"}`) {
		t.Fatalf("conversion dropped unknown payload keys: %s", item.Payload)
	}
	if item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("conversion touched status or receipt: %+v", item)
	}
}

func TestPrepareCardPatchTextFallbackMergedUsage(t *testing.T) {
	for _, tc := range []struct {
		name        string
		change      func(*OutboundPayload)
		superseded  bool
		noRendering bool
	}{
		{name: "claimed merged execution"},
		{name: "superseded before dispatch", superseded: true},
		{name: "live progress", change: func(p *OutboundPayload) {
			p.IntakeCard.Finished, p.IntakeCard.Phase = false, "running"
		}},
		{name: "other final", change: func(p *OutboundPayload) { p.IntakeCard.Phase = "cancelled" }},
		{name: "missing task", change: func(p *OutboundPayload) { p.ExecutionTaskID = "" }},
		{name: "missing usage", change: func(p *OutboundPayload) { p.IntakeCard.RunUsage = nil }},
		{name: "missing rendering", noRendering: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openTestStore(t)
			const key = executionTestAnchor + "/update/state/merged/3"
			p := OutboundPayload{
				ExecutionTaskID: "t1", ReplyTo: "om_topic_root", Text: "已合并交付",
				IntakeCard: &IntakeCard{Anchor: executionTestAnchor, Phase: "merged", CardOnly: true, Finished: true,
					RunUsage: map[int64]RunUsage{7: {Role: "worker", ActorID: "a", Model: "known", TokensIn: new(int64(1200))}}},
			}
			if tc.change != nil {
				tc.change(&p)
			}
			payload, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			seedOutboxRow(t, db, key, payload)
			const rendered = "已合并交付\n🛠️ 组件接入（known，入 1.2K）"
			fallback := CardPatchFallback{Text: rendered, History: p.IntakeCard}
			if tc.noRendering {
				fallback = CardPatchFallback{}
			}
			if tc.superseded {
				newer := executionTestAnchor + "/update/900"
				outboxEvidenceRow(t, db, newer, executionTestAnchor, "main-bot", "oc_group", true)
				if err := db.CompleteOutbox(ctx, newer, executionTestCardMsg); err != nil {
					t.Fatal(err)
				}
			}
			claimed, err := db.BeginExecutionCardPatch(ctx, key, executionTestCardMsg, fallback)
			if tc.superseded {
				if claimed || !errors.Is(err, ErrOutboxSuperseded) {
					t.Fatalf("superseded row unexpectedly claimed: %v, %v", claimed, err)
				}
			} else if err != nil || !claimed {
				t.Fatalf("claim: %v, %v", claimed, err)
			}
			err = db.PrepareCardPatchTextFallback(ctx, key, executionTestCardMsg, fallback)
			wantConversion := tc.change == nil && !tc.superseded && !tc.noRendering
			if wantConversion && err != nil || !wantConversion && !errors.Is(err, ErrConflict) {
				t.Fatalf("conversion=%v, got %v", wantConversion, err)
			}
			item, err := db.OutboxItem(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			var saved OutboundPayload
			if err := json.Unmarshal(item.Payload, &saved); err != nil {
				t.Fatal(err)
			}
			if wantConversion {
				if saved.IntakeCard != nil || saved.ExecutionCardPatchMessageID != "" || saved.Text != rendered ||
					saved.ArchivedExecutionCard == nil || saved.ArchivedExecutionCard.RunUsage[7].Model != "known" ||
					saved.ReplyTo != p.ReplyTo || item.Bot != "main-bot" || item.ChatID != "oc_group" ||
					item.Status != OutboxPending || item.MessageID != "" {
					t.Fatalf("conversion lost text, history or routing: %+v payload=%s", item, item.Payload)
				}
			} else if saved.IntakeCard == nil || saved.Text != p.Text || saved.ArchivedExecutionCard != nil ||
				(tc.superseded && saved.ExecutionCardPatchMessageID != "") {
				t.Fatalf("refusal unexpectedly converted the row: %s", item.Payload)
			}
		})
	}
}

// TestBeginExecutionCardPatchSupersededPersistsFallbackText pins the stale
// conversion leg: the refusing first claim converts the text-bearing final
// inside its transaction to the exact rendered fallback, not the original
// payload text.
func TestBeginExecutionCardPatchSupersededPersistsFallbackText(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedOutboxRow(t, db, executionTestUpdateKey, []byte(`{"text":"评审完成，可合并。","reply_to":"om_topic_root",`+
		`"intake_card":{"anchor":"`+executionTestAnchor+`","finished":true}}`))
	outboxEvidenceRow(t, db, executionTestAnchor+"/update/900", executionTestAnchor, "main-bot", "oc_group", true)
	if err := db.CompleteOutbox(ctx, executionTestAnchor+"/update/900", executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	const fallback = "评审完成，可合并。\n🧑‍✈️ Lead\n23:46:13 · 已开始"
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg, CardPatchFallback{Text: fallback}); !errors.Is(err, ErrOutboxSuperseded) {
		t.Fatalf("claim error %v, want ErrOutboxSuperseded", err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard != nil || p.ExecutionCardPatchMessageID != "" || p.Text != fallback ||
		item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("stale conversion lost the exact fallback: %+v payload=%s", p, item.Payload)
	}
}

// TestIntakeCardMergedStatsOptionalRoundtrip covers the issue #292 optional
// merged statistics fields on the durable payload: a legacy payload without
// merged_timing/merged_tokens decodes with empty fields and marshals back
// without the keys (omitempty), while populated values survive a durable
// enqueue → read roundtrip verbatim.
func TestIntakeCardMergedStatsOptionalRoundtrip(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	// Legacy merged payload: only the pre-#292 keys, decoded unchanged.
	seedOutboxRow(t, db, executionTestUpdateKey, []byte(`{"text":"","reply_to":"om_topic_root",`+
		`"intake_card":{"anchor":"`+executionTestAnchor+`","phase":"merged",`+
		`"pr_url":"https://github.com/octo/demo/pull/9","merged_title":"合并交付"}}`))
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	var legacy OutboundPayload
	if err := json.Unmarshal(item.Payload, &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.IntakeCard == nil || legacy.IntakeCard.Phase != "merged" ||
		legacy.IntakeCard.MergedTitle != "合并交付" ||
		legacy.IntakeCard.MergedTiming != "" || legacy.IntakeCard.MergedTokens != "" {
		t.Fatalf("legacy decode = %+v, want empty MergedTiming/MergedTokens", legacy.IntakeCard)
	}

	// omitempty: a card without the fields marshals without the new keys.
	data, err := json.Marshal(OutboundPayload{Text: "x", IntakeCard: &IntakeCard{
		Anchor: executionTestAnchor, Phase: "merged", PRURL: "https://github.com/octo/demo/pull/9",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "merged_timing") || strings.Contains(string(data), "merged_tokens") {
		t.Fatalf("empty stats keys leaked into the payload: %s", data)
	}

	// Populated fields survive a durable enqueue → read roundtrip.
	const timing, tokens = "总耗时 2分13秒", "输入 1,234 · 输出 567"
	payload, err := json.Marshal(OutboundPayload{Text: "x", IntakeCard: &IntakeCard{
		Anchor: executionTestAnchor, Phase: "merged", MergedTiming: timing, MergedTokens: tokens,
	}})
	if err != nil {
		t.Fatal(err)
	}
	seedOutboxRow(t, db, executionTestAnchor+"/update/292", payload)
	item, err = db.OutboxItem(ctx, executionTestAnchor+"/update/292")
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.IntakeCard == nil || p.IntakeCard.MergedTiming != timing || p.IntakeCard.MergedTokens != tokens {
		t.Fatalf("roundtrip lost the stats: %+v payload=%s", p.IntakeCard, item.Payload)
	}
}

func TestCompleteOutboxRecordsOnlyConfirmedPlainScopeDelivery(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t)
	in := seedIntake(t, db, "in_scope_delivery", "om_scope_root")
	tests := []struct {
		name, id string
		change   func(*OutboundPayload)
		proven   bool
	}{
		{name: "plain", id: "om_reply", proven: true},
		{name: "empty"},
		{name: "whitespace", id: " "},
		{name: "other topic", id: "om_other", change: func(p *OutboundPayload) { p.ReplyTo = "wrong-topic" }},
		{name: "card", id: "om_card", change: func(p *OutboundPayload) { p.IntakeCard = &IntakeCard{Finished: true} }},
		{name: "oversized", id: "om_clipped", change: func(p *OutboundPayload) {
			p.Text = strings.Repeat("字", feishu.MaxPlainOutgoingRunes+1)
		}},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			through := fmt.Sprintf("om_scope_%d", i)
			key := "notice:intake:" + in.ID + ":scope:" + through
			payload := OutboundPayload{Text: "请核对业务范围，确认建单。", ReplyTo: in.RootMessageID}
			if tc.change != nil {
				tc.change(&payload)
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.EnqueueOutbox(ctx, Outbox{Key: key, Bot: in.Bot, ChatID: in.ChatID, Payload: body}); err != nil {
				t.Fatal(err)
			}
			count := func() int {
				t.Helper()
				rows, err := db.Messages(ctx, in.ID)
				if err != nil {
					t.Fatal(err)
				}
				var n int
				for _, r := range rows {
					if r.MessageID == IntakeScopeReceiptMessageID(key) {
						n++
						if r.Intent != IntakeScopeReceiptIntent || r.Role != RoleAssistant || !r.Handled || r.CreatedAt.IsZero() {
							t.Fatalf("invalid delivery receipt: %+v", r)
						}
					}
				}
				return n
			}
			if count() != 0 {
				t.Fatal("enqueue created a delivery receipt")
			}
			for range 2 {
				if err := db.CompleteOutbox(ctx, key, tc.id); err != nil {
					t.Fatal(err)
				}
			}
			if got := count(); got > 1 || (got == 1) != tc.proven {
				t.Fatalf("delivery receipts = %d, want one = %v", got, tc.proven)
			}
		})
	}
}

func TestIntakeRetryClaimWaitsForSameTargetReconciliation(t *testing.T) {
	db := openTestStore(t)
	ctx := t.Context()
	const root, target = "om_topic_root", "om_card_target"
	const firstBeat = intakeTestAnchor + "/update/1"
	const nextBeat = intakeTestAnchor + "/update/attempt/2/0"
	payload, err := json.Marshal(OutboundPayload{
		ReplyTo: root, IntakeCard: &IntakeCard{Anchor: intakeTestAnchor, Phase: "intake"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{intakeTestAnchor, firstBeat, nextBeat} {
		if inserted, err := db.EnqueueOutbox(ctx, Outbox{
			Key: key, Bot: "main-bot", ChatID: "oc_group", RootMessageID: root, Payload: payload,
		}); err != nil || !inserted {
			t.Fatalf("enqueue %s: %v %v", key, inserted, err)
		}
	}
	if err := db.CompleteOutbox(ctx, intakeTestAnchor, target); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, firstBeat, target); !claimed || err != nil {
		t.Fatalf("first claim: %v %v", claimed, err)
	}
	// A pending journal is already evidence even before the sender can
	// acknowledge or park it. No independent dispatch is admitted.
	if claimed, err := db.BeginExecutionCardPatch(ctx, nextBeat, target); claimed || !errors.Is(err, ErrOutboxSuperseded) {
		t.Fatalf("competing claim: %v %v", claimed, err)
	}
	if marker := claimedMarker(t, db, nextBeat); marker != "" {
		t.Fatalf("competing row has a PATCH checkpoint: %q", marker)
	}
	// Explicit receipt reconciles the original write. An un-dispatched
	// independent update can now obtain its first claim.
	if err := db.CompleteOutbox(ctx, firstBeat, target); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, nextBeat, target); !claimed || err != nil {
		t.Fatalf("claim after reconciliation: %v %v", claimed, err)
	}
}

func TestExecutionHeartbeatCannotSupersedeQueuedLifecycle(t *testing.T) {
	for _, phase := range []string{"needs_input", "reconcile", "merged", "cancelled"} {
		t.Run(phase, func(t *testing.T) {
			db, err := Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			ctx := t.Context()
			if _, err := db.ReserveExternalBinding(ctx, Binding{
				IssueKey: "1b-coach/mr-1b#23", DaemonNodeID: "node", TaskID: "t1",
				Bot: "main-bot", ChatID: "oc_group", RootMessageID: "om_topic_root",
			}, Outbox{Key: "root:heartbeat-fixture"}); err != nil {
				t.Fatal(err)
			}
			payload := func(phase string, event int64, heartbeat, finished bool) []byte {
				t.Helper()
				encoded, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
					IntakeCard: &IntakeCard{Anchor: executionTestAnchor, Phase: phase, LastExecutionEvent: event,
						Heartbeat: heartbeat, Finished: finished, CardOnly: true}})
				if err != nil {
					t.Fatal(err)
				}
				return encoded
			}
			seedOutboxRow(t, db, executionTestAnchor, payload("running", 500, false, false))
			base, err := db.OutboxItem(ctx, executionTestAnchor)
			if err != nil {
				t.Fatal(err)
			}
			pending := base
			pending.Key = executionTestUpdateKey
			pending.Payload = payload("running", 501, true, false)
			id, err := db.EnqueueExecutionHeartbeat(ctx, executionTestAnchor, base.ID, pending)
			if err != nil || id <= base.ID {
				t.Fatalf("heartbeat append ID %d from %d: %v", id, base.ID, err)
			}
			terminal := executionTestAnchor + "/update/state/" + phase + "/2"
			seedOutboxRow(t, db, terminal, payload(phase, 501, false, true))
			pending.Key = executionTestAnchor + "/update/502"
			pending.Payload = payload("running", 502, true, false)
			if next, err := db.EnqueueExecutionHeartbeat(ctx, executionTestAnchor, id, pending); next != 0 || err != nil {
				t.Fatalf("stale heartbeat appended after phase change: %d, %v", next, err)
			}
			if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); claimed ||
				!errors.Is(err, ErrOutboxSuperseded) || claimedMarker(t, db, executionTestUpdateKey) != "" {
				t.Fatalf("heartbeat escaped dispatch gate: claimed=%v, err=%v", claimed, err)
			}
			if claimed, err := db.BeginExecutionCardPatch(ctx, terminal, executionTestCardMsg); !claimed || err != nil {
				t.Fatalf("lifecycle could not advance: claimed=%v, err=%v", claimed, err)
			}
		})
	}
}

func TestExecutionHeartbeatCooldownAcrossRestartAndResume(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "heartbeat.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.UnixMilli(1700000000000).UTC()
	db.now = func() time.Time { return now }
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "1b-coach/mr-1b#23", DaemonNodeID: "node", TaskID: "t1",
		Bot: "main-bot", ChatID: "oc_group", RootMessageID: "om_topic_root",
	}, Outbox{Key: "root:heartbeat-cooldown"}); err != nil {
		t.Fatal(err)
	}
	queue := func(anchor, key string, heartbeat bool) {
		t.Helper()
		data, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
			IntakeCard: &IntakeCard{Anchor: anchor, Phase: "running", CardOnly: true, Heartbeat: heartbeat}})
		if err != nil {
			t.Fatal(err)
		}
		seedOutboxRow(t, db, key, data)
	}
	claim := func(key, target string, want error) {
		t.Helper()
		first, err := db.BeginExecutionCardPatch(ctx, key, target)
		if !errors.Is(err, want) || first != (want == nil) {
			t.Fatalf("claim %s: first=%v err=%v, want %v", key, first, err, want)
		}
		if want != nil && claimedMarker(t, db, key) != "" {
			t.Fatalf("deferred or stale heartbeat %s was journaled", key)
		}
	}
	queue(executionTestAnchor, executionTestAnchor, false)
	first := executionTestAnchor + "/update/501"
	queue(executionTestAnchor, first, true)
	now = now.Add(time.Minute) // enqueue age has no bearing on PATCH cadence.
	claim(first, executionTestCardMsg, nil)
	if err := db.CompleteOutbox(ctx, first, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	db.now = func() time.Time { return now }
	now = now.Add(ExecutionHeartbeatInterval - time.Millisecond)
	second := executionTestAnchor + "/update/502"
	queue(executionTestAnchor, second, true)
	claim(second, executionTestCardMsg, ErrExecutionHeartbeatDeferred)
	items, err := db.PendingOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		if item.Key == second {
			t.Fatal("deferred heartbeat still occupies the polling batch")
		}
	}

	third := executionTestAnchor + "/update/503"
	queue(executionTestAnchor, third, true)
	claim(third, executionTestCardMsg, ErrExecutionHeartbeatDeferred)
	now = now.Add(time.Millisecond)
	claim(second, executionTestCardMsg, ErrOutboxSuperseded)
	claim(third, executionTestCardMsg, nil)
	if err := db.CompleteOutbox(ctx, third, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}

	resumed := executionTestAnchor + "/resume/2"
	queue(resumed, resumed, false)
	resumeHeartbeat := resumed + "/update/504"
	queue(resumed, resumeHeartbeat, true)
	claim(resumeHeartbeat, "om_resumed", ErrExecutionHeartbeatDeferred)
	now = now.Add(ExecutionHeartbeatInterval)
	claim(resumeHeartbeat, "om_resumed", nil)
}

func TestExecutionUsageCheckpointStaysLocalAndDeduplicated(t *testing.T) {
	ctx := t.Context()
	db := openTestStore(t)
	const key = "execution-usage:1b-coach/mr-1b#23/t1"
	first := Outbox{Key: key + "/10", Payload: []byte(`{"execution_task_id":"t1"}`)}
	if inserted, err := db.EnqueueExecutionUsageCheckpoint(ctx, first); !inserted || err != nil {
		t.Fatalf("checkpoint enqueue: inserted=%v err=%v", inserted, err)
	}
	second := Outbox{Key: key + "/11", Payload: []byte(`{"execution_task_id":"t1","intake_card":{"anchor":"","last_execution_event":11}}`)}
	if inserted, err := db.EnqueueExecutionUsageCheckpoint(ctx, second); !inserted || err != nil {
		t.Fatalf("second checkpoint enqueue: inserted=%v err=%v", inserted, err)
	}
	second.Payload = []byte(`{"discard":"replay"}`)
	if inserted, err := db.EnqueueExecutionUsageCheckpoint(ctx, second); inserted || err != nil {
		t.Fatalf("replay checkpoint enqueue: inserted=%v err=%v", inserted, err)
	}
	latest, err := db.LatestExecutionUsageCheckpoint(ctx, key)
	if err != nil || latest.Key != second.Key || latest.Status != OutboxSent || latest.MessageID != "" ||
		!strings.Contains(string(latest.Payload), `"last_execution_event":11`) {
		t.Fatalf("checkpoint snapshot %+v: %v", latest, err)
	}
	if items, err := db.PendingOutbox(ctx, 10); err != nil || len(items) != 0 {
		t.Fatalf("checkpoint entered outbound delivery: %+v %v", items, err)
	}
}

// TestPrepareExecutionCreateTextFallbackConversion covers the F1 store
// contract (issue #417 review): one transaction completes the refused
// execution anchor create without a receipt and stages the derived
// <key>/text row with the exact fallback text, the archived card snapshot
// and the row's recipient scope; replays and non-qualifying rows are
// refused without any state change.
func TestPrepareExecutionCreateTextFallbackConversion(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	fallbackText := "已收到你的答复，任务已重新排队，继续处理。\n收到回复（飞书）：用方案A"
	newReplyCreate := func() {
		t.Helper()
		payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_root", ExecutionTaskID: "t1",
			IntakeCard: &IntakeCard{Anchor: executionTestAnchor, CardOnly: true, ReplyCard: true, Phase: "queued",
				ExecutionSteps: []ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.EnqueueOutbox(ctx, Outbox{Key: executionTestAnchor, Bot: "bot", ChatID: "oc_chat",
			RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}

	newReplyCreate()
	if err := db.PrepareExecutionCreateTextFallback(ctx, executionTestAnchor, "", ""); err == nil {
		t.Fatal("empty fallback text accepted")
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, executionTestAnchor, "", fallbackText); err != nil {
		t.Fatalf("qualifying reply-card create refused: %v", err)
	}
	refused, err := db.OutboxItem(ctx, executionTestAnchor)
	if err != nil || refused.Status != OutboxSent || refused.MessageID != "" {
		t.Fatalf("refused create row = %+v, %v; want sent without a receipt", refused, err)
	}
	derived, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+executionTestAnchor)
	if err != nil || derived.Status != OutboxPending {
		t.Fatalf("derived text row = %+v, %v; want pending", derived, err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(derived.Payload, &p); err != nil || p.Text != fallbackText ||
		p.IntakeCard != nil || p.ArchivedExecutionCard == nil || !p.ArchivedExecutionCard.ReplyCard ||
		p.ReplyTo != "om_root" || p.ExecutionTaskID != "t1" {
		t.Fatalf("derived payload = %+v (%v)", p, err)
	}
	// The refused row can never be converted twice, and a replayed refusal
	// on the completed row is refused without touching the derived row.
	if err := db.PrepareExecutionCreateTextFallback(ctx, executionTestAnchor, "", fallbackText); !errors.Is(err, ErrConflict) {
		t.Fatalf("second conversion = %v, want ErrConflict", err)
	}
	again, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+executionTestAnchor)
	if err != nil || again.Status != OutboxPending || again.ID != derived.ID {
		t.Fatalf("replay changed the derived row: %+v %v", again, err)
	}

	// Plain progress creates and non-anchor card rows keep the create-retry
	// contract and are refused.
	progress := executionTestAnchor + "/resume/3"
	progressPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_root",
		IntakeCard: &IntakeCard{Anchor: progress, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: progress, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", Payload: progressPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, progress, "", fallbackText); !errors.Is(err, ErrConflict) {
		t.Fatalf("plain progress create converted: %v", err)
	}
	update := executionTestAnchor + "/update/9"
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: update, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", Payload: progressPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, update, "", fallbackText); !errors.Is(err, ErrConflict) {
		t.Fatalf("update row converted: %v", err)
	}

	// A qualifying finished create converts with its carried final text.
	finished := executionTestAnchor + "/resume/4"
	finishedPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_root", Text: "已合并交付",
		IntakeCard: &IntakeCard{Anchor: finished, CardOnly: true, Phase: "merged", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: finished, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", IssueKey: "o/r#1", Payload: finishedPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, finished, "", "已合并交付"); err != nil {
		t.Fatalf("finished create refused: %v", err)
	}
	finalRow, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+finished)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(finalRow.Payload, &p); err != nil || p.Text != "已合并交付" ||
		p.ArchivedExecutionCard == nil || !p.ArchivedExecutionCard.Finished {
		t.Fatalf("finished fallback payload = %+v", p)
	}
}

// TestExecutionCreateFallbackRowDeliversThroughCompletion proves the
// derived text row is an ordinary posted message: its completion records a
// visible timeline row (card=0) scoped to the bound topic, and the refused
// anchor row itself never records one.
func TestExecutionCreateFallbackRowDeliversThroughCompletion(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_root",
		IntakeCard: &IntakeCard{Anchor: executionTestAnchor, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: executionTestAnchor, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, executionTestAnchor, "", "已收到你的答复，任务已重新排队，继续处理。"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, ExecutionFallbackKeyPrefix+executionTestAnchor, "om_fallback_text", "ot_thread"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.db.Query("SELECT message_id, card, source FROM topic_messages ORDER BY id") // golangci: db is *Store
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []struct {
		messageID string
		card      int
		source    string
	}
	for rows.Next() {
		var row struct {
			messageID string
			card      int
			source    string
		}
		if err := rows.Scan(&row.messageID, &row.card, &row.source); err != nil {
			t.Fatal(err)
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].messageID != "om_fallback_text" || got[0].card != 0 || got[0].source != "outbox" {
		t.Fatalf("timeline rows after the fallback delivery = %+v, want one visible text row", got)
	}
}

// TestExecutionCardOutboxKeyPlans pins the outbox key probes the
// execution-card create/receipt path relies on (the issue #417 review
// plan checks): every lookup stays an index point lookup or a bounded
// key-span range — no table scan, no per-row extraction.
func TestExecutionCardOutboxKeyPlans(t *testing.T) {
	db := openTopicTimelineStore(t)
	anchor := "execution-card:o/r#1"
	for _, tc := range []struct {
		name, sql string
		args      []any
	}{
		{"latest progress / resume CAS", latestExecutionCardQuery, []any{anchor, anchor + "/", anchor + "0"}},
		{"latest ID in claim", "SELECT id FROM outbox WHERE key=? OR (key >= ? AND key < ?) ORDER BY id DESC LIMIT 1", []any{anchor, anchor + "/", anchor + "0"}},
		{"anchor point lookup", "SELECT " + outboxColumns + " FROM outbox WHERE key=?", []any{anchor}},
	} {
		plan, err := explain(t, db, tc.sql, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		details := strings.Join(plan, " | ")
		if strings.Contains(details, "SCAN") || !strings.Contains(details, "SEARCH outbox USING") {
			t.Fatalf("%s: %s", tc.name, details)
		}
		t.Logf("%s: %s", tc.name, details)
	}
}

// TestExecutionFallbackStaysOutsideProjectionNamespace pins the namespace
// boundary of the refusal fallback (issue #417 review): the derived
// execution-fallback: row is idempotent, delivers its refused phase's
// status, and never enters the execution-card key span — a queued backlog
// with a later running/final projection keeps its lifecycle order, so
// LatestExecutionCardProgress and latestExecutionRowIDTx keep returning the
// newest card projection instead of the older archived snapshot.
func TestExecutionFallbackStaysOutsideProjectionNamespace(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	firstAnchor := executionTestAnchor
	// A queued reply-card anchor create, then a NEWER running projection and
	// a newest final projection — the backlog at refusal time.
	replyKey := firstAnchor + "/resume/2"
	replyPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
		IntakeCard: &IntakeCard{Anchor: replyKey, CardOnly: true, ReplyCard: true, Phase: "queued",
			ExecutionSteps: []ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	runningKey := replyKey + "/update/state/running/3"
	runningPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
		IntakeCard: &IntakeCard{Anchor: replyKey, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	finalKey := replyKey + "/update/state/needs_input/4"
	finalPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: "等待补充信息",
		IntakeCard: &IntakeCard{Anchor: replyKey, CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []Outbox{
		{Key: replyKey, Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: replyPayload},
		{Key: runningKey, Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: runningPayload},
		{Key: finalKey, Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: finalPayload},
	} {
		if _, err := db.EnqueueOutbox(ctx, item); err != nil {
			t.Fatal(err)
		}
	}
	// The app renders from the newest applicable lifecycle snapshot (the
	// final row) and names its key; the conversion verifies it in-tx.
	latest, err := db.NewestExecutionAnchorUpdate(ctx, replyKey, "t1", 0)
	if err != nil || latest.Key != finalKey {
		t.Fatalf("newest lifecycle row = %s (%v), want %s", latest.Key, err, finalKey)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, replyKey, latest.Key,
		"已收到你的答复。\n等待补充信息\n收到回复（飞书）：用方案A"); err != nil {
		t.Fatal(err)
	}
	fallbackKey := ExecutionFallbackKeyPrefix + replyKey
	fallback, err := db.OutboxItem(ctx, fallbackKey)
	if err != nil || fallback.Status != OutboxPending {
		t.Fatalf("derived fallback row = %+v, %v", fallback, err)
	}

	// The fallback carries exactly the refused row's phase claim: the queued
	// acknowledgement with the reply step, no newer lifecycle text.
	var p OutboundPayload
	if err := json.Unmarshal(fallback.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.Text, "已收到你的答复") || !strings.Contains(p.Text, "收到回复（飞书）：用方案A") ||
		!strings.Contains(p.Text, "等待补充信息") || strings.Contains(p.Text, "已重新排队") {
		t.Fatalf("fallback text does not carry the newest final status with the retained reply: %q", p.Text)
	}

	// The newest card projection is still the final row, both for the
	// coordinator's latest-progress read and the claim-time newest-row
	// classification; the fallback never overrides it by ID.
	projection, err := db.LatestExecutionCardProgress(ctx, firstAnchor)
	if err != nil || projection.Key != finalKey {
		t.Fatalf("latest execution projection = %s (%v), want the newest lifecycle row %s", projection.Key, err, finalKey)
	}
	if err := db.Change(ctx, func(tx *Tx) error {
		id, err := latestExecutionRowIDTx(tx, firstAnchor)
		if err != nil {
			return err
		}
		if id != latest.ID {
			return fmt.Errorf("newest namespace row id = %d, want the projection %d", id, latest.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// And the delivered fallback is one idempotent visible message.
	if err := db.CompleteOutbox(ctx, fallbackKey, "om_fallback_vis", "ot_thread"); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, fallbackKey, "om_fallback_vis"); !errors.Is(err, nil) {
		t.Fatalf("fallback replay completion refused: %v", err)
	}
	var one int
	if err := db.db.QueryRow("SELECT count(*) FROM topic_messages WHERE message_id='om_fallback_vis'").Scan(&one); err != nil { // golangci: db is *Store
		t.Fatal(err)
	}
	if one != 1 {
		t.Fatalf("fallback delivery recorded %d timeline rows, want one visible message", one)
	}
}

// TestExecutionCreateFallbackFoldsNewestLifecycleRow pins the fold contract
// (issue #417 review): the fallback text is rendered from the newest
// lifecycle snapshot queued for the same anchor/task, and the conversion
// aborts when a newer update row appeared since that read — the refused row
// stays pending so the next poll re-renders with the newer state and a
// stale claim never persists over an existing backlog.
func TestExecutionCreateFallbackFoldsNewestLifecycleRow(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	replyKey := executionTestAnchor + "/resume/2"
	seedRow := func(key string, phase string, finished, waiting bool, text string) {
		t.Helper()
		card := &IntakeCard{Anchor: replyKey, CardOnly: true, Phase: phase, Finished: finished, WaitingForInput: waiting}
		payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: text, IntakeCard: card})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.EnqueueOutbox(ctx, Outbox{Key: key, Bot: "bot", ChatID: "oc_chat",
			RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
			t.Fatal(err)
		}
	}
	// The refused reply-card create, then a newer running update.
	replyCard := &IntakeCard{Anchor: replyKey, CardOnly: true, Phase: "queued", ReplyCard: true,
		ExecutionSteps: []ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}
	replyPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", IntakeCard: replyCard})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: replyKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: replyPayload}); err != nil {
		t.Fatal(err)
	}
	runningKey := replyKey + "/update/state/running/3"
	seedRow(runningKey, "running", false, false, "")

	// The caller reads the newest applicable lifecycle row for the fold.
	latest, err := db.NewestExecutionAnchorUpdate(ctx, replyKey, "t1", 0)
	if err != nil || latest.Key != runningKey {
		t.Fatalf("newest lifecycle row = %s (%v), want %s", latest.Key, err, runningKey)
	}
	// Rendering from a stale read (no row named) aborts inside the
	// transaction and leaves the refused row pending for a re-render.
	if err := db.PrepareExecutionCreateTextFallback(ctx, replyKey, "",
		"已收到你的答复，任务已重新排队，继续处理。"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale fold accepted: %v", err)
	}
	if row, err := db.OutboxItem(ctx, replyKey); err != nil || row.Status != OutboxPending {
		t.Fatalf("stale fold changed the refused row: %+v %v", row, err)
	}
	if _, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+replyKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale fold staged a fallback row: %v", err)
	}
	// A task-scoped lookup never folds another task's rows in the same
	// anchor namespace.
	if _, err := db.NewestExecutionAnchorUpdate(ctx, replyKey, "t2", 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-task row folded: %v", err)
	}
	// Rendering from the current newest row converts.
	if err := db.PrepareExecutionCreateTextFallback(ctx, replyKey, latest.Key,
		"已收到你的答复，任务继续执行中。\n收到回复（飞书）：用方案A"); err != nil {
		t.Fatalf("current fold refused: %v", err)
	}
	if row, err := db.OutboxItem(ctx, replyKey); err != nil || row.Status != OutboxSent || row.MessageID != "" {
		t.Fatalf("converted refused row = %+v %v", row, err)
	}
}

// TestRefreshExecutionFallbackText pins the first-dispatch fold guards
// (issue #417 review): the staged text is only re-rendered while the row is
// pending and never attempted, only on a refusal-fallback payload shape,
// and only when the named newest lifecycle row still matches — a dispatch
// that already began keeps the text immutable, and a lost race aborts so
// the staged text sends unchanged.
func TestRefreshExecutionFallbackText(t *testing.T) {
	ctx := t.Context()
	db := openTopicTimelineStore(t)
	replyKey := executionTestAnchor + "/resume/2"
	replyPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
		IntakeCard: &IntakeCard{Anchor: replyKey, CardOnly: true, ReplyCard: true, Phase: "queued",
			ExecutionSteps: []ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: replyKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: replyPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(ctx, replyKey, "",
		"已收到你的答复，任务已重新排队，继续处理。"); err != nil {
		t.Fatal(err)
	}
	fallbackKey := ExecutionFallbackKeyPrefix + replyKey

	// A lifecycle update enqueued after staging is folded at the refresh
	// when the caller names it as the newest row.
	runningKey := replyKey + "/update/state/running/3"
	runningPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
		IntakeCard: &IntakeCard{Anchor: replyKey, CardOnly: true, Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: runningKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: runningPayload}); err != nil {
		t.Fatal(err)
	}
	// A stale newest-row key aborts so the caller re-renders.
	if err := db.RefreshExecutionFallbackText(ctx, fallbackKey, "",
		"已收到你的答复，任务已重新排队，继续处理。"); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale refresh accepted: %v", err)
	}
	if err := db.RefreshExecutionFallbackText(ctx, fallbackKey, runningKey,
		"已收到你的答复，任务继续执行中。"); err != nil {
		t.Fatalf("refresh refused: %v", err)
	}
	row, err := db.OutboxItem(ctx, fallbackKey)
	if err != nil || row.Status != OutboxPending {
		t.Fatalf("refreshed fallback row = %+v %v", row, err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(row.Payload, &p); err != nil || p.Text != "已收到你的答复，任务继续执行中。" ||
		p.IntakeCard != nil || p.ArchivedExecutionCard == nil || p.ExecutionTaskID != "t1" {
		t.Fatalf("refreshed payload = %+v (%v)", p, err)
	}

	// Once the first attempt began, the text is immutable.
	if _, err := db.BeginOutbox(ctx, fallbackKey); err != nil {
		t.Fatal(err)
	}
	if err := db.RefreshExecutionFallbackText(ctx, fallbackKey, runningKey,
		"已收到你的答复，任务继续执行中。（已改）"); !errors.Is(err, ErrConflict) {
		t.Fatalf("refresh after first attempt accepted: %v", err)
	}
	row, err = db.OutboxItem(ctx, fallbackKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(row.Payload, &p); err != nil || p.Text != "已收到你的答复，任务继续执行中。" {
		t.Fatalf("attempted fallback text mutated: %+v", p)
	}

	// Ordinary text rows (no archived snapshot) stay out of scope.
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: "hint:plain", Bot: "bot", ChatID: "oc_chat",
		Payload: []byte(`{"text":"plain"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.RefreshExecutionFallbackText(ctx, "hint:plain", "", "x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("plain text row refreshed: %v", err)
	}
}

// TestExecutionFallbackFoldPlanIsIndexBound pins the fold-selection query
// plan (issue #417 review): the newest-lifecycle lookup walks the bounded
// anchor update key span with no table scan.
func TestExecutionFallbackFoldPlanIsIndexBound(t *testing.T) {
	db := openTopicTimelineStore(t)
	anchor := "execution-card:o/r#1/resume/2"
	query := "SELECT " + outboxColumns + " FROM outbox" +
		" WHERE key >= ? AND key < ? AND id > ? ORDER BY id DESC"
	plan, err := explain(t, db, query, anchor+"/update/", anchor+"/update0", 0)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, " | ")
	if strings.Contains(joined, "SCAN") || !strings.Contains(joined, "SEARCH outbox USING") {
		t.Fatalf("fold selection plan is not index-bound: %s", joined)
	}
	t.Logf("fold selection plan: %s", joined)
}

// seedRefusedAnchorChain stages one definitively-refused execution anchor
// through the real conversion (issue #417 review): the anchor create row
// converts into the sent-without-receipt refusal plus the pending derived
// fallback row that later closure rows use as durable proof.
func seedRefusedAnchorChain(t *testing.T, db *Store, anchor, taskID, fallbackText string) {
	t.Helper()
	payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: taskID,
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, ReplyCard: true, Phase: "queued",
			ExecutionSteps: []ExecutionStep{{Text: "收到回复（飞书）：用方案A"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(context.Background(), Outbox{Key: anchor, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionCreateTextFallback(context.Background(), anchor, "", fallbackText); err != nil {
		t.Fatalf("refused anchor chain staging failed: %v", err)
	}
}

func seedExecutionClosureRow(t *testing.T, db *Store, anchor, taskID, phase, text string, finished, waiting bool) string {
	t.Helper()
	key := anchor + ExecutionCardUpdateInfix + "state/" + phase + "/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	payload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: taskID, Text: text,
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, Phase: phase, Finished: finished, WaitingForInput: waiting}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(context.Background(), Outbox{Key: key, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", ThreadID: "ot_thread", IssueKey: "o/r#1", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	return key
}

// TestPrepareExecutionClosureTextFallbackConversion covers the F3 store
// contract (issue #417 review): one transaction completes the stranded
// closure row without a receipt and stages the derived per-closure text row
// (distinct stable identity, insert-or-hit), while the closure row's own
// payload stays untouched for inspection; non-eligible rows, rows without
// refusal proof and foreign-task rows are refused without state change.
func TestPrepareExecutionClosureTextFallbackConversion(t *testing.T) {
	ctx := context.Background()
	db := openTopicTimelineStore(t)
	anchor := executionTestAnchor + "/resume/2"
	seedRefusedAnchorChain(t, db, anchor, "t1", "已收到你的答复，任务已重新排队，继续处理。")

	closureKey := seedExecutionClosureRow(t, db, anchor, "t1", "cancelled", "任务已取消", true, false)
	if err := db.PrepareExecutionClosureTextFallback(ctx, closureKey, "任务已取消"); err != nil {
		t.Fatalf("eligible closure refused: %v", err)
	}
	closure, err := db.OutboxItem(ctx, closureKey)
	if err != nil || closure.Status != OutboxSent || closure.MessageID != "" {
		t.Fatalf("closure row = %+v, %v; want sent without a receipt", closure, err)
	}
	var closurePayload OutboundPayload
	if err := json.Unmarshal(closure.Payload, &closurePayload); err != nil ||
		closurePayload.IntakeCard == nil || closurePayload.Text != "任务已取消" {
		t.Fatalf("closure payload must stay untouched for inspection: %+v (%v)", closurePayload, err)
	}
	derived, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+closureKey)
	if err != nil || derived.Status != OutboxPending {
		t.Fatalf("derived closure text row = %+v, %v; want pending", derived, err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(derived.Payload, &p); err != nil || p.Text != "任务已取消" ||
		p.IntakeCard != nil || p.ArchivedExecutionCard == nil || !p.ArchivedExecutionCard.Finished ||
		p.ArchivedExecutionCard.Phase != "cancelled" || p.ReplyTo != "om_topic_root" || p.ExecutionTaskID != "t1" {
		t.Fatalf("derived payload = %+v (%v)", p, err)
	}
	if derived.Bot != "bot" || derived.ChatID != "oc_chat" || derived.RootMessageID != "om_topic_root" || derived.IssueKey != "o/r#1" {
		t.Fatalf("derived row left the bound topic: %+v", derived)
	}
	// The initial refusal fallback row and its text are untouched.
	initial, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+anchor)
	if err != nil || initial.Status != OutboxPending || initial.ID == derived.ID {
		t.Fatalf("initial fallback row changed: %+v %v", initial, err)
	}

	// A replayed conversion is refused without touching the derived row.
	if err := db.PrepareExecutionClosureTextFallback(ctx, closureKey, "任务已取消"); !errors.Is(err, ErrConflict) {
		t.Fatalf("replayed closure conversion = %v, want ErrConflict", err)
	}
	again, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+closureKey)
	if err != nil || again.ID != derived.ID || again.Status != OutboxPending {
		t.Fatalf("replay changed the derived row: %+v %v", again, err)
	}

	// A wait state (needs_input) qualifies too.
	waitKey := anchor + ExecutionCardUpdateInfix + "state/needs_input/14"
	waitPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: "等待补充信息",
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, Phase: "needs_input", Finished: true, WaitingForInput: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: waitKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", Payload: waitPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionClosureTextFallback(ctx, waitKey, "等待补充信息"); err != nil {
		t.Fatalf("wait-state closure refused: %v", err)
	}
	if _, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+waitKey); err != nil {
		t.Fatalf("wait-state derived row missing: %v", err)
	}

	// Plain progress rows keep the silent-completion contract.
	activeKey := seedExecutionClosureRow(t, db, anchor, "t1", "running", "", false, false)
	if err := db.PrepareExecutionClosureTextFallback(ctx, activeKey, ""); !errors.Is(err, ErrConflict) {
		t.Fatalf("plain progress row converted: %v", err)
	}

	// A closure naming a foreign task never converts against the proof row.
	foreignKey := seedExecutionClosureRow(t, db, anchor, "other-task", "cancelled", "任务已取消", true, false)
	if err := db.PrepareExecutionClosureTextFallback(ctx, foreignKey, "任务已取消"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign-task closure converted: %v", err)
	}
	if _, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+foreignKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-task closure staged a row: %v", err)
	}

	// A closure pointing at another effective topic never converts: the
	// derived text only lands on the refused chain's own topic.
	foreignTopicKey := anchor + ExecutionCardUpdateInfix + "state/cancelled/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	foreignTopicPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_other_root", ExecutionTaskID: "t1", Text: "任务已取消",
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, Phase: "cancelled", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: foreignTopicKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_other_root", ThreadID: "ot_other", Payload: foreignTopicPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionClosureTextFallback(ctx, foreignTopicKey, "任务已取消"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign-topic closure converted: %v", err)
	}
	if _, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+foreignTopicKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-topic closure staged a row: %v", err)
	}
	foreignRow, err := db.OutboxItem(ctx, foreignTopicKey)
	if err != nil || foreignRow.Status != OutboxPending {
		t.Fatalf("foreign-topic closure row changed: %+v %v", foreignRow, err)
	}

	// A closure resolving to another effective recipient never converts.
	foreignChatKey := anchor + ExecutionCardUpdateInfix + "state/cancelled/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	foreignChatPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: "任务已取消",
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, Phase: "cancelled", Finished: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: foreignChatKey, Bot: "bot", ChatID: "oc_elsewhere",
		RootMessageID: "om_topic_root", Payload: foreignChatPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.PrepareExecutionClosureTextFallback(ctx, foreignChatKey, "任务已取消"); !errors.Is(err, ErrConflict) {
		t.Fatalf("foreign-recipient closure converted: %v", err)
	}
	if _, err := db.OutboxItem(ctx, ExecutionFallbackKeyPrefix+foreignChatKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-recipient closure staged a row: %v", err)
	}

	// An anchor without refusal proof (plain sent row, no fallback) is never
	// enough: a missing message id alone proves nothing.
	bareAnchor := executionTestAnchor + "/resume/9"
	barePayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root",
		IntakeCard: &IntakeCard{Anchor: bareAnchor, CardOnly: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: bareAnchor, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", Payload: barePayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, bareAnchor, ""); err != nil {
		t.Fatal(err)
	}
	bareClosure := seedExecutionClosureRow(t, db, bareAnchor, "t1", "cancelled", "任务已取消", true, false)
	if err := db.PrepareExecutionClosureTextFallback(ctx, bareClosure, "任务已取消"); !errors.Is(err, ErrConflict) {
		t.Fatalf("closure without refusal proof converted: %v", err)
	}
}

// TestNewerExecutionClosureExistsScopesAndOrders pins the supersession
// probe (issue #417 review F3): a newer eligible closure of the same
// anchor/task supersedes an older stranded one, plain progress rows and
// foreign-task closures never supersede, and the newest closure sees none.
func TestNewerExecutionClosureExistsScopesAndOrders(t *testing.T) {
	ctx := context.Background()
	db := openTopicTimelineStore(t)
	anchor := executionTestAnchor + "/resume/3"
	seedRefusedAnchorChain(t, db, anchor, "t1", "已收到你的答复，任务已重新排队，继续处理。")

	cancelled := seedExecutionClosureRow(t, db, anchor, "t1", "cancelled", "任务已取消", true, false)
	cancelledRow, err := db.OutboxItem(ctx, cancelled)
	if err != nil {
		t.Fatal(err)
	}
	// No newer closure yet.
	if newer, err := db.NewerExecutionClosureExists(ctx, cancelledRow, anchor, "t1"); err != nil || newer {
		t.Fatalf("newer closure without one = %t, %v; want false", newer, err)
	}
	merged := seedExecutionClosureRow(t, db, anchor, "t1", "merged", "已合并交付", true, false)
	mergedRow, err := db.OutboxItem(ctx, merged)
	if err != nil {
		t.Fatal(err)
	}
	// The older cancellation defers to the newer merged closure.
	if newer, err := db.NewerExecutionClosureExists(ctx, cancelledRow, anchor, "t1"); err != nil || !newer {
		t.Fatalf("older closure missed the newer one = %t, %v; want true", newer, err)
	}
	if newer, err := db.NewerExecutionClosureExists(ctx, mergedRow, anchor, "t1"); err != nil || newer {
		t.Fatalf("newest closure found a newer one = %t, %v; want false", newer, err)
	}

	// A plain progress row after a closure never supersedes it.
	seedExecutionClosureRow(t, db, anchor, "t1", "running", "", false, false)
	if newer, err := db.NewerExecutionClosureExists(ctx, cancelledRow, anchor, "t1"); err != nil || !newer {
		t.Fatalf("merged closure lost as superseder = %t, %v; want true", newer, err)
	}

	// A newer closure of a foreign task never supersedes a same-task closure.
	foreign := seedExecutionClosureRow(t, db, anchor, "other-task", "cancelled", "任务已取消", true, false)
	foreignRow, err := db.OutboxItem(ctx, foreign)
	if err != nil {
		t.Fatal(err)
	}
	if newer, err := db.NewerExecutionClosureExists(ctx, mergedRow, anchor, "t1"); err != nil || newer {
		t.Fatalf("foreign-task closure superseded a same-task closure = %t, %v; want false", newer, err)
	}

	// A named task never sees another task's closure: the other-task closure
	// is invisible to t1, and it is the newest of its own task.
	if newer, err := db.NewerExecutionClosureExists(ctx, foreignRow, anchor, "t1"); err != nil || newer {
		t.Fatalf("task scope leaked across tasks = %t, %v; want false", newer, err)
	}
	if newer, err := db.NewerExecutionClosureExists(ctx, foreignRow, anchor, "other-task"); err != nil || newer {
		t.Fatalf("newest same-task closure found a newer one = %t, %v; want false", newer, err)
	}
}

// TestExecutionClosureFallbackPlanIsIndexBound pins the supersession probe
// plan (issue #417 review F3): the newer-closure walk stays inside the
// bounded anchor update key span — no table scan.
func TestExecutionClosureFallbackPlanIsIndexBound(t *testing.T) {
	db := openTopicTimelineStore(t)
	anchor := "execution-card:o/r#1/resume/2"
	query := "SELECT " + outboxColumns + " FROM outbox" +
		" WHERE key >= ? AND key < ? AND id > ? ORDER BY id ASC"
	plan, err := explain(t, db, query, anchor+"/update/", anchor+"/update0", 0)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, " | ")
	if strings.Contains(joined, "SCAN") || !strings.Contains(joined, "SEARCH outbox USING") {
		t.Fatalf("closure supersession plan is not index-bound: %s", joined)
	}
	t.Logf("closure supersession plan: %s", joined)
}

// seedExecutionRoundCreate stages one resumed-round create row of anchor
// (key shape <anchor>/resume/<n>, payload Anchor == Key) with the given
// task and recipient scope.
func seedExecutionRoundCreate(t *testing.T, db *Store, anchor string, round int, taskID, bot, chat, root string, sent bool) Outbox {
	t.Helper()
	key := fmt.Sprintf("%s/resume/%d", anchor, round)
	payload, err := json.Marshal(OutboundPayload{ReplyTo: root, ExecutionTaskID: taskID,
		IntakeCard: &IntakeCard{Anchor: key, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	row := Outbox{Key: key, Bot: bot, ChatID: chat, RootMessageID: root, ThreadID: "ot_thread",
		IssueKey: "o/r#1", Payload: payload}
	if _, err := db.EnqueueOutbox(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	if sent {
		if err := db.CompleteOutbox(context.Background(), key, "om_round_card"); err != nil {
			t.Fatal(err)
		}
	}
	item, err := db.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// TestNewerExecutionRoundEvidenceScope pins the cross-round fence
// selection (issue #417 review F5): only resumed-round create rows of the
// same conversation with QUALIFYING superseding evidence fence — a
// confirmed card receipt, or a refused create whose matched durable
// refusal fallback took responsibility for the newer state. A merely
// pending round never masks an older confirmed one, a sent row without a
// receipt and without a replacement (plain progress refused into the
// silent contract) is not evidence, newer update or heartbeat rows in the
// span never do, a foreign task or recipient round is not ordering
// evidence, legacy rows with blank task/recipient fields stay compatible,
// and the newest qualifying row wins.
func TestNewerExecutionRoundEvidenceScope(t *testing.T) {
	ctx := context.Background()
	db := openTopicTimelineStore(t)
	anchor := executionTestAnchor + "/resume/2"
	scope := Outbox{Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root"}

	// No round rows yet.
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty namespace = %v, want ErrNotFound", err)
	}

	// A heartbeat-shaped update row of a newer round is never a round.
	heartbeat := anchor + "/update/" + strconv.FormatInt(time.Now().UnixNano(), 10)
	heartbeatPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1",
		IntakeCard: &IntakeCard{Anchor: anchor, CardOnly: true, Phase: "running", Heartbeat: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: heartbeat, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", Payload: heartbeatPayload}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("heartbeat row fenced: %v", err)
	}

	// A foreign-task round never fences.
	seedExecutionRoundCreate(t, db, executionTestAnchor, 9, "other-task", "bot", "oc_chat", "om_topic_root", false)
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-task round fenced: %v", err)
	}

	// A round on another chat never fences this conversation.
	seedExecutionRoundCreate(t, db, executionTestAnchor, 11, "t1", "bot", "oc_elsewhere", "om_topic_root", false)
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-chat round fenced: %v", err)
	}

	// A round on another root never fences this conversation.
	seedExecutionRoundCreate(t, db, executionTestAnchor, 12, "t1", "bot", "oc_chat", "om_other_root", false)
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign-root round fenced: %v", err)
	}

	// A merely pending round carries no superseding evidence.
	seedExecutionRoundCreate(t, db, executionTestAnchor, 13, "t1", "bot", "oc_chat", "om_topic_root", false)
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending round fenced: %v", err)
	}

	// A sent row without a receipt and without a replacement — a plain
	// progress create resolved into the silent refusal contract — is not
	// evidence either.
	seedExecutionRoundCreate(t, db, executionTestAnchor, 14, "t1", "bot", "oc_chat", "om_topic_root", false)
	if err := db.CompleteOutbox(ctx, fmt.Sprintf("%s/resume/14", executionTestAnchor), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sent-empty round without replacement fenced: %v", err)
	}

	// A sent row whose only proof is an UNMATCHED replacement (archived
	// snapshot anchored on another round) is not evidence.
	mismatched := seedExecutionRoundCreate(t, db, executionTestAnchor, 15, "t1", "bot", "oc_chat", "om_topic_root", false)
	if err := db.CompleteOutbox(ctx, mismatched.Key, ""); err != nil {
		t.Fatal(err)
	}
	otherPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: "x",
		ArchivedExecutionCard: &IntakeCard{Anchor: executionTestAnchor + "/resume/other", CardOnly: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: ExecutionFallbackKeyPrefix + mismatched.Key,
		Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", Payload: otherPayload}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mismatched replacement fenced: %v", err)
	}

	// A raw row with blank bot/chat and no binding has no routing at all:
	// its card could never reach this topic, so it is not ordering
	// evidence even when sent.
	unroutableKey := fmt.Sprintf("%s/resume/16", executionTestAnchor)
	unroutablePayload, err := json.Marshal(OutboundPayload{
		IntakeCard: &IntakeCard{Anchor: unroutableKey, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: unroutableKey, Payload: unroutablePayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, unroutableKey, "om_unroutable_card"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unroutable blank round fenced: %v", err)
	}

	// Legacy rows with a blank task but explicit routing stay compatible
	// and fence once they carry qualifying evidence.
	legacyKey := fmt.Sprintf("%s/resume/17", executionTestAnchor)
	legacyPayload, err := json.Marshal(OutboundPayload{
		IntakeCard: &IntakeCard{Anchor: legacyKey, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: legacyKey, Bot: "bot", ChatID: "oc_chat",
		RootMessageID: "om_topic_root", Payload: legacyPayload}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("legacy pending round fenced: %v", err)
	}
	if err := db.CompleteOutbox(ctx, legacyKey, "om_legacy_card"); err != nil {
		t.Fatal(err)
	}
	legacy, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || legacy.Key != legacyKey {
		t.Fatalf("legacy blank-task round did not fence: %+v %v", legacy, err)
	}

	// A refused create with a MATCHED durable replacement qualifies even
	// without a receipt.
	refused := seedExecutionRoundCreate(t, db, executionTestAnchor, 18, "t1", "bot", "oc_chat", "om_topic_root", false)
	if err := db.CompleteOutbox(ctx, refused.Key, ""); err != nil {
		t.Fatal(err)
	}
	refusedPayload, err := json.Marshal(OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: "x",
		ArchivedExecutionCard: &IntakeCard{Anchor: refused.Key, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: ExecutionFallbackKeyPrefix + refused.Key,
		Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", Payload: refusedPayload}); err != nil {
		t.Fatal(err)
	}
	round, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || round.Key != refused.Key {
		t.Fatalf("refused round with matched replacement did not fence: %+v %v", round, err)
	}

	// Any qualifying round counts: a newer still-pending round never masks
	// an older confirmed one.
	older := seedExecutionRoundCreate(t, db, executionTestAnchor, 20, "t1", "bot", "oc_chat", "om_topic_root", true)
	seedExecutionRoundCreate(t, db, executionTestAnchor, 21, "t1", "bot", "oc_chat", "om_topic_root", false)
	round, err = db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", legacy.ID, scope, "om_topic_root")
	if err != nil || round.Key != older.Key {
		t.Fatalf("pending newer round masked the confirmed older round: %+v %v, want %s", round, err, older.Key)
	}

	// The newest qualifying round wins, and the afterID cursor holds.
	newest := seedExecutionRoundCreate(t, db, executionTestAnchor, 22, "t1", "bot", "oc_chat", "om_topic_root", true)
	round, err = db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || round.Key != newest.Key || round.Status != OutboxSent || round.MessageID == "" {
		t.Fatalf("newest same-scope round = %+v %v, want %s sent with receipt", round, err, newest.Key)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", newest.ID, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("afterID cursor ignored: %v", err)
	}
}

// TestNewerExecutionRoundEvidenceBindingScope pins the effective-recipient
// resolution (issue #417 review F5): raw round rows with blank bot/chat
// inherit the thread binding exactly like the delivery pending query, so a
// binding-routed round fences while a row explicitly bound to another
// topic does not.
func TestNewerExecutionRoundEvidenceBindingScope(t *testing.T) {
	ctx := context.Background()
	db := openTopicTimelineStore(t)
	if _, err := db.ReserveExternalBinding(ctx, Binding{
		IssueKey: "o/r#1", Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root",
	}, Outbox{Key: "test:binding:round-fence:root"}); err != nil {
		t.Fatal(err)
	}
	// A raw legacy row with blank bot/chat/root inherits the binding's
	// routing; once confirmed it fences the binding-scoped deciding row.
	blankKey := fmt.Sprintf("%s/resume/5", executionTestAnchor)
	blankPayload, err := json.Marshal(OutboundPayload{
		IntakeCard: &IntakeCard{Anchor: blankKey, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: blankKey, IssueKey: "o/r#1", Payload: blankPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, blankKey, "om_blank_card"); err != nil {
		t.Fatal(err)
	}
	scope := Outbox{Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root"}
	round, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || round.Key != blankKey {
		t.Fatalf("binding-routed blank round did not fence: %+v %v", round, err)
	}

	// An explicitly foreign topic is not ordering evidence even though the
	// binding would fill blank roots on this issue.
	foreignKey := fmt.Sprintf("%s/resume/7", executionTestAnchor)
	foreignPayload, err := json.Marshal(OutboundPayload{
		IntakeCard: &IntakeCard{Anchor: foreignKey, CardOnly: true, ReplyCard: true, Phase: "queued"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: foreignKey, IssueKey: "o/r#1",
		Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_explicit_other_root", Payload: foreignPayload}); err != nil {
		t.Fatal(err)
	}
	if err := db.CompleteOutbox(ctx, foreignKey, "om_foreign_card"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", blankKeyLast(round), scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("explicit foreign-root round fenced: %v", err)
	}
	// The deciding row's root resolved through the binding must also
	// compare equal for the binding-routed round above (blank root row
	// inherits om_topic_root, scopeRoot om_topic_root → match) — and the
	// explicit mismatch above is skipped regardless of the binding.
}

func blankKeyLast(round Outbox) int { return round.ID }

// TestExecutionRoundFencePlanIsIndexBound pins the cross-round fence plan
// (issue #417 review F5): the walk stays inside the bounded
// <firstAnchor>/resume/ key range with the binding-aware effective
// recipient filter — no full outbox scan.
func TestExecutionRoundFencePlanIsIndexBound(t *testing.T) {
	db := openTopicTimelineStore(t)
	firstAnchor := "execution-card:o/r#1"
	plan, err := explain(t, db, newerRoundEvidenceQuery, 0, "bot", "oc_chat", firstAnchor+"/resume/", firstAnchor+"/resume0")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(plan, " | ")
	if strings.Contains(joined, "SCAN o") || !strings.Contains(joined, "SEARCH o USING") {
		t.Fatalf("round fence plan is not index-bound: %s", joined)
	}
	t.Logf("round fence plan: %s", joined)
}

// TestNewerExecutionRoundEvidenceProofBranches pins the replacement-proof
// decision of the cross-round fence (issue #417 review F5) through the
// walk's function seams: a real missing replacement proves nothing, a
// replacement that fails shape checks proves nothing, and any SQLite or
// context read failure propagates instead of collapsing into "no
// evidence" — an undecided fence must never release the guarded stale
// text as if the topic above were empty.
func TestNewerExecutionRoundEvidenceProofBranches(t *testing.T) {
	ctx := context.Background()
	db := openTopicTimelineStore(t)
	candidate := seedExecutionRoundCreate(t, db, executionTestAnchor, 30, "t1", "bot", "oc_chat", "om_topic_root", false)
	if err := db.CompleteOutbox(ctx, candidate.Key, ""); err != nil {
		t.Fatal(err)
	}
	scope := Outbox{Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root"}
	realQuery := func(query string, args ...any) (*sql.Rows, error) {
		return db.db.QueryContext(ctx, query, args...)
	}
	fallbackPayload := func(text, anchor string, liveCard bool) []byte {
		t.Helper()
		p := OutboundPayload{ReplyTo: "om_topic_root", ExecutionTaskID: "t1", Text: text}
		if liveCard {
			p.IntakeCard = &IntakeCard{Anchor: anchor, CardOnly: true, ReplyCard: true, Phase: "queued"}
		} else {
			p.ArchivedExecutionCard = &IntakeCard{Anchor: anchor, CardOnly: true, ReplyCard: true, Phase: "queued"}
		}
		encoded, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}

	// A real missing replacement proves the round shows nothing.
	if _, err := newerExecutionRoundEvidence(ctx, realQuery,
		func(context.Context, string) ([]byte, error) { return nil, ErrNotFound },
		executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing replacement = %v, want ErrNotFound", err)
	}

	// A SQLite or context read failure propagates — it is never collapsed
	// into "no evidence".
	proofErr := errors.New("sqlite: disk I/O error")
	if _, err := newerExecutionRoundEvidence(ctx, realQuery,
		func(context.Context, string) ([]byte, error) { return nil, proofErr },
		executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, proofErr) {
		t.Fatalf("replacement read failure = %v, want propagated", err)
	}

	// Walk failures propagate the same way.
	walkErr := errors.New("sqlite: interrupted")
	if _, err := newerExecutionRoundEvidence(ctx,
		func(string, ...any) (*sql.Rows, error) { return nil, walkErr },
		func(context.Context, string) ([]byte, error) { return nil, ErrNotFound },
		executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, walkErr) {
		t.Fatalf("walk failure = %v, want propagated", err)
	}

	// Shape negatives: undecodable payload, a live card, a wrong archived
	// anchor and a blank status text each prove nothing.
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"undecodable", []byte("{not json")},
		{"live card", fallbackPayload("已收到你的答复，任务已重新排队，继续处理。", candidate.Key, true)},
		{"foreign anchor", fallbackPayload("已收到你的答复，任务已重新排队，继续处理。", executionTestAnchor+"/resume/other", false)},
		{"blank text", fallbackPayload("   ", candidate.Key, false)},
	} {
		if _, err := newerExecutionRoundEvidence(ctx, realQuery,
			func(context.Context, string) ([]byte, error) { return tc.payload, nil },
			executionTestAnchor, "t1", 0, scope, "om_topic_root"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s replacement fenced: %v", tc.name, err)
		}
	}

	// A matched replacement with the expected text-fallback shape qualifies
	// regardless of its delivery state — pending or parked recovery keeps
	// its responsibility, and only the durable payload is inspected.
	delivered, err := newerExecutionRoundEvidence(ctx, realQuery,
		func(context.Context, string) ([]byte, error) {
			return fallbackPayload("已收到你的答复，任务已重新排队，继续处理。", candidate.Key, false), nil
		},
		executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || delivered.Key != candidate.Key {
		t.Fatalf("matched replacement did not fence: %+v %v", delivered, err)
	}

	// The production wrapper walks the real store with the real lookup and
	// reaches the same verdict for a genuinely stored replacement.
	storedPayload := fallbackPayload("已收到你的答复，任务已重新排队，继续处理。", candidate.Key, false)
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: ExecutionFallbackKeyPrefix + candidate.Key,
		Bot: "bot", ChatID: "oc_chat", RootMessageID: "om_topic_root", Payload: storedPayload}); err != nil {
		t.Fatal(err)
	}
	round, err := db.NewerExecutionRoundEvidence(ctx, executionTestAnchor, "t1", 0, scope, "om_topic_root")
	if err != nil || round.Key != candidate.Key {
		t.Fatalf("stored replacement did not fence: %+v %v", round, err)
	}
}
