package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"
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
