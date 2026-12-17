package intakeagent

import (
	"bufio"
	"bytes"
	"context"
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

// A turn that only calls a native tool and never emits prose still ends
// normally: the final text is empty and the tool call is recorded for the
// shared intake validation.
func TestCodexNativeToolWithoutFinalText(t *testing.T) {
	def := attachArtifactTool()
	call, err := json.Marshal(map[string]any{
		"id":     4,
		"method": "item/tool/call",
		"params": map[string]any{
			"threadId": "th-1", "turnId": "turn-1", "tool": "attach_artifact",
			"arguments": map[string]any{"name": "路径.html", "content_type": "text/html", "description": "说明", "content": "<p>x</p>", "display": "both"},
		},
	})
	if err != nil {
		t.Fatalf("marshal tool call: %v", err)
	}
	frames := []string{
		string(call),
		codexUpdatedFrame("turn/completed", map[string]any{
			"threadId": "th-1", "turnId": "turn-1",
			"turn": map[string]any{"id": "turn-1", "status": "completed"},
		}),
	}
	var in bytes.Buffer
	w := &codexWire{
		in:  json.NewEncoder(&in),
		out: bufio.NewScanner(strings.NewReader(strings.Join(frames, "\n") + "\n")),
	}
	ctx, turn := withTools(context.Background(), []toolDefinition{def})
	scope := &codexScope{ctx: ctx}
	out, err := w.finish(scope, "th-1", "turn-1", false, nil, nil, "start-model")
	if err != nil {
		t.Fatalf("finish without final text: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("final text = %q, want empty", out)
	}
	calls, err := turn.result()
	if err != nil || len(calls) != 1 || calls[0].name != "attach_artifact" {
		t.Fatalf("tool calls = %+v err %v", calls, err)
	}
}

func TestCodexNativeTool(t *testing.T) {
	defs := []toolDefinition{{
		Name:        "report_duplicate",
		Description: "report the duplicate candidate number",
		InputSchema: objectSchema(map[string]any{"number": map[string]any{"type": "integer"}}, "number"),
	}}
	toolFrames := func(turnID, tool string, args map[string]any) []string {
		call, err := json.Marshal(map[string]any{
			"id":     4,
			"method": "item/tool/call",
			"params": map[string]any{
				"threadId": "th-1", "turnId": turnID,
				"tool": tool, "arguments": args,
			},
		})
		if err != nil {
			t.Fatalf("marshal tool call: %v", err)
		}
		return []string{
			string(call),
			codexUpdatedFrame("item/completed", map[string]any{
				"threadId": "th-1", "turnId": "turn-1",
				"item": map[string]any{"type": "agentMessage", "phase": "final_answer", "text": "已记录重复候选 3，等待处理。"},
			}),
			codexUpdatedFrame("turn/completed", map[string]any{
				"threadId": "th-1", "turnId": "turn-1",
				"turn": map[string]any{"id": "turn-1", "status": "completed"},
			}),
		}
	}
	run := func(ctx context.Context, frames []string, tools bool) ([]byte, *toolTurn, string, error) {
		t.Helper()
		var in bytes.Buffer
		w := &codexWire{
			in:  json.NewEncoder(&in),
			out: bufio.NewScanner(strings.NewReader(strings.Join(frames, "\n") + "\n")),
		}
		turnCtx, turn := withTools(ctx, defs)
		scope := &codexScope{ctx: turnCtx}
		out, err := w.finish(scope, "th-1", "turn-1", tools, nil, nil, "start-model")
		return out, turn, in.String(), err
	}

	ctx := context.Background()
	out, turn, responses, err := run(ctx, toolFrames("turn-1", "report_duplicate", map[string]any{"number": 3}), false)
	if err != nil {
		t.Fatalf("finish with injected native tool and tools=false: %v", err)
	}
	if string(out) != "已记录重复候选 3，等待处理。" {
		t.Fatalf("final natural language response changed: %q", out)
	}
	calls, err := turn.result()
	if err != nil {
		t.Fatalf("tool result: %v", err)
	}
	if len(calls) != 1 || calls[0].name != "report_duplicate" {
		t.Fatalf("expected one recorded report_duplicate call, got %+v", calls)
	}
	var args struct {
		Number int `json:"number"`
	}
	if parseBoundedJSON(calls[0].args, &args) != nil || args.Number != 3 {
		t.Fatalf("unexpected recorded arguments: %s", calls[0].args)
	}
	if !strings.Contains(responses, `"success":true`) {
		t.Fatalf("expected successful tool response, got %q", responses)
	}

	for _, tc := range []struct {
		name   string
		turnID string
		tool   string
	}{
		{name: "unauthorized tool", turnID: "turn-1", tool: "delete_issue"},
		{name: "wrong turn", turnID: "turn-2", tool: "report_duplicate"},
		{name: "repository tool while disabled", turnID: "turn-1", tool: "read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, err := run(ctx, toolFrames(tc.turnID, tc.tool, map[string]any{"number": 3}), false)
			if err == nil {
				t.Fatalf("expected finish to reject %s", tc.name)
			}
		})
	}
}
