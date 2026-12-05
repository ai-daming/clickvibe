package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"testing"
	"time"
)

// snapshotEvents copies the queued events so assertions never inspect
// the queue (or call eventKinds) while holding queueMu.
func snapshotEvents(d *stdioDriver) []SessionEvent {
	d.queueMu.Lock()
	defer d.queueMu.Unlock()
	return append([]SessionEvent(nil), d.queue...)
}

func TestCodexThreadModelCapture(t *testing.T) {
	for _, tc := range []struct {
		name, session, reply, wantID, want string
		wantErr                            bool
	}{
		{name: "start", reply: `{"thread":{"id":"thread-new"},"model":"gpt-5.4"}`, wantID: "thread-new", want: "gpt-5.4"},
		{name: "resume trims", session: "thread-old", reply: `{"thread":{"id":"thread-old"},"model":" gpt-5.4 "}`, wantID: "thread-old", want: "gpt-5.4"},
		{name: "resume rejects switched identity", session: "thread-old", reply: `{"thread":{"id":"thread-other"},"model":"gpt-5.4"}`, wantErr: true},
		{name: "failed reply captures nothing", reply: `null`, wantErr: true},
		{name: "default ignored", reply: `{"thread":{"id":"thread-new"},"model":"default"}`, wantID: "thread-new"},
		{name: "absent model ignored", reply: `{"thread":{"id":"thread-new"}}`, wantID: "thread-new"},
		{name: "object model ignored", reply: `{"thread":{"id":"thread-new"},"model":{"name":"gpt-5.4"}}`, wantID: "thread-new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			d.input, d.cmd, d.proto = writer, &exec.Cmd{}, &codexProtocol{}
			d.config.Role.Backend = "codex"
			d.config.SessionID = tc.session
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			deadline, _ := ctx.Deadline()
			if err := reader.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			requests := bufio.NewScanner(reader)
			expectRequest := func(want string) {
				t.Helper()
				var frame driverFrame
				if !requests.Scan() || json.Unmarshal(requests.Bytes(), &frame) != nil || frame.Method != want {
					t.Fatalf("request = %q, want method %q, scan error = %v", requests.Text(), want, requests.Err())
				}
			}
			initErr := make(chan error, 1)
			go func() { initErr <- d.proto.init(ctx, d) }()
			expectRequest("initialize")
			d.onLine([]byte(`{"id":1,"result":{}}`))
			expectRequest("initialized")
			method := "thread/start"
			if tc.session != "" {
				method = "thread/resume"
			}
			expectRequest(method)
			d.onLine([]byte(`{"id":2,"result":` + tc.reply + `}`))
			select {
			case err := <-initErr:
				if (err != nil) != tc.wantErr {
					t.Fatalf("init error = %v, wantErr %v", err, tc.wantErr)
				}
			case <-ctx.Done():
				t.Fatal("codex init never completed")
			}
			if tc.wantErr {
				if d.model != "" {
					t.Fatalf("failed handshake recorded model %q", d.model)
				}
				return
			}
			if d.SessionID() != tc.wantID || d.model != tc.want {
				t.Fatalf("session %q model %q, want %q / %q", d.SessionID(), d.model, tc.wantID, tc.want)
			}
			if tc.want == "" {
				return
			}
			// The captured session model must initialize a future turn's events.
			d.mu.Lock()
			d.turn = &driverTurn{done: make(chan struct{})}
			d.mu.Unlock()
			d.onLine([]byte(`{"method":"item/completed","params":{"threadId":"` + tc.wantID + `","turnId":"t1","item":{"type":"agentMessage","text":"done"}}}`))
			d.onLine([]byte(`{"method":"turn/completed","params":{"threadId":"` + tc.wantID + `","turn":{"id":"t1","status":"completed"}}}`))
			events := snapshotEvents(d)
			if len(events) == 0 || events[len(events)-1].Kind != SessionTurnFinished {
				t.Fatalf("turn never finished: %v", eventKinds(d))
			}
			for _, event := range events {
				if event.Model != tc.want {
					t.Fatalf("%s carried model %q, want %q", event.Kind, event.Model, tc.want)
				}
				if event.SessionID != tc.wantID {
					t.Fatalf("%s changed the session identity to %q", event.Kind, event.SessionID)
				}
			}
			if d.turn != nil {
				t.Fatal("completed codex turn stayed open")
			}
		})
	}
}

