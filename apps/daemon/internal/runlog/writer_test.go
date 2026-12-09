package runlog

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"mvdan.cc/sh/v3/syntax"
)

func newTestStore(t *testing.T) (*store.Store, store.Task) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	const repo = "ai-daming/clickvibe"
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{
		{IssueKey: repo + "#42", Repo: repo, IssueNumber: 42, State: store.Queued, CreatedAt: now},
	}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("seed task: tasks=%v err=%v", tasks, err)
	}
	return db, tasks[0]
}

func TestNormalizeEntry(t *testing.T) {
	e := normalize(Entry{Type: " stdout ", Detail: map[string]string{"line": "hi"}})
	if e.Type != "stdout" {
		t.Fatalf("type = %q", e.Type)
	}
	if e.TS.IsZero() {
		t.Fatal("expected TS default")
	}
	blank := normalize(Entry{TS: time.Unix(1, 0).UTC()})
	if blank.Type != "message" {
		t.Fatalf("blank type = %q", blank.Type)
	}
	if !blank.TS.Equal(time.Unix(1, 0).UTC()) {
		t.Fatal("existing TS should be preserved (UTC)")
	}
}

func TestRunLifecycleConsistency(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "lead"}, "#42 fix the race")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if run.ID == 0 || run.LogPath == "" {
		t.Fatal("run not indexed")
	}
	if run.PromptPath == "" {
		t.Fatal("prompt path not recorded")
	}
	for _, p := range []string{run.LogPath, run.PromptPath} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatalf("run file %q must be private: %v", p, err)
		}
	}
	if err := w.Trace(ctx, Entry{Type: "stdout", Detail: "hello", TokensIn: 10, TokensOut: 2}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	fin := run
	fin.Status = "succeeded"
	fin.Summary = "done"
	fin.TokensIn, fin.TokensOut = 10, 2
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	if err := w.Trace(ctx, Entry{Type: "stdout"}); err == nil {
		t.Fatal("trace after finish should fail")
	}
	// Raw entries on disk survive.
	page, err := Read(root, run, 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("entries = %d", len(page.Entries))
	}
	// Lifecycle + trace events recorded in the store.
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, event := range events {
		if event.RunID != nil && *event.RunID == run.ID {
			got = append(got, event.Type)
		}
	}
	if len(got) != 3 || got[0] != "run.started" || got[1] != "run.progress" || got[2] != "run.finished" {
		t.Fatalf("unexpected run event order: %v", got)
	}
}

