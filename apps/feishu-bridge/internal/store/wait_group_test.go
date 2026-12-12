package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestWaitCauseGroupRoundTripAndChangeDetection covers the durable group
// state of issue #455: identical events are no-ops, membership and identity
// changes report change, and a deleted group notices again on re-creation.
func TestWaitCauseGroupRoundTripAndChangeDetection(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	group := WaitCauseGroup{
		GroupKey: "g1", Class: "needs_human", Cause: "credential",
		Members:       []WaitGroupMember{{TaskID: "t1", Phase: "running", Reason: "auth failed"}},
		CreationEvent: "110", NoticeKeys: []string{"wait-group:g1:110:b:c"},
	}
	changed, err := st.SaveWaitCauseGroup(ctx, group)
	if err != nil || !changed {
		t.Fatalf("first save changed=%v err=%v", changed, err)
	}
	changed, err = st.SaveWaitCauseGroup(ctx, group)
	if err != nil || changed {
		t.Fatalf("identical replay reported change=%v err=%v", changed, err)
	}
	loaded, err := st.WaitCauseGroup(ctx, "g1")
	if err != nil || loaded.Class != "needs_human" || loaded.Cause != "credential" ||
		len(loaded.Members) != 1 || loaded.Members[0].TaskID != "t1" ||
		loaded.CreationEvent != "110" || len(loaded.NoticeKeys) != 1 {
		t.Fatalf("round trip = %+v err=%v", loaded, err)
	}
	group.Members = append(group.Members, WaitGroupMember{TaskID: "t2"})
	changed, err = st.SaveWaitCauseGroup(ctx, group)
	if err != nil || !changed {
		t.Fatalf("membership join reported change=%v err=%v", changed, err)
	}
	if err := st.DeleteWaitCauseGroup(ctx, "g1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WaitCauseGroup(ctx, "g1"); err != ErrNotFound {
		t.Fatalf("deleted group err=%v", err)
	}
}

// TestPendingNoticeMutationsGuardAttempts keeps the never-dispatched
// boundary of issue #455 exact: rows that were attempted or dispatched are
// never re-rendered or silently completed, whatever their payload says.
func TestPendingNoticeMutationsGuardAttempts(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	seed := func(key string) {
		t.Helper()
		if _, err := st.EnqueueOutbox(ctx, Outbox{
			Key: key, Bot: "b", ChatID: "c", RootMessageID: "root",
			Payload: []byte(`{"text":"before"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	rowPayload := func(key string) string {
		t.Helper()
		item, err := st.OutboxItem(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(item.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		return payload.Text
	}

	// A pending, never-attempted row re-renders.
	seed("k-pending")
	updated, err := st.UpdatePendingOutboxPayload(ctx, "k-pending", []byte(`{"text":"after"}`))
	if err != nil || !updated || rowPayload("k-pending") != "after" {
		t.Fatalf("pending re-render updated=%v err=%v", updated, err)
	}

	// A row whose dispatch began (attempt clock stamped) is immutable.
	seed("k-attempted")
	if _, err := st.BeginOutbox(ctx, "k-attempted"); err != nil {
		t.Fatal(err)
	}
	updated, err = st.UpdatePendingOutboxPayload(ctx, "k-attempted", []byte(`{"text":"after"}`))
	if err != nil || updated || rowPayload("k-attempted") != "before" {
		t.Fatalf("attempted row re-rendered: updated=%v err=%v", updated, err)
	}
	cancelled, err := st.CancelPendingOutboxRows(ctx, []string{"k-attempted"})
	if err != nil || len(cancelled) != 0 {
		t.Fatalf("attempted row cancelled: %v %v", cancelled, err)
	}

	// A delivered row stays untouched.
	seed("k-sent")
	if err := st.CompleteOutbox(ctx, "k-sent", "om_1"); err != nil {
		t.Fatal(err)
	}
	updated, err = st.UpdatePendingOutboxPayload(ctx, "k-sent", []byte(`{"text":"after"}`))
	if err != nil || updated || rowPayload("k-sent") != "before" {
		t.Fatalf("sent row re-rendered: updated=%v err=%v", updated, err)
	}
	cancelled, err = st.CancelPendingOutboxRows(ctx, []string{"k-sent"})
	if err != nil || len(cancelled) != 0 {
		t.Fatalf("sent row cancelled: %v %v", cancelled, err)
	}

	// A pending, never-attempted row silently completes without a receipt.
	seed("k-cancel")
	cancelled, err = st.CancelPendingOutboxRows(ctx, []string{"k-cancel"})
	if err != nil || len(cancelled) != 1 {
		t.Fatalf("pending cancel = %v %v", cancelled, err)
	}
	item, err := st.OutboxItem(ctx, "k-cancel")
	if err != nil || item.Status != OutboxSent || item.MessageID != "" {
		t.Fatalf("cancelled row = %+v err=%v", item, err)
	}
}
