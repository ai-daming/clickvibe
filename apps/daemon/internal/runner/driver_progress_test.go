package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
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

func TestCodexTransportNotice(t *testing.T) {
	const retry = `"willRetry":true,"error":`
	for _, tc := range []struct {
		name, method, params, wantType, wantAction string
	}{
		{"retry counter", "error", retry + `{"message":"Reconnecting... 2/5","additionalDetails":"Bearer private"}`, "transport_notice", "reconnect 2/5"},
		{"maximum counter", "error", retry + `{"message":"Reconnecting... 999/999"}`, "transport_notice", "reconnect 999/999"},
		{"zero", "error", retry + `{"message":"Reconnecting... 0/5"}`, "transport_notice", "reconnect"},
		{"leading zero", "error", retry + `{"message":"Reconnecting... 2/05"}`, "transport_notice", "reconnect"},
		{"out of order", "error", retry + `{"message":"Reconnecting... 6/5"}`, "transport_notice", "reconnect"},
		{"oversized counter", "error", retry + `{"message":"Reconnecting... 2/1000"}`, "transport_notice", "reconnect"},
		{"non ASCII counter", "error", retry + `{"message":"Reconnecting... ２/５"}`, "transport_notice", "reconnect"},
		{"retry text with newline", "error", retry + `{"message":"Reconnecting... 2/5\nBearer private"}`, "transport_notice", "reconnect"},
		{"retry text with credentials", "error", retry + `{"message":"Reconnecting... 2/5 https://user:password@proxy.invalid/api Bearer hidden /home/private/config"}`, "transport_notice", "reconnect"},
		{"empty retry message", "error", retry + `{"message":""}`, "transport_notice", "reconnect"},
		{"missing retry message", "error", retry + `{}`, "transport_notice", "reconnect"},
		{"malformed retry message", "error", retry + `{"message":["Reconnecting... 2/5"]}`, "transport_notice", "reconnect"},
		{"malformed retry error", "error", retry + `"Reconnecting... 2/5"`, "transport_notice", "reconnect"},
		{"missing retry error", "error", `"willRetry":true`, "transport_notice", "reconnect"},
		{"ordinary error", "error", `"willRetry":false,"error":{"message":"Reconnecting... 2/5"}`, "turn", "error"},
		{"absent retry flag", "error", `"error":{"message":"Reconnecting... 2/5"}`, "turn", "error"},
		{"null retry flag", "error", `"willRetry":null,"error":{"message":"Reconnecting... 2/5"}`, "turn", "error"},
		{"invalid retry flag", "error", `"willRetry":"true","error":{"message":"Reconnecting... 2/5"}`, "", ""},
		{"HTTPS warning", "warning", `"message":"Falling back from WebSockets to HTTPS transport"`, "transport_notice", "fallback https"},
		{"HTTP warning", "warning", `"message":"Falling back from WebSockets to HTTP transport."`, "transport_notice", "fallback"},
		{"empty warning message", "warning", `"message":"  "`, "transport_notice", "fallback"},
		{"missing warning message", "warning", `"turnId":"turn"`, "transport_notice", "fallback"},
		{"null warning message", "warning", `"message":null`, "transport_notice", "fallback"},
		{"malformed warning message", "warning", `"message":{"detail":"https://example.invalid"}`, "transport_notice", "fallback"},
		{"unrelated warning", "warning", `"message":"Profile has a fallback model configured for local use"`, "turn", "warning"},
		{"unrelated falling back warning", "warning", `"message":"Falling back to local model settings."`, "turn", "warning"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			d.session, d.proto = "thread", &codexProtocol{}
			d.turn = &driverTurn{id: "turn", done: make(chan struct{})}
			line := `{"method":"` + tc.method + `","params":{"threadId":"thread",` + tc.params + `}}`
			d.onLine([]byte(line))
			if tc.wantType == "" {
				if len(d.queue) != 0 {
					t.Fatalf("invalid frame emitted %d events", len(d.queue))
				}
				return
			}
			if len(d.queue) != 2 || d.queue[1].Kind != SessionActivity {
				t.Fatalf("expected turn start and activity, got %v", eventKinds(d))
			}
			entry := d.queue[1].Trace
			if entry.Type != tc.wantType || entry.Action != tc.wantAction || entry.AnalysisSummary != "" {
				t.Fatalf("activity = %q / %q / %q, want %q / %q / empty", entry.Type, entry.Action, entry.AnalysisSummary, tc.wantType, tc.wantAction)
			}
			if detail, ok := entry.Detail.(json.RawMessage); !ok || string(detail) != line {
				t.Fatal("native frame was not preserved in restricted trace detail")
			}
			if d.turn == nil {
				t.Fatal("notification closed the active turn")
			}
		})
	}
}

