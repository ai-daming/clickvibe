package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

type reviewerRetrySignal interface {
	error
	ReviewerRetryNotBefore() time.Time
}

const claudeRateLimitCause = "Claude model provider rate limit (HTTP 429, code 1302)"

func requireClaudeRetrySignal(t *testing.T, err error) reviewerRetrySignal {
	t.Helper()
	if err == nil {
		t.Fatal("missing Claude model-limit error")
	}
	var signal reviewerRetrySignal
	if !errors.As(err, &signal) {
		t.Fatalf("error %v (%T) does not implement the reviewer retry signal", err, err)
	}
	return signal
}

func requireNoClaudeRetrySignal(t *testing.T, err error) {
	t.Helper()
	var signal reviewerRetrySignal
	if errors.As(err, &signal) {
		t.Fatalf("error %v (%T) unexpectedly implements the reviewer retry signal", err, err)
	}
}

func TestClaudeRateLimitResultCarriesReviewerRetrySignal(t *testing.T) {
	const providerResult = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	err := claudeResultTurnError(t, map[string]any{
		"result": providerResult,
	})
	signal := requireClaudeRetrySignal(t, err)
	if got := signal.ReviewerRetryNotBefore(); !got.IsZero() {
		t.Fatalf("reviewer retry hint = %v, want no explicit hint for an envelope without timing", got)
	}
	if err.Error() != claudeRateLimitCause {
		t.Fatalf("typed error = %q, want fixed %q", err, claudeRateLimitCause)
	}
	if strings.Contains(err.Error(), "您的账户") {
		t.Fatalf("typed error leaked provider text: %q", err)
	}
	if strings.ContainsAny(err.Error(), "\r\n") {
		t.Fatalf("typed error is not one line: %q", err)
	}
}

func TestClaudeModelLimitResultClassification(t *testing.T) {
	const rateEnvelope = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	cases := []struct {
		name      string
		fields    map[string]any
		wantTyped bool
		wantCause string
	}{
		{
			name:      "native anchored envelope",
			fields:    map[string]any{"result": rateEnvelope},
			wantTyped: true,
		},
		{
			name:      "anchored envelope in errors array",
			fields:    map[string]any{"result": "", "errors": []string{rateEnvelope}},
			wantTyped: true,
		},
		{
			name: "structured provider status and business code",
			fields: map[string]any{
				"result": "", "status": 429, "code": 1302,
			},
			wantTyped: true,
		},
		{
			name: "nested provider error fields",
			fields: map[string]any{
				"result": "",
				"error": map[string]any{
					"status": "429", "code": "1302", "type": "rate_limit_error",
					"message": "fixture-private-value-732",
				},
			},
			wantTyped: true,
		},
		{
			name: "arbitrary 429 without business code",
			fields: map[string]any{
				"result": "", "status": 429,
			},
			wantTyped: true,
			wantCause: "Claude model provider rate limit (HTTP 429)",
		},
		{
			name:      "429 business code 1308 five-hour quota",
			fields:    map[string]any{"result": `Request rejected (429) · [1308][您的账户已达到 5 小时的使用上限]`},
			wantTyped: false,
		},
		{
			name:      "billing or balance rejection",
			fields:    map[string]any{"result": `Request rejected (429) · [1113][您的账户余额不足，请充值]`},
			wantTyped: false,
		},
		{
			name:      "authentication rejection",
			fields:    map[string]any{"result": `Request rejected (401) · [1000][Invalid API key]`},
			wantTyped: false,
		},
		{
			name:      "parameter rejection",
			fields:    map[string]any{"result": `Request rejected (400) · [1210][Invalid request parameter]`},
			wantTyped: false,
		},
		{
			name: "structured quota code",
			fields: map[string]any{
				"result": "", "status": 429, "code": 1308,
			},
			wantTyped: false,
		},
		{
			name: "structured quota type beside rate code",
			fields: map[string]any{
				"result": "", "status": 429, "code": 1302, "error_type": "insufficient_quota",
			},
			wantTyped: false,
		},
		{
			name: "conflicting status and business code",
			fields: map[string]any{
				"result": "", "status": 401, "code": 1302,
			},
			wantTyped: false,
		},
		{
			name:      "unanchored keywords in provider detail",
			fields:    map[string]any{"result": `upstream said 429 rate limit code 1302`},
			wantTyped: false,
		},
		{
			name:      "anchored envelope with trailing detail",
			fields:    map[string]any{"result": rateEnvelope + " retry now"},
			wantTyped: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := claudeResultTurnError(t, tc.fields)
			if !tc.wantTyped {
				requireNoClaudeRetrySignal(t, err)
				if err == nil {
					t.Fatal("expected the existing terminal error for a rejected result")
				}
				return
			}
			signal := requireClaudeRetrySignal(t, err)
			if got := signal.ReviewerRetryNotBefore(); !got.IsZero() {
				t.Fatalf("unexpected retry hint %v for result without timing", got)
			}
			wantCause := tc.wantCause
			if wantCause == "" {
				wantCause = claudeRateLimitCause
			}
			if err.Error() != wantCause {
				t.Fatalf("typed error = %q, want fixed %q", err, wantCause)
			}
		})
	}
}

