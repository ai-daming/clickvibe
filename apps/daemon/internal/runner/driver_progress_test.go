package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/api"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestDriverPublishesPublicAnalysisSummary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		protocol driverProtocol
		event    string
		want     string
		wantType string
	}{
		{"Pi public commentary", piProtocol{}, `{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"thinking","thinking":"private trace"},{"type":"text","text":"Review the existing package versions."}]}}`, "Review the existing package versions.", "thinking"},
		{"Pi private trace", piProtocol{}, `{"type":"message_update","assistantMessageEvent":{"type":"thinking_delta","delta":"private trace"}}`, "", "message"},
		{"Codex public summary", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"reasoning","summary":["Inspect the existing component contract."],"content":["private trace"]}}}`, "Inspect the existing component contract.", "thinking"},
		{"Codex private trace", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"reasoning","summary":[],"content":["private trace"]}}}`, "", "turn"},
		{"Codex public commentary", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","phase":"commentary","text":"I’ll check the existing tests."}}}`, "I’ll check the existing tests.", "thinking"},
		{"Codex blank commentary", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","phase":"commentary","text":"   "}}}`, "", "message"},
		{"Codex final answer", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","phase":"final_answer","text":"The final answer."}}}`, "", "message"},
		{"Codex unphased message", &codexProtocol{}, `{"method":"item/completed","params":{"item":{"type":"agentMessage","text":"Legacy plain answer."}}}`, "", "message"},
		{"Codex summary delta", &codexProtocol{}, `{"method":"item/reasoning/summaryTextDelta","params":{"itemId":"r1","summaryIndex":0,"delta":"partial public summary"}}`, "", "turn"},
		{"Codex summary part added", &codexProtocol{}, `{"method":"item/reasoning/summaryPartAdded","params":{"itemId":"r1","summaryIndex":1}}`, "", "turn"},
		{"Codex raw reasoning delta", &codexProtocol{}, `{"method":"item/reasoning/textDelta","params":{"itemId":"r1","contentIndex":0,"delta":"secret raw reasoning"}}`, "", "turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
				if event.Trace.AnalysisSummary != tc.want || tc.wantType != "" && event.Trace.Type != tc.wantType {
					t.Fatalf("unexpected public summary: %q, type %q, want %q / %q", event.Trace.AnalysisSummary, event.Trace.Type, tc.want, tc.wantType)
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

// TestCodexFinalResultParsingIsolatesCommentary pins turn/result isolation:
// phase commentary enriches progress only, message deltas never parse into
// the result, and unphased completed messages keep legacy final-answer
// compatibility.
func TestCodexFinalResultParsingIsolatesCommentary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		messages  []string
		wantText  string
		wantTypes []string
	}{
		{
			name: "commentary never becomes the final result",
			messages: []string{
				`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"commentary","text":"Checking the failing test first."}}}`,
				`{"method":"item/agentMessage/delta","params":{"threadId":"thread","turnId":"turn","itemId":"m2","delta":"The answer is"}}`,
				`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"final_answer","text":"The answer is done."}}}`,
			},
			wantText:  "The answer is done.",
			wantTypes: []string{"thinking", "message", "message", "result"},
		},
		{
			name: "unphased message stays the final answer",
			messages: []string{
				`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"commentary","text":"Narrating the plan."}}}`,
				`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","text":"Legacy plain answer."}}}`,
			},
			wantText:  "Legacy plain answer.",
			wantTypes: []string{"thinking", "message", "result"},
		},
		{
			name: "commentary-only turn yields no result text",
			messages: []string{
				`{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"commentary","text":"Still working."}}}`,
			},
			wantText:  "",
			wantTypes: []string{"thinking", "result"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewSessionDriver("").(*stdioDriver)
			d.session, d.proto = "thread", &codexProtocol{}
			d.turn = &driverTurn{id: "turn", done: make(chan struct{}), parse: parseState{backend: "codex"}}
			for _, message := range tc.messages {
				d.onLine([]byte(message))
			}
			d.onLine([]byte(`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed","error":null}}}`))
			var activities []string
			var finished *SessionEvent
			for i, event := range d.queue {
				switch event.Kind {
				case SessionActivity:
					activities = append(activities, event.Trace.Type)
					if event.Trace.Type == "thinking" && !strings.Contains(event.Trace.AnalysisSummary, "Checking") &&
						!strings.Contains(event.Trace.AnalysisSummary, "Narrating") && !strings.Contains(event.Trace.AnalysisSummary, "Still working") {
						t.Fatalf("activity %d lost its public commentary: %q", i, event.Trace.AnalysisSummary)
					}
				case SessionTurnFinished:
					finished = &d.queue[i]
				}
			}
			if !slices.Equal(activities, tc.wantTypes) {
				t.Fatalf("trace types = %v, want %v", activities, tc.wantTypes)
			}
			if finished == nil || finished.Err != nil || finished.Aborted || finished.Text != tc.wantText {
				t.Fatalf("unexpected turn result: %+v, want text %q", finished, tc.wantText)
			}
		})
	}
}

// TestCodexReplayPublishesSanitizedPublicProgress drives the full detached
// pipeline: raw codex frames through the driver, actor log, store and the
// authenticated SSE endpoint. The run.progress payloads and the stored
// last_action copies must be credential-redacted, space-folded and free of
// private reasoning, while the raw NDJSON keeps every native frame verbatim.
func TestCodexReplayPublishesSanitizedPublicProgress(t *testing.T) {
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

	const user, password = "deploy-bot", "s3cret-Password42"
	const bearer, token = "opaquesecretvalue456", "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	command := "go test ./pkg\nunrelated private words\n" +
		"curl -sS -H 'Authorization: Bearer " + bearer + "' https://example.invalid/api &&\n" +
		"export GH_TOKEN=" + token + "\n" +
		"git clone https://" + user + ":" + password + "@example.invalid/repo.git"
	// The wire frame JSON-escapes the real newlines the raw item carries.
	frameCommand, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	const oversizedMarker = "privateOversizedScript"
	oversized, err := json.Marshal("go test ./pkg -run " + strings.Repeat(oversizedMarker, 100))
	if err != nil {
		t.Fatal(err)
	}
	d := feedReplayDriver(t, "codex", &codexProtocol{}, 13)
	if err := d.feedReplay([]shim.Frame{
		stdinFrame(1, `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"clickvibe-daemon"}}}`),
		outFrame(2, `{"id":1,"result":{"thread":{"id":"thread"}}}`),
		stdinFrame(3, `{"id":2,"method":"turn/start","params":{"threadId":"thread","input":[{"type":"text","text":"hi"}]}}`),
		outFrame(4, `{"id":2,"result":{"turn":{"id":"turn"}}}`),
		outFrame(5, `{"method":"item/started","params":{"threadId":"thread","turnId":"turn","item":{"type":"commandExecution","command":`+string(frameCommand)+`,"commandActions":[{"type":"read","command":"cat README.md","name":"cat","path":"/repo/README.md"}],"cwd":"/repo","status":"inProgress"}}}`),
		outFrame(6, `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"reasoning","summary":["Checked the remote origin configuration. API_KEY = \"ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456 credentialTail288\" Continue."],"content":["private raw reasoning trace"]}}}`),
		outFrame(7, `{"method":"item/reasoning/summaryTextDelta","params":{"threadId":"thread","turnId":"turn","itemId":"r1","summaryIndex":0,"delta":"partial public"}}`),
		outFrame(8, `{"method":"item/started","params":{"threadId":"thread","turnId":"turn","item":{"type":"fileChange","changes":[{"path":"apps/web/src/app.go","kind":"update","diff":"..."}],"status":"inProgress"}}}`),
		outFrame(9, `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"commentary","text":"Verifying the patch now."}}}`),
		outFrame(10, `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"agentMessage","phase":"final_answer","text":"done answer"}}}`),
		outFrame(11, `{"method":"item/completed","params":{"threadId":"thread","turnId":"turn","item":{"type":"reasoning","summary":[],"content":["raw-only private reasoning"]}}}`),
		outFrame(12, `{"method":"item/started","params":{"threadId":"thread","turnId":"turn","item":{"type":"commandExecution","command":`+string(oversized)+`,"status":"inProgress"}}}`),
		outFrame(13, `{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"turn","status":"completed","error":null}}}`),
	}); err != nil {
		t.Fatal(err)
	}
	controller := &TaskController{ctx: ctx, config: ControllerConfig{Store: db}, task: task}
	worker := &controllerActor{actor: actor, turn: &turn, log: log}
	var finished *SessionEvent
	for i := range d.queue {
		event := d.queue[i]
		switch event.Kind {
		case SessionActivity:
			// The resumed worker may replay the same source frame again;
			// store-side source dedup collapses the second copy.
			for range 2 {
				if err := controller.sessionEvent(worker, event); err != nil {
					t.Fatal(err)
				}
			}
		case SessionTurnFinished:
			finished = &d.queue[i]
		}
	}
	if finished == nil || finished.Err != nil || finished.Aborted || finished.Text != "done answer" || finished.SessionID != "thread" {
		t.Fatalf("unexpected successful turn result: %+v", finished)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	// Finish the turn so the SSE stream carries a terminal run event.
	turn.Status, turn.Summary = store.TurnDone, "verified"
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.FinishActorTurn(&turn, actor) }); err != nil {
		t.Fatal(err)
	}

	// Read the authenticated SSE endpoint and collect run.progress frames
	// until the turn's terminal result arrives.
	server := httptest.NewServer(api.New(api.Options{Store: db, Token: "test-token"}))
	t.Cleanup(server.Close)
	streamCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(streamCtx, http.MethodGet, server.URL+"/api/v1/events/stream?after=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer test-token")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", response.StatusCode)
	}
	type progressPayload struct {
		Type            string `json:"type"`
		Action          string `json:"action"`
		CommandKind     string `json:"command_kind"`
		AnalysisSummary string `json:"analysis_summary"`
	}
	var progress []progressPayload
	var lastAction string
	var eventType, frameData string
	consume := func() {
		if eventType == "" {
			return
		}
		defer func() { eventType, frameData = "", "" }()
		switch eventType {
		case "run.progress":
			for _, fragment := range []string{user, password, bearer, "ghp_", "unrelated private words", "credentialTail288", oversizedMarker, "private raw", "partial public", "raw-only private", `"detail"`} {
				if strings.Contains(frameData, fragment) {
					t.Fatalf("run.progress payload contains %q", fragment)
				}
			}
			var payload progressPayload
			if err := json.Unmarshal([]byte(frameData), &payload); err != nil {
				t.Fatalf("SSE run.progress data %q: %v", frameData, err)
			}
			progress = append(progress, payload)
			lastAction = payload.Action
		case "run.finished":
			cancel() // stop the stream at the turn's terminal result
		}
	}
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			eventType = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			frameData = strings.TrimPrefix(line, "data: ")
		case line == "":
			consume()
		}
		if streamCtx.Err() != nil {
			break
		}
	}
	if err := scanner.Err(); err != nil && streamCtx.Err() == nil {
		t.Fatalf("SSE scan: %v", err)
	}

	// One stored row per source frame despite the double delivery, and a
	// public summary only from the completed reasoning/commentary items.
	wantTypes := []string{"bash", "thinking", "turn", "file_edit", "thinking", "message", "turn", "bash", "result"}
	var types []string
	for _, payload := range progress {
		types = append(types, payload.Type)
	}
	if !slices.Equal(types, wantTypes) {
		t.Fatalf("progress types = %v, want %v", types, wantTypes)
	}
	for i, payload := range progress {
		if payload.Type == "bash" {
			if payload.Action != "bash" || payload.CommandKind != "test" {
				t.Fatalf("bash progress %d = %+v, want bare bash with test kind", i, payload)
			}
		} else if payload.CommandKind != "" {
			t.Fatalf("unexpected command kind on progress %d: %+v", i, payload)
		}
	}
	if got, want := progress[2].Action, "item/reasoning/summaryTextDelta"; got != want {
		t.Fatalf("summary delta action = %q, want the preexisting turn classification %q", got, want)
	}
	if got, want := progress[3].Action, "file_edit apps/web/src/app.go"; got != want {
		t.Fatalf("file change action = %q, want %q", got, want)
	}
	if got, want := progress[1].AnalysisSummary, `Checked the remote origin configuration. API_KEY = "[REDACTED]" Continue.`; got != want {
		t.Fatalf("reasoning summary = %q, want %q", got, want)
	}
	if got, want := progress[4].AnalysisSummary, "Verifying the patch now."; got != want {
		t.Fatalf("commentary summary = %q, want %q", got, want)
	}
	for _, i := range []int{0, 2, 3, 5, 6, 7, 8} {
		if progress[i].AnalysisSummary != "" {
			t.Fatalf("progress %d published an unexpected summary: %+v", i, progress[i])
		}
	}

	// Stored copies: actor turn row and actor row keep the same sanitized
	// action as the final published payload.
	storedTurns, err := db.ActorTurns(ctx, task.ID, actor.ID)
	if err != nil || len(storedTurns) != 1 {
		t.Fatalf("actor turns: %v, %v", storedTurns, err)
	}
	storedActor, err := db.Actor(ctx, task.ID, actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedTurns[0].LastAction != lastAction || storedActor.LastAction != lastAction {
		t.Fatalf("stored copies diverge: turn=%q actor=%q published=%q",
			storedTurns[0].LastAction, storedActor.LastAction, lastAction)
	}

	// The raw NDJSON keeps every native frame verbatim.
	raw, err := os.ReadFile(turn.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{user + ":" + password, bearer, token, "private raw reasoning trace", "partial public", "raw-only private reasoning",
		"Verifying the patch now.", "credentialTail288", oversizedMarker, "done answer", "apps/web/src/app.go", "cat README.md"} {
		if !strings.Contains(string(raw), fragment) {
			t.Fatalf("raw log lost native evidence %q", fragment)
		}
	}
	if !strings.Contains(string(raw), `go test ./pkg\nunrelated private words\ncurl -sS -H 'Authorization: Bearer opaquesecretvalue456'`) ||
		strings.Contains(string(raw), "[REDACTED]") {
		t.Fatal("raw log must keep the multiline command unredacted")
	}
	if info, err := os.Stat(turn.LogPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("native trace has unexpected permissions %v (%v)", info.Mode().Perm(), err)
	}
}

// TestClaudeToolUseActionsPublishesInputActions pins the Claude action
// extraction: only tool_use command and file path fields are read from a
// complete assistant message or a content_block_start stream event, mapped
// through activityPath, with the event classes and order preserved.
// Malformed, unrelated or non-local tool inputs keep the plain event name.
func TestClaudeToolUseActionsPublishesInputActions(t *testing.T) {
	workDir := t.TempDir()
	d := NewSessionDriver("").(*stdioDriver)
	p := &claudeProtocol{sessionID: "cl-1"}
	turn := &driverTurn{done: make(chan struct{}), parse: parseState{backend: "claude", workDir: workDir}}
	d.mu.Lock()
	d.turn, d.proto, d.session = turn, p, "cl-1"
	d.mu.Unlock()

	for _, tc := range []struct {
		name       string
		line       string
		wantType   string
		wantAction string
	}{
		{
			name:       "assistant bash command",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"curl -H 'Authorization: Bearer opaque123' https://example.invalid"}}]}}`,
			wantType:   "bash",
			wantAction: "bash curl -H 'Authorization: Bearer opaque123' https://example.invalid",
		},
		{
			name:       "stream block write file path",
			line:       `{"type":"stream_event","session_id":"cl-1","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t2","name":"Write","input":{"file_path":` + fmt.Sprintf("%q", filepath.Join(workDir, "apps", "web", "src", "app.go")) + `,"content":"..."}}}}`,
			wantType:   "file_edit",
			wantAction: "file_edit apps/web/src/app.go",
		},
		{
			name:       "notebook path",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t3","name":"NotebookEdit","input":{"notebook_path":` + fmt.Sprintf("%q", filepath.Join(workDir, "notebooks", "analysis.ipynb")) + `}}]}}`,
			wantType:   "file_edit",
			wantAction: "file_edit notebooks/analysis.ipynb",
		},
		{
			name:       "legacy path field",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t4","name":"Read","input":{"path":` + fmt.Sprintf("%q", filepath.Join(workDir, "cmd", "main.go")) + `}}]}}`,
			wantType:   "file_read",
			wantAction: "file_read cmd/main.go",
		},
		{
			name:       "malformed input keeps the event name",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t5","name":"Bash","input":"broken"}]}}`,
			wantType:   "bash",
			wantAction: "assistant",
		},
		{
			name:       "other tool input keeps the event name",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t6","name":"WebSearch","input":{"query":"release notes"}}]}}`,
			wantType:   "turn",
			wantAction: "assistant",
		},
		{
			name:       "non local path keeps the event name",
			line:       `{"type":"assistant","session_id":"cl-1","message":{"role":"assistant","content":[{"type":"tool_use","id":"t7","name":"Edit","input":{"file_path":"/outside/secret"}}]}}`,
			wantType:   "file_edit",
			wantAction: "assistant",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(d.queue)
			d.onLine([]byte(tc.line))
			var entry *SessionEvent
			activities := 0
			for i := before; i < len(d.queue); i++ {
				if d.queue[i].Kind == SessionActivity {
					entry, activities = &d.queue[i], activities+1
				}
			}
			if entry == nil || activities != 1 {
				t.Fatalf("expected exactly one activity event, got %v", eventKinds(d)[before:])
			}
			if entry.Trace.Type != tc.wantType || entry.Trace.Action != tc.wantAction {
				t.Fatalf("activity = %q / %q, want %q / %q", entry.Trace.Type, entry.Trace.Action, tc.wantType, tc.wantAction)
			}
		})
	}
}