func TestCodexHistoricThreadModelCapture(t *testing.T) {
	for _, method := range []string{"thread/start", "thread/resume"} {
		t.Run(method, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			d.config.Role.Backend = "codex"
			d.transport = &detachedTransport{}
			d.sentRequests = map[string]string{"1": "initialize", "2": method, "3": method, "4": method}
			d.onLine([]byte(`{"id":1,"result":{"model":"ignored"}}`))
			if d.model != "" {
				t.Fatalf("initialize recorded model %q", d.model)
			}
			d.onLine([]byte(`{"id":2,"result":{"thread":{"id":"thread-old"},"model":"gpt-5.4"}}`))
			d.onLine([]byte(`{"id":3,"result":{"thread":{"id":"thread-other"},"model":"wrong-session"}}`))
			d.onLine([]byte(`{"id":4,"error":{"message":"failed"},"result":{"thread":{"id":"thread-old"},"model":"wrong-result"}}`))
			if d.session != "thread-old" || d.model != "gpt-5.4" {
				t.Fatalf("replayed session %q model %q, want thread-old / gpt-5.4", d.session, d.model)
			}
		})
	}
}

func TestPiTurnModelCarriedOnEvents(t *testing.T) {
	d := NewSessionDriver("").(*stdioDriver)
	d.mu.Lock()
	d.turn, d.proto, d.session = &driverTurn{done: make(chan struct{})}, piProtocol{}, "sess"
	d.mu.Unlock()
	d.onLine([]byte(`{"type":"message_end","message":{"role":"assistant","provider":" fixture-two ","model":" glm-5.3-flash ","stopReason":"toolUse","content":[{"type":"text","text":"checking"}]}}`))
	d.onLine([]byte(`{"type":"agent_settled"}`))
	events := snapshotEvents(d)
	if len(events) == 0 || events[0].Kind != SessionTurnStarted || events[len(events)-1].Kind != SessionTurnFinished {
		t.Fatalf("expected a finished turn, got %v", eventKinds(d))
	}
	for _, event := range events {
		if event.Model != "glm-5.3-flash" {
			t.Fatalf("%s carried model %q, want glm-5.3-flash", event.Kind, event.Model)
		}
		if event.PiModelRef != "fixture-two/glm-5.3-flash" {
			t.Fatalf("%s carried Pi model reference %q", event.Kind, event.PiModelRef)
		}
		if event.SessionID != "sess" {
			t.Fatalf("%s changed the session identity to %q", event.Kind, event.SessionID)
		}
	}
	if finished := events[len(events)-1]; finished.Aborted || finished.Err != nil {
		t.Fatalf("turn did not finish cleanly: %+v", finished)
	}
	// A later turn without its own capture must not inherit the model.
	d.mu.Lock()
	d.turn = &driverTurn{done: make(chan struct{})}
	d.mu.Unlock()
	d.onLine([]byte(`{"type":"agent_settled"}`))
	second := snapshotEvents(d)[len(events):]
	if len(second) == 0 || second[len(second)-1].Kind != SessionTurnFinished {
		t.Fatalf("second turn never finished: %v", eventKinds(d))
	}
	for _, event := range second {
		if event.Model != "" || event.PiModelRef != "" {
			t.Fatalf("second turn %s inherited model %q ref %q", event.Kind, event.Model, event.PiModelRef)
		}
	}
}