func TestClaudeAssistantFailureNeedsTerminalResultEvidence(t *testing.T) {
	run := func(t *testing.T, assistantError string, fields map[string]any) SessionEvent {
		t.Helper()
		d := newStdioDriver(CLI{}, SessionConfig{}, &claudeProtocol{pending: []string{"original"}})
		turn := &driverTurn{done: make(chan struct{})}
		d.mu.Lock()
		d.turn = turn
		d.mu.Unlock()
		assistant := map[string]any{
			"type": "assistant", "user_message_uuid": "original", "error": assistantError,
			"message": map[string]any{"role": "assistant", "content": []any{}},
		}
		raw, err := json.Marshal(assistant)
		if err != nil {
			t.Fatal(err)
		}
		d.onLine(raw)
		select {
		case <-turn.done:
			t.Fatal("assistant error frame alone must not finish the turn")
		default:
		}
		fields["user_message_uuid"] = "original"
		result := map[string]any{"type": "result", "is_error": true}
		for key, value := range fields {
			result[key] = value
		}
		raw, err = json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		d.onLine(raw)
		return finishedEvent(t, d, turn)
	}
	t.Run("rate limit assistant error beside terminal is_error", func(t *testing.T) {
		event := run(t, "rate_limit", map[string]any{"result": "provider rejected the request"})
		signal := requireClaudeRetrySignal(t, event.Err)
		if !signal.ReviewerRetryNotBefore().IsZero() {
			t.Fatalf("retry hint = %v, want zero without explicit timing", signal.ReviewerRetryNotBefore())
		}
	})
	t.Run("rate limit envelope lacks spoof protection from billing error", func(t *testing.T) {
		event := run(t, "billing_error", map[string]any{"result": "", "status": 429, "code": 1302})
		requireNoClaudeRetrySignal(t, event.Err)
		if event.Err == nil {
			t.Fatal("expected existing terminal error")
		}
	})
}

func TestClaudeModelLimitResultExplicitRetryTiming(t *testing.T) {
	before := time.Now()
	err := claudeResultTurnError(t, map[string]any{
		"result": "",
		"error": map[string]any{
			"status": 429, "code": 1302, "retry_after_seconds": 30,
		},
	})
	signal := requireClaudeRetrySignal(t, err)
	hint := signal.ReviewerRetryNotBefore()
	if hint.Before(before.Add(30*time.Second)) || hint.After(time.Now().Add(30*time.Second)) {
		t.Fatalf("reviewer retry hint = %v, want about 30s from %v", hint, before)
	}
}