// TestLegacyRunProgressOmitsActorMetadata pins the legacy contract: progress
// events of runs without an actor identity never carry actor_id or attempt
// (the legacy attempt encodes review rounds, not actor turns), while the
// legacy lifecycle events keep projecting their existing attempt untouched.
func TestLegacyRunProgressOmitsActorMetadata(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if run.ActorID != "" || run.Attempt != 1 {
		t.Fatalf("legacy run identity: %+v", run)
	}
	// SourceSeq exercises the deduplicated sequenced progress path.
	if err := w.Trace(ctx, Entry{Type: "stdout", Action: "legacy", TokensIn: 3, TokensOut: 1, SourceSeq: 6, SourceIndex: 1}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	fin := run
	fin.Status = "succeeded"
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	progress := 0
	for _, event := range events {
		if event.RunID == nil || *event.RunID != run.ID {
			continue
		}
		var payload map[string]any
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["actor_id"]; ok {
			t.Fatalf("legacy %s carries actor_id: %s", event.Type, event.Payload)
		}
		switch event.Type {
		case "run.progress":
			progress++
			if _, ok := payload["attempt"]; ok {
				t.Fatalf("legacy progress carries attempt: %s", event.Payload)
			}
		case "run.started", "run.finished":
			// The legacy lifecycle attempt contract stays unchanged.
			if attempt, ok := payload["attempt"].(float64); !ok || attempt < 1 {
				t.Fatalf("legacy %s lost attempt: %s", event.Type, event.Payload)
			}
		}
	}
	if progress != 1 {
		t.Fatalf("legacy progress events = %d, want 1", progress)
	}
}

func TestTraceEventFailureKeepsFileOpen(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "worker"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	// A cancelled context must not corrupt the file; resource still closable.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_ = w.Trace(cctx, Entry{Type: "stderr", Detail: "boom"})
	fin := run
	fin.Status = "failed"
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish despite trace failure: %v", err)
	}
	page, err := Read(root, run, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 2 {
		t.Fatalf("raw line should persist, got %d", len(page.Entries))
	}
}

func TestActorTurnSharesPublicLogReaderAndRunEvents(t *testing.T) {
	ctx := t.Context()
	db, task := newTestStore(t)
	root := t.TempDir()
	actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "pi"}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	var log *ActorLog
	defer func() { _ = log.Close() }()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(created *store.ActorTurn) error {
			var err error
			log, err = PrepareActorLog(root, task, actor, created, "fix the race")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := log.Trace(ctx, db, Entry{Type: "thinking", TokensIn: 10, Action: "check package",
		AnalysisSummary: "Compare   installed versions", Detail: map[string]string{"private": "native reasoning"}}); err != nil {
		t.Fatal(err)
	}
	command := "bash rg -n '" + strings.Repeat("component|", 30) + "AppShell' src/"
	if err := log.Trace(ctx, db, Entry{Type: "bash", Action: command}); err != nil {
		t.Fatal(err)
	}
	turn.Status, turn.Summary = store.TurnDone, "verified"
	if err := log.Finish(turn, "session", nil); err != nil {
		t.Fatal(err)
	}
	actor.SessionID = "session"
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.FinishActorTurn(&turn, actor) }); err != nil {
		t.Fatal(err)
	}
	run, err := db.Run(ctx, task.ID, turn.ID)
	if err != nil || run.Status != "done" || run.TokensIn != 10 || run.ActorID != actor.ID {
		t.Fatalf("projected run: %+v, %v", run, err)
	}
	page, err := Read(root, run, 0, 10)
	if err != nil || len(page.Entries) != 3 || !strings.Contains(string(page.Entries[0]), "native reasoning") {
		t.Fatalf("raw log: %d entries, %v", len(page.Entries), err)
	}
	if prompt, err := Prompt(root, run); err != nil || string(prompt) != "fix the race" {
		t.Fatalf("prompt log: %q, %v", prompt, err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, event := range events {
		if event.RunID != nil && *event.RunID == turn.ID {
			got = append(got, event.Type)
			if event.Type == "run.progress" {
				var progress struct {
					Type            string    `json:"type"`
					Action          string    `json:"action"`
					AnalysisSummary string    `json:"analysis_summary"`
					TS              time.Time `json:"ts"`
				}
				if err := json.Unmarshal(event.Payload, &progress); err != nil || progress.TS.IsZero() {
					t.Fatalf("unexpected SSE payload: %s (%v)", event.Payload, err)
				}
				switch progress.Type {
				case "thinking":
					if progress.AnalysisSummary != "Compare installed versions" || strings.Contains(string(event.Payload), "native reasoning") {
						t.Fatalf("unexpected SSE analysis payload: %s", event.Payload)
					}
				case "bash":
					if progress.Action != command {
						t.Fatalf("SSE lost command arguments: %q", progress.Action)
					}
				default:
					t.Fatalf("unexpected progress type: %q", progress.Type)
				}
			}
		}
	}
	if len(got) != 4 || got[0] != "run.started" || got[1] != "run.progress" || got[2] != "run.progress" || got[3] != "run.finished" {
		t.Fatalf("unexpected actor event order: %v", got)
	}
}

// TestTraceRedactsPublicActionsAndSummaries pins the publication boundary:
// the action and analysis summary that ride the SSE run.progress payload and
// the stored last_action copies are credential-redacted BEFORE folding or
// clipping, while the raw NDJSON keeps the native evidence.
func TestTraceRedactsPublicActionsAndSummaries(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "worker"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	const user, password = "deploy-bot", "s3cret-Password42"
	const host = "example.invalid"
	clone := "git clone https://" + user + ":" + password + "@" + host + "/repo.git"
	bashAction := "bash " + clone
	// A non-bash action is clipped at 256 runes; place the credential so the
	// boundary falls inside the password while the redacted form still fits
	// its marker. The padding is separated by a space so the URL is matched
	// as a standalone word.
	messageAction := strings.Repeat("y", 236) + " https://" + user + ":" + password + "@" + host
	if err := w.Trace(ctx, Entry{Type: "message", Action: messageAction,
		Detail: map[string]string{"raw": messageAction}}); err != nil {
		t.Fatalf("trace message: %v", err)
	}
	// The public summary folds whitespace and clips at 160 runes; the
	// credential is redacted before that fold.
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	if err := w.Trace(ctx, Entry{Type: "thinking", Action: "reasoning",
		AnalysisSummary: "Deploy\vBearer\n" + token + "\x00\u2028then " + strings.Repeat("context ", 40),
		Detail:          map[string]string{"native": "private reasoning " + token}}); err != nil {
		t.Fatalf("trace thinking: %v", err)
	}
	// Folded file targets must stay local workspace-relative paths; the
	// native target still lands in the raw log detail.
	if err := w.Trace(ctx, Entry{Type: "file_edit", Action: "file_edit ../../outside/secret.txt",
		Detail: map[string]string{"path": "../../outside/secret.txt"}}); err != nil {
		t.Fatalf("trace escaping file_edit: %v", err)
	}
	if err := w.Trace(ctx, Entry{Type: "file_edit", Action: "file_edit apps/web/src/app.go",
		Detail: map[string]string{"path": "apps/web/src/app.go"}}); err != nil {
		t.Fatalf("trace local file_edit: %v", err)
	}
	// Traced last so the stored run row keeps the bash action in last_action.
	if err := w.Trace(ctx, Entry{Type: "bash", Action: bashAction,
		Detail: map[string]string{"command": clone}}); err != nil {
		t.Fatalf("trace bash: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var bashPayload, messagePayload, summaryPayload string
	var fileActions []string
	for _, event := range events {
		if event.Type != "run.progress" || event.RunID == nil || *event.RunID != run.ID {
			continue
		}
		var payload struct {
			Type            string `json:"type"`
			Action          string `json:"action"`
			AnalysisSummary string `json:"analysis_summary"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatalf("SSE payload %s: %v", event.Payload, err)
		}
		for _, fragment := range []string{user, password, "ghp_"} {
			if strings.Contains(string(event.Payload), fragment) {
				t.Fatalf("SSE payload leaks %q: %s", fragment, event.Payload)
			}
		}
		switch payload.Type {
		case "bash":
			bashPayload = payload.Action
			if want := "bash git clone https://[REDACTED]@" + host + "/repo.git"; bashPayload != want {
				t.Fatalf("bash action = %q, want %q", bashPayload, want)
			}
		case "file_edit":
			fileActions = append(fileActions, payload.Action)
		case "message":
			messagePayload = payload.Action
			// A clip-then-redact order would show the user name (and part
			// of the password) at this boundary; the redacted form survives.
			if !strings.Contains(messagePayload, "https://[REDACTED]@") {
				t.Fatalf("message action lost the redacted credential span: %q", messagePayload)
			}
			if runes := []rune(messagePayload); len(runes) > 256 {
				t.Fatalf("message action exceeded 256 runes: %d", len(runes))
			}
		case "thinking":
			summaryPayload = payload.AnalysisSummary
			if !strings.HasPrefix(summaryPayload, "Deploy Bearer [REDACTED] then ") {
				t.Fatalf("summary lost the redacted credential span: %q", summaryPayload)
			}
			if !strings.HasSuffix(summaryPayload, "…") || len([]rune(summaryPayload)) != 160 {
				t.Fatalf("summary was not folded and clipped to 160: %q", summaryPayload)
			}
		default:
			t.Fatalf("unexpected progress type %q", payload.Type)
		}
	}
	if bashPayload == "" || messagePayload == "" || summaryPayload == "" {
		t.Fatalf("missing progress payloads: bash=%q message=%q summary=%q", bashPayload, messagePayload, summaryPayload)
	}
	// A folded escaping file target is dropped; a local one is preserved.
	if !slices.Equal(fileActions, []string{"file_edit", "file_edit apps/web/src/app.go"}) {
		t.Fatalf("file_edit actions = %v", fileActions)
	}
	// The same sanitized action is stored on the legacy run row.
	stored, err := db.Run(ctx, task.ID, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastAction != bashPayload {
		t.Fatalf("stored last_action %q differs from the published action %q", stored.LastAction, bashPayload)
	}
	// Raw NDJSON keeps the native evidence: credentials, private reasoning,
	// and the raw escaping file target.
	page, err := Read(root, run, 0, 100)
	if err != nil || len(page.Entries) != 5 {
		t.Fatalf("raw entries = %d, %v", len(page.Entries), err)
	}
	rawLog := strings.Builder{}
	for _, entry := range page.Entries {
		rawLog.Write(entry)
		rawLog.WriteByte('\n')
	}
	raw := rawLog.String()
	for _, fragment := range []string{user + ":" + password, "private reasoning " + token, "../../outside/secret.txt"} {
		if !strings.Contains(raw, fragment) {
			t.Fatalf("raw log lost native evidence %q", fragment)
		}
	}
	if strings.Contains(raw, "[REDACTED]") {
		t.Fatal("raw log must keep native evidence unredacted")
	}
}

func TestPublicBashActionKeepsStatementBoundaries(t *testing.T) {
	const command = "bash go test ./pkg"
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ123456"
	longTarget := command + strings.Repeat("x", 1024-len(command))
	for _, tc := range []struct{ name, action, want string }{
		{"single line", command, command},
		{"quoted spaces", `bash rg 'two  spaces' ./pkg`, `bash rg 'two  spaces' ./pkg`},
		{"statement after newline", command + "\nunrelated private words", "bash"},
		{"compound after old cut", longTarget + "; unrelated private words", "bash"},
		{"unclosed quote after old cut", longTarget + " 'private words", "bash"},
		{"credential across old cut", longTarget[:1018] + " " + token, "bash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := publicAction(Entry{Type: "bash", Action: tc.action}); got != tc.want {
				t.Fatalf("public bash action = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestActorTraceStoresSameSanitizedAction pins the actor path: the SSE
// payload action, the actor turn row and the actor row all store the same
// sanitized action string.
func TestActorTraceStoresSameSanitizedAction(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()
	actor := store.Actor{ID: store.LeadActorID(task.ID), TaskID: task.ID, Role: "lead", Backend: "codex"}
	turn := store.ActorTurn{TaskID: task.ID, ActorID: actor.ID, TriggerKind: "initial"}
	var log *ActorLog
	defer func() { _ = log.Close() }()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
		return tx.StartActorTurn(&turn, func(created *store.ActorTurn) error {
			var err error
			log, err = PrepareActorLog(root, task, actor, created, "deploy")
			return err
		})
	}); err != nil {
		t.Fatal(err)
	}
	command := "git push https://deploy-bot:s3cret-Password42@example.invalid/repo.git"
	if err := log.Trace(ctx, db, Entry{Type: "bash", Action: "bash " + command}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	events, _, _, err := db.Events(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	published := ""
	for _, event := range events {
		if event.Type != "run.progress" || event.RunID == nil || *event.RunID != turn.ID {
			continue
		}
		var payload struct {
			Action string `json:"action"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(payload.Action, "deploy-bot") || strings.Contains(payload.Action, "s3cret-Password42") {
			t.Fatalf("published action leaked credentials: %q", payload.Action)
		}
		if !strings.Contains(payload.Action, "git push https://[REDACTED]@") {
			t.Fatalf("published action lost the redacted span: %q", payload.Action)
		}
		published = payload.Action
	}
	if published == "" {
		t.Fatal("run.progress event missing")
	}
	storedTurn, err := db.ActorTurns(ctx, task.ID, actor.ID)
	if err != nil || len(storedTurn) != 1 {
		t.Fatalf("actor turns: %v, %v", storedTurn, err)
	}
	storedActor, err := db.Actor(ctx, task.ID, actor.ID)
	if err != nil {
		t.Fatal(err)
	}
	if storedTurn[0].LastAction != published || storedActor.LastAction != published {
		t.Fatalf("stored copies diverge: turn=%q actor=%q published=%q",
			storedTurn[0].LastAction, storedActor.LastAction, published)
	}
}

func TestReopenAppendsToTheSameRunFile(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if err := w.Trace(ctx, Entry{Type: "stdout", Detail: "before"}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	// Hot detach: close without finishing the run row.
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Reopen computes the same issue-scoped path Open created.
	reopened, err := Reopen(ctx, db, root, run)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if reopened.Run.ID != run.ID || reopened.Run.LogPath != run.LogPath {
		t.Fatalf("reopened run = %+v, want the same run", reopened.Run)
	}
	if err := reopened.Trace(ctx, Entry{Type: "stdout", Detail: "after", SourceSeq: 9, SourceIndex: 3}); err != nil {
		t.Fatalf("trace after reopen: %v", err)
	}
	fin := reopened.Run
	fin.Status = "done"
	if err := reopened.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
	page, err := Read(root, run, 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(page.Entries) != 3 {
		t.Fatalf("entries = %d, want append without truncation", len(page.Entries))
	}
}

func TestReopenRejectsUnsafeOrMovedLogs(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "reviewer"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// A finished run must not be reopened for appending.
	fin := run
	fin.Status = "done"
	if err := db.FinishRun(ctx, fin); err != nil {
		t.Fatal(err)
	}
	if _, err := Reopen(ctx, db, root, run); err == nil {
		t.Fatal("reopen of a finished run must fail closed")
	}
	if _, err := Reopen(ctx, db, root, fin); err == nil {
		t.Fatal("reopen of a finished run must fail closed")
	}
	// Reopen must never create a missing file.
	if err := os.Remove(run.LogPath); err != nil {
		t.Fatal(err)
	}
	if _, err := Reopen(ctx, db, root, fin); err == nil {
		t.Fatal("reopen must not create a missing log")
	}
}

func TestLiteralShellOperandQuoteRemoval(t *testing.T) {
	const wrapper = `bash -c 'go test '"\"\$TARGET\q\\\\\""\*'` + "\ntrue'"
	const want = "go test \"$TARGET\\q\\\\\"*\ntrue"
	file, err := syntax.NewParser().Parse(strings.NewReader(wrapper), "")
	if err != nil {
		t.Fatal(err)
	}
	call := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if got := literalShellOperand(call.Args[1:]); got != want {
		t.Fatalf("operand = %q, want %q", got, want)
	}
}

func TestProgressPublishesOnlyLiteralCommandKinds(t *testing.T) {
	const filteredGoTest = "go test ./pkg -run 'TestSmoke|TestUnit'\ngo test ./other"
	const quotedGitCheck = "git --no-pager diff -- 'private path'\ngit status --short"
	for _, tc := range []struct {
		name, script, kind string
		detailed           bool
	}{
		{name: "direct multiline test", script: "go test ./pkg\ngo test ./other", kind: "test"},
		{name: "direct oversized test", script: "go test ./pkg -run " + strings.Repeat("private", 190), kind: "test"},
		{name: "workspace directory build", script: "pnpm --dir apps/web-console build\npnpm --dir apps/web-console test", kind: "build"},
		{name: "workspace prefix and run", script: "npm --prefix apps/web-console run test\ntrue", kind: "test"},
		{name: "workspace inline directory and run", script: "pnpm --dir=apps/web-console run build\ntrue", kind: "build"},
		{name: "workspace inline prefix", script: "npm --prefix=apps/web-console ci\ntrue", kind: "install"},
		{name: "workspace value is not a subcommand", script: "pnpm --dir build run test\ntrue", kind: "test"},
		{name: "Codex shell", script: "/bin/bash -lc 'go test ./pkg\ngo test ./other'", kind: "test"},
		{name: "Codex shell with double-quoted apostrophes", script: "/bin/bash -lc '" + strings.ReplaceAll(filteredGoTest, "'", `'"'"'`) + "'", kind: "test"},
		{name: "multiline Git with escaped apostrophes", script: "/bin/bash -lc '" + strings.ReplaceAll(quotedGitCheck, "'", `'\''`) + "'", kind: "git"},
		{name: "mixed quotes and unquoted escapes", script: "bash -c 'g'\"o t\"e\\st\\ ./pkg'\ngit status --short'", kind: "test"},
		{name: "escaped unquoted metacharacter", script: "bash -c 'go test ./pkg'\\*'\ntrue'", kind: "test"},
		{name: "double-quoted line continuation", script: "bash -c \"go te\\\nst ./pkg\ntrue\"", kind: "test"},
		{name: "escaped dollar and quotes are inner script data", script: "bash -c \"go test ./pkg \\\"\\$TARGET\\\"\ntrue\"", kind: "test"},
		{name: "plain shell", script: "sh -c 'pnpm --dir apps/web-console build\ntrue'", kind: "build"},
		{name: "double quoted shell", script: "/usr/bin/zsh -cl \"go test ./pkg\ntrue\"", kind: "test"},
		{name: "split login flags", script: "bash -l -c 'go test ./pkg\ntrue'", kind: "test"},
		{name: "explicit login option", script: "bash --login -c 'go test ./pkg\ntrue'", kind: "test"},
		{name: "oversized shell", script: "bash -c 'pnpm --dir=apps/web-console build " + strings.Repeat("private", 190) + "'", kind: "build"},
		{name: "build before pipeline", script: "go\tbuild ./cmd | head\n", kind: "build"},
		{name: "install kind", script: "pnpm install\n", kind: "install"},
		{name: "git kind", script: "git --no-pager diff\n", kind: "git"},
		{name: "quoted argument is ignored", script: "go test \"private argument\"\necho details", kind: "test"},
		{name: "safe single line build", script: "pnpm --dir apps/web-console build", detailed: true},
		{name: "safe single line install", script: "go install example.invalid/tool@latest", detailed: true},
		{name: "quoted payload", script: "printf 'go test ./pkg\n'"},
		{name: "quoted subcommand", script: "go \"test\"\necho details"},
		{name: "dynamic subcommand", script: "go test${suffix}\necho details"},
		{name: "newline token boundary", script: "go\ntest ./pkg"},
		{name: "Unicode token boundary", script: "go\u00a0test ./pkg\n"},
		{name: "heredoc payload", script: "cat <<EOF\ngo test ./pkg\nEOF"},
		{name: "leading assignment", script: "TOKEN=private\ngo test ./pkg"},
		{name: "leading comment", script: "# go test ./pkg\ngo test ./pkg"},
		{name: "later unrelated statement", script: "echo private\ngo test ./pkg"},
		{name: "later unrelated pipeline stage", script: "echo private | go test ./pkg\n"},
		{name: "shell command substitution", script: "printf \"$(go test ./pkg\n)\""},
		{name: "shell script path", script: "bash ./private.sh\ngo test ./pkg"},
		{name: "wrapper with dynamic code", script: "bash -c \"go test $TARGET\ntrue\""},
		{name: "wrapper with concatenated parameter", script: "bash -c 'go test ./pkg\ntrue'${TARGET}"},
		{name: "wrapper with concatenated quoted parameter", script: "bash -c 'go test ./pkg\ntrue'\"$TARGET\""},
		{name: "wrapper with concatenated command substitution", script: "bash -c 'go test ./pkg\ntrue'\"$(printf private)\""},
		{name: "wrapper with concatenated backtick substitution", script: "bash -c 'go test ./pkg\ntrue'`printf private`"},
		{name: "wrapper with concatenated arithmetic", script: "bash -c 'go test ./pkg\ntrue'$((1 + 2))"},
		{name: "wrapper with concatenated process substitution", script: "bash -c 'go test ./pkg\ntrue'<(printf private)"},
		{name: "wrapper with dollar single quotes", script: "bash -c 'go test ./pkg\ntrue'$'private'"},
		{name: "wrapper with dollar double quotes", script: "bash -c 'go test ./pkg\ntrue'$\"private\""},
		{name: "wrapper with unquoted glob", script: "bash -c 'go test ./pkg\ntrue'*"},
		{name: "wrapper with unquoted brace expansion", script: "bash -c 'go test ./pkg\ntrue'{private,other}"},
		{name: "wrapper with unquoted tilde", script: "bash -c ~'/go test ./pkg\ntrue'"},
		{name: "wrapper with parameter across line continuation", script: "bash -c \"go test $\\\nTARGET\ntrue\""},
		{name: "wrapper with carriage return in subcommand", script: "bash -c 'go test\r\ntrue'"},
		{name: "wrapper with dynamic binary", script: "$SHELL -c 'go test ./pkg\ntrue'"},
		{name: "wrapper with unknown binary", script: "/tmp/bash -c 'go test ./pkg\ntrue'"},
		{name: "wrapper with extra arg", script: "bash -c 'go test ./pkg\ntrue' private"},
		{name: "wrapper with redirected payload", script: "bash -c 'go test ./pkg\ntrue' < private"},
		{name: "malformed outer wrapper", script: "bash -c 'go test ./pkg\ntrue"},
		{name: "malformed inner script", script: "bash -c 'go test ./pkg\necho \"private'"},
		{name: "nested wrapper", script: "bash -c 'bash -c \"go test ./pkg\ntrue\"'"},
		{name: "shell syntax as data in a literal part", script: "bash -c 'printf \"%s\" '\"'go test ./pkg'\"'\ngo test ./other'"},
		{name: "unrelated shell payload", script: "bash -c 'echo private\ngo test ./pkg'"},
		{name: "package option consumes the sole match", script: "pnpm --dir build\ntrue"},
		{name: "package option is dynamic", script: "pnpm --dir=$WORKSPACE build\ntrue"},
		{name: "package option has no value", script: "pnpm --dir= build\ntrue"},
		{name: "package option ends before subcommand", script: "pnpm -- build\ntrue"},
		{name: "oversized beyond parser bound", script: "go test ./pkg " + strings.Repeat("private", 10000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db, task := newTestStore(t)
			writer, err := Open(ctx, db, t.TempDir(), task, store.Run{TaskID: task.ID, Role: "worker"}, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = writer.Close() })
			action := "bash " + tc.script
			if err := writer.Trace(ctx, Entry{Type: "bash", Action: action}); err != nil {
				t.Fatal(err)
			}
			events, _, _, err := db.Events(ctx, 0)
			if err != nil {
				t.Fatal(err)
			}
			wantAction := "bash"
			if tc.detailed {
				wantAction = action
			}
			var count int
			for _, event := range events {
				if event.Type != "run.progress" {
					continue
				}
				count++
				var payload map[string]any
				if err := json.Unmarshal(event.Payload, &payload); err != nil {
					t.Fatal(err)
				}
				if payload["type"] != "bash" || payload["action"] != wantAction {
					t.Fatalf("action/type = %q/%q, want %q/bash", payload["action"], payload["type"], wantAction)
				}
				if got, present := payload["command_kind"]; (tc.kind == "" && present) || (tc.kind != "" && got != tc.kind) {
					t.Fatalf("command_kind = %v (present=%t), want %q, omitted when empty", got, present, tc.kind)
				}
				if !tc.detailed {
					for _, forbidden := range []string{"private", "./pkg", "./other", "apps/web-console", "TestSmoke", "TestUnit", "--no-pager", "--short"} {
						if strings.Contains(string(event.Payload), forbidden) {
							t.Fatalf("suppressed run.progress contains %q: %s", forbidden, event.Payload)
						}
					}
				}
			}
			if count != 1 {
				t.Fatalf("published %d run.progress events, want 1", count)
			}
		})
	}
}

func TestCodexStreamDeltasWrittenPersistedAndReplayed(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "lead"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	run := w.Run
	base := time.Now().UTC()
	rawLines := func() int {
		page, err := Read(root, run, 0, 1000)
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Entries)
	}
	published := func() int {
		events, _, _, err := db.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, event := range events {
			if event.Type == "run.progress" && event.RunID != nil && *event.RunID == run.ID {
				count++
			}
		}
		return count
	}

	// Normal semantic activity right before the first delta must not
	// suppress it: stream deltas carry their own cadence.
	if err := w.Trace(ctx, Entry{TS: base, Type: "stdout"}); err != nil {
		t.Fatalf("semantic trace: %v", err)
	}
	if err := w.Trace(ctx, Entry{TS: base.Add(10 * time.Millisecond), Type: "message", Action: "item/agentMessage/delta"}); err != nil {
		t.Fatalf("first delta: %v", err)
	}
	if got := rawLines(); got != 2 {
		t.Fatalf("raw lines = %d, want 2 (semantic + first delta)", got)
	}
	if got := published(); got != 2 {
		t.Fatalf("published events = %d, want 2", got)
	}

	// Every Codex delta action is written raw and persisted exactly like
	// the throttled legacy set. Frame sequences are monotonically increasing.
	for i, action := range []string{
		"item/agentMessage/delta",
		"item/reasoning/summaryTextDelta",
		"item/commandExecution/outputDelta",
		"item/fileChange/outputDelta",
	} {
		entry := Entry{TS: base.Add(time.Duration(300*(i+1)) * time.Millisecond), Type: "message", Action: action, SourceSeq: uint64(i + 1)}
		if err := w.Trace(ctx, entry); err != nil {
			t.Fatalf("trace %s: %v", action, err)
		}
	}
	if got := rawLines(); got != 6 {
		t.Fatalf("raw lines = %d, want 6", got)
	}
	if got := published(); got != 6 {
		t.Fatalf("published events = %d, want 6", got)
	}

	// Same-cadence repeats within 250ms of the last stream boundary (1200ms)
	// are throttled for progress but the raw write always happens.
	if err := w.Trace(ctx, Entry{TS: base.Add(1230 * time.Millisecond), Type: "message", Action: "item/agentMessage/delta"}); err != nil {
		t.Fatalf("throttled delta: %v", err)
	}
	if got := rawLines(); got != 7 {
		t.Fatalf("raw lines after throttled delta = %d, want 7", got)
	}
	if got := published(); got != 6 {
		t.Fatalf("throttled delta must not publish, events = %d", got)
	}

	// Usage growth over the cached cumulative maxima lifts suppression.
	if err := w.Trace(ctx, Entry{TS: base.Add(1300 * time.Millisecond), Type: "message", Action: "item/agentMessage/delta", TokensOut: 5}); err != nil {
		t.Fatalf("usage delta: %v", err)
	}
	if got := published(); got != 7 {
		t.Fatalf("usage-growing delta must publish, events = %d", got)
	}

	// Replay of an already recorded frame never rewrites the raw line; the
	// store cursor is already past it, so no duplicate progress is published.
	if err := w.Trace(ctx, Entry{TS: base.Add(1310 * time.Millisecond), Type: "message", Action: "item/agentMessage/delta", SourceSeq: 1}); err != nil {
		t.Fatalf("replayed frame: %v", err)
	}
	if got := rawLines(); got != 8 {
		t.Fatalf("replay must not append raw lines, got %d", got)
	}
	if got := published(); got != 7 {
		t.Fatalf("replay must not republish a checkpoint the cursor already has, events = %d", got)
	}

	// Cancellation between the raw append and the SQLite write: the next new
	// framed event lands in the raw log but the progress row stays unchanged.
	const canceledSeq = 9
	canceled := Entry{TS: base.Add(1320 * time.Millisecond), Type: "message", Action: "item/commandExecution/outputDelta", SourceSeq: canceledSeq}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := w.Trace(cctx, canceled); err != nil {
		t.Fatalf("canceled trace must succeed after raw append: %v", err)
	}
	if got := rawLines(); got != 9 {
		t.Fatalf("canceled frame must append raw line, got %d", got)
	}
	before := published()
	if before != 7 {
		t.Fatalf("canceled frame must not publish, events = %d", before)
	}

	// Replaying that exact frame with an active context publishes once; a
	// second replay publishes again not (the store cursor is already past it)
	// and the raw log stays untouched both times.
	if err := w.Trace(ctx, canceled); err != nil {
		t.Fatalf("first replay: %v", err)
	}
	if got := rawLines(); got != 9 {
		t.Fatalf("first replay must not append raw lines, got %d", got)
	}
	if got := published(); got != before+1 {
		t.Fatalf("first replay must publish once, events = %d", got)
	}
	if err := w.Trace(ctx, canceled); err != nil {
		t.Fatalf("second replay: %v", err)
	}
	if got := rawLines(); got != 9 {
		t.Fatalf("second replay must not append raw lines, got %d", got)
	}
	if got := published(); got != before+1 {
		t.Fatalf("second replay must not publish again, events = %d", got)
	}

	fin := run
	fin.Status = "done"
	if err := w.Finish(ctx, fin); err != nil {
		t.Fatalf("finish: %v", err)
	}
}

func TestTraceObserverTimesRawAndProgressWrites(t *testing.T) {
	ctx := context.Background()
	db, task := newTestStore(t)
	root := t.TempDir()

	w, err := Open(ctx, db, root, task, store.Run{TaskID: task.ID, Role: "lead"}, "")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = w.Close() }()

	baseCtx := ctx
	var timings []TraceTiming
	ctx = WithTraceObserver(ctx, func(timing TraceTiming) {
		// The observer must run after the writer's lock is released.
		if w.mu.TryLock() {
			w.mu.Unlock()
		} else {
			t.Error("observer invoked while writer mutex is held")
		}
		timings = append(timings, timing)
	})
	base := time.Now().UTC()
	if err := w.Trace(ctx, Entry{TS: base, Type: "stdout"}); err != nil {
		t.Fatalf("trace: %v", err)
	}
	if len(timings) != 1 {
		t.Fatalf("observer calls = %d, want 1", len(timings))
	}
	timing := timings[0]
	if !timing.RawWriteAttempted || !timing.ProgressWriteAttempted {
		t.Fatalf("attempted flags = %+v, want both true", timing)
	}
	if timing.RawWrite < 0 || timing.ProgressWrite < 0 {
		t.Fatalf("negative durations: %+v", timing)
	}
	// Without an observer nothing is measured or emitted.
	timings = nil
	ctx = baseCtx
	if err := w.Trace(ctx, Entry{TS: base.Add(time.Millisecond), Type: "stdout"}); err != nil {
		t.Fatalf("second trace: %v", err)
	}
	if len(timings) != 0 {
		t.Fatalf("observer must be absent without WithTraceObserver, got %d", len(timings))
	}
}
