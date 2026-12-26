package dialog

import "testing"

// The current-event identity (#949) must distinguish a normal triggering
// user message from an authorized Start operation, with legacy requests
// that predate the explicit Trigger field keeping their old inference.
func TestRequestEvent(t *testing.T) {
	msg := Request{Messages: []Message{{Role: "user", Text: "加个导出按钮"}}}
	if got := msg.Event(); got != TriggerMessage {
		t.Fatalf("plain request event = %q, want %q", got, TriggerMessage)
	}
	if msg.TriggerMessageID() != "" {
		t.Fatalf("legacy message trigger must have no message ID, got %q", msg.TriggerMessageID())
	}
	start := Request{Start: true, Messages: []Message{{Role: "assistant", Text: "建议…"}}}
	if got := start.Event(); got != TriggerStart {
		t.Fatalf("legacy start event = %q, want %q", got, TriggerStart)
	}
	if start.TriggerMessageID() != "" {
		t.Fatalf("start round must have no triggering message ID, got %q", start.TriggerMessageID())
	}
	explicit := Request{Trigger: Trigger{Kind: TriggerMessage, MessageID: "m42"}}
	if got := explicit.Event(); got != TriggerMessage || explicit.TriggerMessageID() != "m42" {
		t.Fatalf("explicit message trigger: event=%q id=%q", got, explicit.TriggerMessageID())
	}
	// An explicit start wins over the last message's shape.
	explicitStart := Request{Trigger: Trigger{Kind: TriggerStart}, Messages: []Message{{Role: "user", Text: "旧消息"}}}
	if got := explicitStart.Event(); got != TriggerStart || explicitStart.TriggerMessageID() != "" {
		t.Fatalf("explicit start trigger: event=%q id=%q", got, explicitStart.TriggerMessageID())
	}
	// Start plus an explicit message trigger is contradictory; the explicit
	// trigger still wins so a sender cannot silently flip the identity.
	contradiction := Request{Start: true, Trigger: Trigger{Kind: TriggerMessage, MessageID: "m1"}}
	if got := contradiction.Event(); got != TriggerMessage {
		t.Fatalf("explicit trigger must win over Start flag, got %q", got)
	}
	// Unknown kinds and a start trigger carrying a message ID are invalid
	// and must not be reported as an explicit identity.
	for _, bad := range []Trigger{
		{Kind: "click"},
		{Kind: TriggerStart, MessageID: "m1"},
	} {
		if bad.valid() {
			t.Fatalf("invalid trigger accepted: %+v", bad)
		}
		unknown := Request{Trigger: bad}
		if got := unknown.Event(); got == bad.Kind {
			t.Fatalf("invalid trigger %q must fall back to legacy inference", bad.Kind)
		}
	}
}