func TestClaudeSuccessfulReportKeepsLimitKeywords(t *testing.T) {
	const providerResult = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	report := "Review report mentions " + providerResult + " as quoted evidence."
	event := claudeResultTurnEvent(t, map[string]any{
		"is_error": false, "result": report,
	})
	if event.Err != nil {
		t.Fatalf("successful report failed: %v", event.Err)
	}
	if event.Text != report {
		t.Fatalf("successful report text = %q, want %q", event.Text, report)
	}
}

func TestClaudeAssistantAndToolSpoofDoesNotTriggerLimit(t *testing.T) {
	const providerResult = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	d := newStdioDriver(CLI{}, SessionConfig{}, &claudeProtocol{pending: []string{"original"}})
	turn := &driverTurn{done: make(chan struct{})}
	d.mu.Lock()
	d.turn = turn
	d.mu.Unlock()
	for _, line := range []string{
		`{"type":"assistant","user_message_uuid":"original","message":{"role":"assistant","content":[{"type":"text","text":` + claudeQuoteJSON(providerResult) + `}]}}`,
		`{"type":"assistant","user_message_uuid":"original","message":{"role":"assistant","content":[{"type":"tool_use","id":"tool-1","name":"Bash","input":{"command":` + claudeQuoteJSON(providerResult) + `}}]}}`,
		`{"type":"result","user_message_uuid":"original","is_error":false,"result":"approved verdict"}`,
	} {
		d.onLine([]byte(line))
	}
	finished := finishedEvent(t, d, turn)
	if finished.Err != nil {
		t.Fatalf("ordinary assistant/tool content triggered an error: %v", finished.Err)
	}
	if finished.Text != "approved verdict" {
		t.Fatalf("finished text = %q, want approved verdict", finished.Text)
	}
}

func TestClaudeRateLimitResultDoesNotOverrideCancellation(t *testing.T) {
	const providerResult = `Request rejected (429) · [1302][您的账户已达到速率限制，请您控制请求频率]`
	d := newStdioDriver(CLI{}, SessionConfig{}, &claudeProtocol{pending: []string{"original"}})
	turn := &driverTurn{done: make(chan struct{}), abortPending: true}
	d.mu.Lock()
	d.turn = turn
	d.mu.Unlock()
	frame, err := json.Marshal(map[string]any{
		"type": "result", "user_message_uuid": "original", "queued_turn_count": 0,
		"is_error": true, "result": providerResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.onLine(frame)
	finished := finishedEvent(t, d, turn)
	if !finished.Aborted || finished.Err != nil {
		t.Fatalf("cancelled result finished as aborted=%t err=%v, want aborted=true err=nil", finished.Aborted, finished.Err)
	}
}

func claudeQuoteJSON(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// claudeResultTurnEvent runs one native Claude result frame through the
// driver and returns its terminal event. The caller only overrides native
// result fields.
func claudeResultTurnEvent(t *testing.T, fields map[string]any) SessionEvent {
	t.Helper()
	d := newStdioDriver(CLI{}, SessionConfig{}, &claudeProtocol{pending: []string{"original"}})
	turn := &driverTurn{done: make(chan struct{})}
	d.mu.Lock()
	d.turn = turn
	d.mu.Unlock()
	frame := map[string]any{
		"type": "result", "user_message_uuid": "original", "is_error": true,
	}
	for key, value := range fields {
		frame[key] = value
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	d.onLine(raw)
	return finishedEvent(t, d, turn)
}

func claudeResultTurnError(t *testing.T, fields map[string]any) error {
	t.Helper()
	return claudeResultTurnEvent(t, fields).Err
}

func finishedEvent(t *testing.T, d *stdioDriver, turn *driverTurn) SessionEvent {
	t.Helper()
	select {
	case <-turn.done:
	case <-time.After(time.Second):
		t.Fatal("result frame did not finish the turn")
	}
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	for _, event := range d.queue {
		if event.Kind == SessionTurnFinished {
			return event
		}
	}
	t.Fatal("no SessionTurnFinished event emitted")
	return SessionEvent{}
}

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
