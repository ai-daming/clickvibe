package store

import (
	"bytes"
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

// seedExecutionCardUpdate enqueues one pending execution-card update row the
// way the bridge's execution progress producer does; payload overrides the
// default snapshot for legacy-format rows.
func seedExecutionCardUpdate(t *testing.T, db *Store, key string, payload []byte) {
	t.Helper()
	if payload == nil {
		encoded, err := json.Marshal(OutboundPayload{
			ReplyTo: "om_topic_root",
			IntakeCard: &IntakeCard{
				Anchor: executionTestAnchor, Phase: "running",
				Timeline:       []string{"已派发 Worker #7"},
				ExecutionSteps: []ExecutionStep{{Text: "运行测试", At: time.UnixMilli(1700000000000).UTC(), Count: 2}},
				Workers:        []ExecutionWorker{{RunID: 7, Title: "Worker #7", Status: "running", Activity: "运行测试"}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		payload = encoded
	}
	queued, err := db.EnqueueOutbox(context.Background(), Outbox{
		Key: key, IssueKey: "1b-coach/mr-1b#23", Bot: "main-bot", ChatID: "oc_group",
		RootMessageID: "om_topic_root", Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !queued {
		t.Fatalf("update row %s must insert", key)
	}
}

// claimedTarget reads one row back and returns it with the journaled patch
// marker from its payload.
func claimedTarget(t *testing.T, db *Store, key string) (Outbox, string) {
	t.Helper()
	item, err := db.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	return item, p.ExecutionCardPatchMessageID
}

func TestBeginExecutionCardPatchClaimDurabilityAndReceipts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "bridge.sqlite")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedExecutionCardUpdate(t, db, executionTestUpdateKey, nil)

	claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg)
	if err != nil || !claimed {
		t.Fatalf("first claim must win: claimed=%v err=%v", claimed, err)
	}
	item, marker := claimedTarget(t, db, executionTestUpdateKey)
	if marker != executionTestCardMsg {
		t.Fatalf("claim marker: %q", marker)
	}
	// The claim is a payload-only journal: no status or receipt change, so
	// the ordinary polling path still owns the row.
	if item.Status != OutboxPending || item.MessageID != "" {
		t.Fatalf("claim must not touch status or message_id: %+v", item)
	}
	// A repeated claim of the same target verifies read-only.
	if claimed, err = db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || claimed {
		t.Fatalf("duplicate claim must be false: claimed=%v err=%v", claimed, err)
	}
	// The committed claim survives a restart and re-verifies read-only
	// through the same method.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if claimed, err = db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || claimed {
		t.Fatalf("restarted claim must verify false: claimed=%v err=%v", claimed, err)
	}
	// Receipt semantics stay intact: only a confirmed PATCH completes the
	// row and sets its message id.
	if err := db.CompleteOutbox(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim past completion must conflict: %v", err)
	}
	item, _ = claimedTarget(t, db, executionTestUpdateKey)
	if item.Status != OutboxSent || item.MessageID != executionTestCardMsg {
		t.Fatalf("confirmed receipt: %+v", item)
	}
}

func TestBeginExecutionCardPatchMismatchedTarget(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedExecutionCardUpdate(t, db, executionTestUpdateKey, nil)

	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, "om_card_a"); err != nil || !claimed {
		t.Fatalf("first claim: claimed=%v err=%v", claimed, err)
	}
	// A stale caller with another target must be refused before it can
	// patch or read the wrong card.
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, "om_card_b"); !errors.Is(err, ErrConflict) {
		t.Fatalf("mismatched target must conflict: %v", err)
	}
	item, marker := claimedTarget(t, db, executionTestUpdateKey)
	if marker != "om_card_a" || item.Status != OutboxPending {
		t.Fatalf("refused claim must not mutate the row: %s %+v", marker, item)
	}
	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, "om_card_a"); err != nil || claimed {
		t.Fatalf("original target still verifies: claimed=%v err=%v", claimed, err)
	}
}