func TestPiTurnModelReferenceRequiresCompleteObservation(t *testing.T) {
	for _, tc := range []struct{ name, later, wantRef string }{
		{"same model", `"provider":"fixture-two","model":"shared-model"`, "fixture-two/shared-model"},
		{"different model", `"provider":"fixture-two","model":"other-model"`, ""},
		{"missing provider", `"model":"shared-model"`, ""},
		{"blank provider", `"provider":" ","model":"shared-model"`, ""},
		{"object provider", `"provider":{"id":"fixture-two"},"model":"shared-model"`, ""},
		{"slash-only provider", `"provider":"/","model":"shared-model"`, ""},
		{"control character in provider", `"provider":"fix\ture","model":"shared-model"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			d.turn, d.proto = &driverTurn{done: make(chan struct{})}, piProtocol{}
			d.onLine([]byte(`{"type":"message_end","message":{"role":"assistant","provider":"fixture-one","model":"/"}}`))
			d.onLine([]byte(`{"type":"message_end","message":{"role":"assistant","model":"shared-model"}}`))
			d.onLine([]byte(`{"type":"message_end","message":{"role":"assistant",` + tc.later + `}}`))
			d.onLine([]byte(`{"type":"agent_settled"}`))
			events := snapshotEvents(d)
			wantKinds := []string{SessionTurnStarted, SessionActivity, SessionActivity, SessionActivity, SessionActivity, SessionTurnFinished}
			if len(events) != len(wantKinds) {
				t.Fatalf("unexpected event stream: %v", eventKinds(d))
			}
			for i, event := range events {
				var wantModel, wantRef string
				if i >= 2 {
					wantModel = "shared-model"
				}
				if i >= 3 {
					wantRef = tc.wantRef
				}
				if event.Kind != wantKinds[i] || event.Model != wantModel || event.PiModelRef != wantRef || event.Err != nil {
					t.Fatalf("event %d = %s model %q ref %q err %v, want %s model %q ref %q", i,
						event.Kind, event.Model, event.PiModelRef, event.Err, wantKinds[i], wantModel, wantRef)
				}
			}
		})
	}
}

func TestPiModelLenientPayloads(t *testing.T) {
	for _, tc := range []struct{ name, line string }{
		{"string message", `{"type":"message_end","message":"plain text"}`},
		{"numeric model", `{"type":"message_end","message":{"role":"assistant","model":42}}`},
		{"object model", `{"type":"message_end","message":{"role":"assistant","model":{"id":"m"}}}`},
		{"missing model", `{"type":"message_end","message":{"role":"assistant","provider":"fixture-two"}}`},
		{"default model", `{"type":"message_end","message":{"role":"assistant","provider":"fixture-two","model":"default"}}`},
		{"blank model", `{"type":"message_end","message":{"role":"assistant","model":"  "}}`},
		{"control character in model", `{"type":"message_end","message":{"role":"assistant","provider":"fixture-two","model":"sha\u0000red"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			d.mu.Lock()
			d.turn, d.proto = &driverTurn{done: make(chan struct{})}, piProtocol{}
			d.mu.Unlock()
			d.onLine([]byte(tc.line))
			d.onLine([]byte(`{"type":"agent_settled"}`))
			if d.turn != nil {
				t.Fatal("agent_settled did not finish the turn")
			}
			events := snapshotEvents(d)
			if len(events) == 0 || events[0].Kind != SessionTurnStarted || events[len(events)-1].Kind != SessionTurnFinished {
				t.Fatalf("payload broke the event stream: %v", eventKinds(d))
			}
			for _, event := range events {
				if event.Model != "" || event.PiModelRef != "" {
					t.Fatalf("%s recorded model %q ref %q", event.Kind, event.Model, event.PiModelRef)
				}
				if event.Err != nil {
					t.Fatalf("%s surfaced %v", event.Kind, event.Err)
				}
			}
		})
	}
}

func TestClaudeInitModelCapture(t *testing.T) {
	for _, tc := range []struct {
		name, session, line, want string
		wantErr                   bool
	}{
		{name: "init", session: "sess-1", line: `{"type":"system","subtype":"init","session_id":"sess-1","model":"claude-sonnet-4-6"}`, want: "claude-sonnet-4-6"},
		{name: "default ignored", session: "sess-1", line: `{"type":"system","subtype":"init","session_id":"sess-1","model":" default "}`},
		{name: "wrong type ignored", session: "sess-1", line: `{"type":"system","subtype":"init","session_id":"sess-1","model":[1,2]}`},
		{name: "mismatched session rejected", session: "sess-1", line: `{"type":"system","subtype":"init","session_id":"other","model":"claude-sonnet-4-6"}`, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			turn := &driverTurn{done: make(chan struct{})}
			d.mu.Lock()
			d.turn, d.proto, d.session = turn, &claudeProtocol{sessionID: tc.session}, tc.session
			d.mu.Unlock()
			d.onLine([]byte(tc.line))
			if tc.wantErr {
				select {
				case <-turn.done:
				default:
					t.Fatal("switched session identity left the turn open")
				}
				if d.model != "" {
					t.Fatalf("rejected init recorded model %q", d.model)
				}
				return
			}
			if d.model != tc.want {
				t.Fatalf("session model %q, want %q", d.model, tc.want)
			}
			// The captured session model must initialize a future turn's events.
			d.onLine([]byte(`{"type":"assistant","session_id":"sess-1","message":{"content":[{"type":"text","text":"hi"}]}}`))
			events := snapshotEvents(d)
			if len(events) < 3 {
				t.Fatalf("events missing: %v", eventKinds(d))
			}
			for _, event := range events {
				if event.Model != tc.want {
					t.Fatalf("%s carried model %q, want %q", event.Kind, event.Model, tc.want)
				}
				if event.SessionID != tc.session {
					t.Fatalf("%s changed the session identity to %q", event.Kind, event.SessionID)
				}
			}
		})
	}
}

