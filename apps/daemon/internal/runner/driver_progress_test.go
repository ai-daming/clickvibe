package runner

import (
	"encoding/json"
	"testing"
)

func TestDriverPublishesPublicAnalysisSummary(t *testing.T) {
	for _, tc := range []struct {
		backend  string
		protocol driverProtocol
		event    string
		want     string
	}{
		{"Pi public commentary", piProtocol{}, `{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"private trace"},{"type":"text","text":"Review the existing package versions."}]}}`, "Review the existing package versions."},
		{"Pi private trace", piProtocol{}, `{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"private trace"}}`, ""},
		{"Codex public summary", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"reasoning","summary":["Inspect the existing component contract."],"content":["private trace"]}}}`, "Inspect the existing component contract."},
		{"Codex private trace", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"reasoning","summary":[],"content":["private trace"]}}}`, ""},
		{"Codex public commentary", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","phase":"commentary","text":"I’ll check the existing tests."}}}`, "I’ll check the existing tests."},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			turn := &driverTurn{done: make(chan struct{})}
			d.mu.Lock()
			d.turn, d.proto = turn, tc.protocol
			d.mu.Unlock()
			d.onLine([]byte(tc.event))
			d.queueMu.Lock()
			defer d.queueMu.Unlock()
			found := false
			for _, event := range d.queue {
				if event.Kind != SessionActivity {
					continue
				}
				found = true
				if event.Trace.AnalysisSummary != tc.want || (tc.want != "" && event.Trace.Type != "thinking") {
					t.Fatalf("unexpected public summary: %q, type %q", event.Trace.AnalysisSummary, event.Trace.Type)
				}
				if _, ok := event.Trace.Detail.(json.RawMessage); !ok {
					t.Fatal("native event was not preserved in the raw log")
				}
			}
			if !found {
				t.Fatal("activity frame was not emitted")
			}
		})
	}
}