func TestBeginExecutionCardPatchRejectsInvalidRows(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)

	if _, err := db.BeginExecutionCardPatch(ctx, "execution-card:missing/update/1", "om_x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, ""); err == nil {
		t.Fatal("empty target message id must fail")
	}

	// A first execution card is sent, never patched: its row key equals the
	// card anchor, so it is not an update row.
	seedExecutionCardUpdate(t, db, executionTestAnchor, nil)
	if _, err := db.BeginExecutionCardPatch(ctx, executionTestAnchor, "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("anchor card row: %v", err)
	}

	// Plain text replies and undecodable payloads are not card rows.
	if _, err := db.EnqueueOutbox(ctx, Outbox{
		Key: "reply:text", Bot: "main-bot", ChatID: "oc_group",
		Payload: []byte(`{"text":"hi","reply_to":"om_topic_root"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, "reply:text", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("text-only row: %v", err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: "broken", Payload: []byte("not json")}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, "broken", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("undecodable payload: %v", err)
	}

	// A card row without an anchor cannot identify its patch target.
	raw, err := json.Marshal(OutboundPayload{IntakeCard: &IntakeCard{Phase: "running"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnqueueOutbox(ctx, Outbox{Key: "card:no-anchor", Payload: raw}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.BeginExecutionCardPatch(ctx, "card:no-anchor", "om_x"); !errors.Is(err, ErrConflict) {
		t.Fatalf("anchorless card row: %v", err)
	}
}

func TestBeginExecutionCardPatchConcurrentClaims(t *testing.T) {
	ctx := context.Background()
	db := openTestStore(t)
	seedExecutionCardUpdate(t, db, executionTestUpdateKey, nil)

	const claimers = 8
	wins := make(chan bool, claimers)
	failures := make(chan error, claimers)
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
	// A payload produced by an older binary: no marker field, plus unknown
	// keys the current struct does not model.
	legacy := []byte(`{"text":"","reply_to":"om_topic_root","intake_card":{"anchor":"` +
		executionTestAnchor + `","phase":"running","timeline":["已派发 Worker #7"]},` +
		`"legacy_hint":{"n":42,"s":"keep"},"legacy_steps":[{"t":"a","v":7}]}`)
	seedExecutionCardUpdate(t, db, executionTestUpdateKey, legacy)

	if claimed, err := db.BeginExecutionCardPatch(ctx, executionTestUpdateKey, executionTestCardMsg); err != nil || !claimed {
		t.Fatalf("claim on legacy payload: claimed=%v err=%v", claimed, err)
	}
	item, err := db.OutboxItem(ctx, executionTestUpdateKey)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(item.Payload))
	dec.UseNumber()
	var fields map[string]any
	if err := dec.Decode(&fields); err != nil {
		t.Fatal(err)
	}
	if fields[executionCardPatchMarker] != executionTestCardMsg {
		t.Fatalf("marker: %v", fields[executionCardPatchMarker])
	}
	if hint, ok := fields["legacy_hint"].(map[string]any); !ok ||
		hint["n"] != json.Number("42") || hint["s"] != "keep" {
		t.Fatalf("unknown top-level key must survive: %v", fields["legacy_hint"])
	}
	if steps, ok := fields["legacy_steps"].([]any); !ok || len(steps) != 1 ||
		steps[0].(map[string]any)["v"] != json.Number("7") {
		t.Fatalf("unknown array key must survive: %v", fields["legacy_steps"])
	}
	if card, ok := fields["intake_card"].(map[string]any); !ok || card["anchor"] != executionTestAnchor {
		t.Fatalf("card anchor must survive: %v", fields["intake_card"])
	}
	// The stamped payload still decodes into the current struct.
	var p OutboundPayload
	if err := json.Unmarshal(item.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if p.ExecutionCardPatchMessageID != executionTestCardMsg || p.IntakeCard == nil ||
		p.IntakeCard.Anchor != executionTestAnchor {
		t.Fatalf("struct decode of stamped payload: %+v", p)
	}
}