func TestClaudeModelReportedBeforeTurn(t *testing.T) {
	d := NewSessionDriver("").(*stdioDriver)
	d.proto = &claudeProtocol{sessionID: "session"}
	d.session = "session"
	d.onLine([]byte(`{"type":"system","subtype":"init","session_id":"other","model":"ignored"}`))
	d.onLine([]byte(`{"type":"system","subtype":"status","session_id":"session","model":"ignored"}`))
	if d.model != "" {
		t.Fatalf("unexpected model %q", d.model)
	}
	d.onLine([]byte(`{"type":"system","subtype":"init","session_id":"session","model":"claude-fixture"}`))
	d.turn = &driverTurn{done: make(chan struct{})}
	d.onLine([]byte(`{"type":"result","session_id":"session","result":"done"}`))
	events := snapshotEvents(d)
	result := events[len(events)-1]
	if result.Kind != SessionTurnFinished || result.Model != "claude-fixture" || result.SessionID != "session" {
		t.Fatalf("terminal event = %+v", result)
	}
}

func TestModelCarriedAcrossReplayEmit(t *testing.T) {
	d := NewSessionDriver("").(*stdioDriver)
	d.transport = &detachedTransport{}
	d.srcSeq.Store(7)
	d.srcIdx.Store(3)
	d.emitFloor = 5
	d.session, d.proto = "sess", piProtocol{}
	d.turn = &driverTurn{done: make(chan struct{})}
	d.onLine([]byte(`{"type":"message_end","message":{"role":"assistant","provider":"fixture-two","model":"fixture-two/shared-model"}}`))
	events := snapshotEvents(d)
	if len(events) != 2 || events[0].Kind != SessionTurnStarted || events[1].Kind != SessionActivity {
		t.Fatalf("unexpected replayed events: %v", eventKinds(d))
	}
	started, activity := events[0], events[1]
	if started.SourceSeq != 7 || started.SourceIndex != 2*4+1 ||
		activity.SourceSeq != 7 || activity.SourceIndex != 2*4 {
		t.Fatalf("replayed indices moved: %d/%d and %d/%d",
			started.SourceSeq, started.SourceIndex, activity.SourceSeq, activity.SourceIndex)
	}
	for _, event := range []SessionEvent{started, activity} {
		if event.Model != "fixture-two/shared-model" || event.PiModelRef != "fixture-two/fixture-two/shared-model" || event.SessionID != "sess" {
			t.Fatalf("%s carried model %q ref %q session %q", event.Kind, event.Model, event.PiModelRef, event.SessionID)
		}
	}
}
