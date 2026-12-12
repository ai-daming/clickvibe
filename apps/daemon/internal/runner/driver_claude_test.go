package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestClaudeSteerAllowsOutputDuringBlockedInput(t *testing.T) {
	for _, pipeFails := range []bool{false, true} {
		name := "write completes"
		if pipeFails {
			name = "write fails"
		}
		t.Run(name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			d := NewSessionDriver("").(*stdioDriver)
			p := &claudeProtocol{pending: []string{"original"}}
			turn := &driverTurn{done: make(chan struct{})}
			d.input, d.proto, d.turn, d.cmd = writer, p, turn, &exec.Cmd{}

			steered := make(chan error, 1)
			go func() {
				steered <- p.steer(ctx, d, turn, strings.Repeat("x", 1<<20), SendSteer)
			}()
			if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			input := bufio.NewReader(reader)
			if _, err := input.Peek(1); err != nil {
				t.Fatal(err)
			}
			outputConsumed := make(chan struct{})
			go func() {
				d.onLine([]byte(`{"type":"result","user_message_uuid":"original","result":"started"}`))
				close(outputConsumed)
			}()
			select {
			case <-outputConsumed:
			case <-time.After(time.Second):
				t.Fatal("Claude stdout reader blocked behind the stdin write")
			}
			select {
			case <-turn.done:
				t.Fatal("result finished the turn while steering was still in flight")
			default:
			}

			if pipeFails {
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				if err := <-steered; err == nil {
					t.Fatal("expected a steering write error")
				}
			} else {
				if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				line, err := input.ReadBytes('\n')
				if err != nil {
					t.Fatal(err)
				}
				if err := <-steered; err != nil {
					t.Fatal(err)
				}
				var request struct{ UUID string }
				if err := json.Unmarshal(line, &request); err != nil || request.UUID == "" {
					t.Fatalf("invalid steering input: %v", err)
				}
				result, err := json.Marshal(map[string]string{"type": "result", "user_message_uuid": request.UUID, "result": "steered"})
				if err != nil {
					t.Fatal(err)
				}
				d.onLine(result)
			}
			select {
			case <-turn.done:
			case <-ctx.Done():
				t.Fatal("Claude kept the turn open after all inputs settled")
			}
		})
	}
}

func TestClaudeStructuredOutputResult(t *testing.T) {
	const prose = "Human decision: the candidate is approved.\n\nReport: all checks passed.\n\n```json\n{\"decision\":\"APPROVE\"}\n```"
	const objectJSON = `{"decision":"WAIT","baseline":"candidate","summary":"Missing execution evidence"}`
	schema := `{"type":"object"}`
	missing := "Claude result is missing a structured output object"
	cases := []struct {
		name       string
		schema     string
		isError    bool
		structured json.RawMessage // nil omits the field entirely
		prose      string          // overrides the shared fenced prose when set
		wantText   string
		wantErr    string
	}{
		{
			name:       "structured object replaces prose",
			schema:     schema,
			structured: json.RawMessage(objectJSON),
			wantText:   objectJSON,
		},
		{
			name:    "missing structured output rejects fenced JSON prose",
			schema:  schema,
			wantErr: missing,
		},
		{
			name:    "missing structured output rejects plain prose",
			schema:  schema,
			prose:   "Human decision: the candidate is approved.\n\nReport: all checks passed.",
			wantErr: missing,
		},
		{
			name:       "explicit null structured output is rejected",
			schema:     schema,
			structured: json.RawMessage("null"),
			wantErr:    missing,
		},
		{
			name:       "array structured output is rejected",
			schema:     schema,
			structured: json.RawMessage(`["verdict","pass"]`),
			wantErr:    missing,
		},
		{
			name:     "legacy prose result is preserved",
			wantText: prose,
		},
		{
			name:       "provider error preserves error text",
			schema:     schema,
			isError:    true,
			structured: json.RawMessage(objectJSON),
			wantText:   "provider exploded",
			wantErr:    "provider exploded",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := newStdioDriver(CLI{}, SessionConfig{claudeOutputSchema: tc.schema}, &claudeProtocol{pending: []string{"original"}})
			turn := &driverTurn{done: make(chan struct{})}
			caseProse := prose
			if tc.prose != "" {
				caseProse = tc.prose
			}
			turn.parse.text = caseProse
			d.mu.Lock()
			d.turn = turn
			d.mu.Unlock()
			result := caseProse
			if tc.isError {
				result = "provider exploded"
			}
			frame, err := json.Marshal(struct {
				Type             string          `json:"type"`
				UserMessageUUID  string          `json:"user_message_uuid"`
				IsError          bool            `json:"is_error"`
				Result           string          `json:"result"`
				StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
			}{
				Type:             "result",
				UserMessageUUID:  "original",
				IsError:          tc.isError,
				Result:           result,
				StructuredOutput: tc.structured,
			})
			if err != nil {
				t.Fatal(err)
			}
			d.onLine(frame)
			select {
			case <-turn.done:
			case <-time.After(time.Second):
				t.Fatal("result frame did not finish the turn")
			}
			d.queueMu.Lock()
			defer d.queueMu.Unlock()
			var finished *SessionEvent
			for i := range d.queue {
				if d.queue[i].Kind == SessionTurnFinished {
					finished = &d.queue[i]
				}
			}
			if finished == nil {
				t.Fatal("no SessionTurnFinished event emitted")
			}
			if finished.Text != tc.wantText {
				t.Fatalf("final text = %q, want %q", finished.Text, tc.wantText)
			}
			if tc.wantErr == "" {
				if finished.Err != nil {
					t.Fatalf("unexpected error: %v", finished.Err)
				}
				return
			}
			if finished.Err == nil || !strings.Contains(finished.Err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want containing %q", finished.Err, tc.wantErr)
			}
		})
	}
}

func TestClaudeWorkerPersonalDirectory(t *testing.T) {
	home := t.TempDir()
	request := SessionConfig{Env: map[string]string{"CLICKVIBE_WORKER_HOME": home}}
	args, _ := claudeArgs(request)
	index := slices.Index(args, "--add-dir")
	if index < 0 || index+1 >= len(args) || args[index+1] != home {
		t.Fatalf("personal directory not passed: %v", args)
	}
	request.ReadOnly = true
	args, _ = claudeArgs(request)
	if slices.Contains(args, "--add-dir") {
		t.Fatal("personal directory added in read-only mode")
	}
}

func TestClaudeJSONSchemaFlag(t *testing.T) {
	schema := `{"type":"object"}`
	args, _ := claudeArgs(SessionConfig{claudeOutputSchema: schema})
	i := slices.Index(args, "--json-schema")
	if i < 0 {
		t.Fatal("--json-schema flag missing for structured output config")
	}
	if i+1 >= len(args) || args[i+1] != schema {
		t.Fatalf("--json-schema flag value = %v, want %q", args[i+1:], schema)
	}
	args, _ = claudeArgs(SessionConfig{})
	if slices.Contains(args, "--json-schema") {
		t.Fatal("--json-schema flag present on legacy config")
	}
}
