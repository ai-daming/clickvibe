package intakeagent

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

// codexUpdatedFrames builds wire frames for the documented runner event
// shapes: thread/updated and turn/updated carry top-level threadId, turnId
// and tokenUsage.total; turn/completed ends the turn.
func codexUpdatedFrame(method string, params map[string]any) string {
	data, err := json.Marshal(map[string]any{"method": method, "params": params})
	if err != nil {
		panic(err)
	}
	return string(data)
}

func runCodexFinish(t *testing.T, frames []string, observe func(Observation)) error {
	t.Helper()
	w := &codexWire{
		in:  json.NewEncoder(io.Discard),
		out: bufio.NewScanner(strings.NewReader(strings.Join(frames, "\n") + "\n")),
	}
	scope := &codexScope{}
	_, err := w.finish(scope, "th-1", "turn-1", false, nil, observe, "start-model")
	return err
}

func TestCodexWireUpdatedTelemetry(t *testing.T) {
	var obs []Observation
	err := runCodexFinish(t, []string{
		// Mismatched thread: skipped entirely.
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{
			"threadId": "th-other",
			"tokenUsage": map[string]any{"total": map[string]any{
				"inputTokens": 999, "outputTokens": 999,
			}},
		}),
		// Mismatched turn: skipped entirely.
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{
			"threadId": "th-1", "turnId": "turn-other",
			"tokenUsage": map[string]any{"total": map[string]any{"inputTokens": 999}},
		}),
		// Zero input takes effect; output absent stays nil later.
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"tokenUsage": map[string]any{"total": map[string]any{
				"inputTokens": 0,
			}},
		}),
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"tokenUsage": map[string]any{"total": map[string]any{
				"outputTokens": 9,
			}},
		}),
		codexUpdatedFrame("item/completed", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"item": map[string]any{"type": "agentMessage", "text": "{}"},
		}),
		codexUpdatedFrame("turn/completed", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"turn": map[string]any{"id": "turn-1", "status": "completed"},
		}),
	}, func(o Observation) { obs = append(obs, o) })
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("expected one observation, got %+v", obs)
	}
	o := obs[0]
	if o.Model != "start-model" {
		t.Fatalf("model must come from thread/start, got %q", o.Model)
	}
	if o.TokensIn == nil || *o.TokensIn != 0 {
		t.Fatalf("reported zero input tokens must take effect: %+v", o)
	}
	if o.TokensOut == nil || *o.TokensOut != 9 {
		t.Fatalf("output tokens missing: %+v", o)
	}
}

func TestCodexWireUpdatedTelemetryMissing(t *testing.T) {
	var obs []Observation
	err := runCodexFinish(t, []string{
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{"threadId": "th-1"}),
		codexUpdatedFrame("thread/tokenUsage/updated", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"tokenUsage": map[string]any{"total": map[string]any{}},
		}),
		codexUpdatedFrame("item/completed", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"item": map[string]any{"type": "agentMessage", "text": "{}"},
		}),
		codexUpdatedFrame("turn/completed", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"turn": map[string]any{"id": "turn-1", "status": "completed"},
		}),
	}, func(o Observation) { obs = append(obs, o) })
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("expected one observation, got %+v", obs)
	}
	o := obs[0]
	if o.Model != "start-model" || o.TokensIn != nil || o.TokensOut != nil {
		t.Fatalf("absent usage must stay nil: %+v", o)
	}
}