func TestCodexTransportNoticeDetachedProgress(t *testing.T) {
	ctx := t.Context()
	db, task, _, root := newDetachedStore(t)
	logs := filepath.Join(root, "logs")
	actor := store.Actor{ID: task.ID + "-w1", TaskID: task.ID, Role: "worker", Label: "w1", Backend: "codex"}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "fixture"}
	var log *runlog.ActorLog
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(active *store.ActorTurn) (err error) {
			log, err = runlog.PrepareActorLog(logs, task, actor, active, "fixture")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })

	const private = `https://user:password@proxy.invalid/api Bearer hidden /home/private/config`
	warning, err := json.Marshal("Falling back from WebSockets to HTTPS transport. " + private + "\n\t" + strings.Repeat("x", 2048))
	if err != nil {
		t.Fatal(err)
	}
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 9)
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"clickvibe-daemon"}}}`),
		outFrame(2, `{"id":1,"result":{"thread":{"id":"thread"}}}`),
		stdinFrame(3, `{"id":2,"method":"turn/start","params":{"threadId":"thread","input":[{"type":"text","text":"hi"}]}}`),
		outFrame(4, `{"id":2,"result":{"turn":{"id":"turn"}}}`),
		outFrame(5, `{"method":"error","params":{"threadId":"thread","turnId":"wrong","willRetry":true,"error":{"message":"Reconnecting... 1/5"}}}`),
		outFrame(6, `{"method":"warning","params":{"threadId":"wrong","message":"Falling back from WebSockets to HTTPS transport"}}`),
		outFrame(7, `{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"message":"Reconnecting... 2/5","additionalDetails":"`+private+`"}}}`),
		{Seq: 8, Stream: "stdout", Data: []byte(`{"method":"warning","params":{"threadId":"thread","message":` + string(warning) + "}}\n" +
			`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"final_answer","text":"done"}}}` + "\n")},
		outFrame(9, `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed","error":null}}}`),
	}); err != nil {
		t.Fatal(err)
	}
	controller := &TaskController{ctx: ctx, config: ControllerConfig{Store: db}, task: task}
	worker := &controllerActor{actor: actor, turn: &turn, log: log}
	var finished *SessionEvent
	for _, event := range d.queue {
		switch event.Kind {
		case SessionActivity:
			if event.SourceSeq < 7 {
				t.Fatalf("out-of-scope activity published at source frame %d", event.SourceSeq)
			}
			// The resumed worker may replay the same source frame again.
			for range 2 {
				if err := controller.sessionEvent(worker, event); err != nil {
					t.Fatal(err)
				}
			}
		case SessionTurnFinished:
			finished = &event
		}
	}
	if finished == nil || finished.Err != nil || finished.Aborted || finished.Text != "done" || finished.SessionID != "thread" {
		t.Fatalf("unexpected successful turn result: %+v", finished)
	}

	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, event := range events {
		if event.Type != "run.progress" || event.RunID == nil || *event.RunID != turn.ID {
			continue
		}
		var payload map[string]json.RawMessage
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if string(payload["type"]) != `"transport_notice"` {
			continue
		}
		if _, ok := payload["detail"]; ok || payload["analysis_summary"] != nil {
			t.Fatal("provider details were included in public progress")
		}
		for _, fragment := range []string{"user:password", "proxy.invalid", "Bearer", "/home/private", `\n`, `\t`, strings.Repeat("x", 100)} {
			if strings.Contains(string(event.Payload), fragment) {
				t.Fatalf("public progress contains restricted fragment %q", fragment)
			}
		}
		actions = append(actions, string(payload["action"]))
	}
	if !slices.Equal(actions, []string{`"reconnect 2/5"`, `"fallback https"`}) {
		t.Fatalf("transport actions = %v", actions)
	}
	info, err := os.Stat(turn.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("native trace has unexpected permissions %v", info.Mode().Perm())
	}
	raw, err := os.ReadFile(turn.LogPath)
	if err != nil || !strings.Contains(string(raw), private) {
		t.Fatalf("private trace did not retain provider details: %v", err)
	}
}

func TestCodexTransportNoticePreservesTerminalError(t *testing.T) {
	d := NewSessionDriver("").(*stdioDriver)
	d.session, d.proto = "thread", &codexProtocol{}
	d.turn = &driverTurn{id: "turn", done: make(chan struct{}), parse: parseState{backend: "codex"}}
	d.onLine([]byte(`{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":false,"error":{"message":"Model access denied"}}}`))
	d.onLine([]byte(`{"method":"error","params":{"threadId":"thread","turnId":"turn","willRetry":true,"error":{"message":"Reconnecting... 5/5"}}}`))
	d.onLine([]byte(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"failed","error":null}}}`))
	result := d.queue[len(d.queue)-1]
	if result.Kind != SessionTurnFinished || result.Aborted || result.Err == nil || result.Err.Error() != "codex agent: Model access denied" {
		t.Fatalf("unexpected failed turn result: %+v", result)
	}
}
