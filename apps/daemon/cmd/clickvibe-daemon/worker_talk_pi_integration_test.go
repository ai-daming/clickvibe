package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/worker"
)

type talkFakeLead struct {
	events  chan runner.SessionEvent
	mu      sync.Mutex
	prompts []string
	id      string
}

func (d *talkFakeLead) Start(_ context.Context, cfg runner.SessionConfig) error {
	d.id = "fixture-lead-413"
	if cfg.SessionID != "" {
		d.id = cfg.SessionID
	}
	return nil
}
func (d *talkFakeLead) Send(_ context.Context, message string, _ runner.SendMode) error {
	d.mu.Lock()
	d.prompts = append(d.prompts, message)
	d.mu.Unlock()
	return nil
}
func (d *talkFakeLead) Abort(context.Context) error        { return nil }
func (d *talkFakeLead) Events() <-chan runner.SessionEvent { return d.events }
func (d *talkFakeLead) SessionID() string                  { return d.id }
func (d *talkFakeLead) ProcessInfo() (int, string)         { return 0, "" }
func (d *talkFakeLead) Close() error {
	close(d.events)
	return nil
}
func (d *talkFakeLead) finish(text string) {
	d.events <- runner.SessionEvent{Kind: runner.SessionTurnStarted, SessionID: d.id}
	d.events <- runner.SessionEvent{Kind: runner.SessionTurnFinished, Text: text, SessionID: d.id}
}

func TestWorkerTalkRealPi(t *testing.T) {
	if os.Getenv("CLICKVIBE_REAL_PI_TALK") != "1" {
		t.Skip("opt-in real Pi worker talk integration test")
	}
	if testing.Short() {
		t.Skip("builds the daemon command and runs real Pi")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "clickvibe-daemon")
	prepareDaemonFixture(t, ctx, path)

	providerDir := filepath.Join(root, "pi-agent")
	if err := os.MkdirAll(providerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	var seenDecision, seenPeer bool
	var peerTarget string
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		prompt := string(body)
		peerWorker := strings.Contains(prompt, "peer-assignment-fixture-413")
		decision := strings.Contains(prompt, "decision-fixture-413")
		peerMessage := strings.Contains(prompt, "peer-note-fixture-413")
		mu.Lock()
		if !peerWorker {
			seenDecision = seenDecision || decision
			seenPeer = seenPeer || peerMessage
		}
		target := peerTarget
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		var command string
		switch {
		case peerWorker && !peerMessage:
			command = fmt.Sprintf("cv-worker talk %s --message peer-note-fixture-413", target)
		case !peerWorker && !decision && !peerMessage:
			sentinel := filepath.Join(root, "release-sentinel")
			command = fmt.Sprintf("cv-worker talk lead --message hello-fixture-413 && i=0; while [ ! -e \"%s\" ] && [ $i -lt 300 ]; do sleep 0.1; i=$((i+1)); done; [ -e \"%s\" ]", sentinel, sentinel)
		}
		if command != "" {
			args, _ := json.Marshal(map[string]string{"command": command})
			chunk := map[string]any{"id": "chatcmpl-413", "object": "chat.completion.chunk", "created": 1,
				"model": "glm-5.3-flash", "choices": []any{map[string]any{"index": 0,
					"delta": map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
						"index": 0, "id": "call_talk_413", "type": "function",
						"function": map[string]any{"name": "bash", "arguments": string(args)}}}}}}}
			raw, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", raw)
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-413\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-413\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"done\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"chatcmpl-413\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"glm-5.3-flash\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer server.Close()
	models, _ := json.Marshal(map[string]any{"providers": map[string]any{"zai-coding-cn": map[string]any{
		"baseUrl": server.URL, "apiKey": "fixture-key",
		"models": []any{map[string]any{"id": "glm-5.3-flash"}},
	}}})
	if err := os.WriteFile(filepath.Join(providerDir, "models.json"), models, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_CODING_AGENT_DIR", providerDir)
	t.Setenv("PI_OFFLINE", "1")

	repo := config.Repo{Repo: "fixture/talk", BaseBranch: "main", MergePolicy: "manual", MaxWorkersPerTask: 2,
		MaxReviewRounds: 1, Roles: config.Roles{
			Lead:   config.Role{Backend: "codex", Model: "fixture-lead"},
			Worker: config.Role{Backend: "pi", Model: "zai-coding-cn/glm-5.3-flash"},
		}}
	leadWS := runner.Workspace{Dir: filepath.Join(root, "lead")}
	if err := os.MkdirAll(leadWS.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "daemon.sqlite"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	if _, err := db.GetOrStartCursor(ctx, repo.Repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo.Repo, now, []store.Task{{
		IssueKey: repo.Repo + "#413", Repo: repo.Repo, IssueNumber: 413,
		Title: "Talk fixture 413", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 1, []string{repo.Repo})
	if err != nil || !ok {
		t.Fatalf("claim: %v %t", err, ok)
	}
	logRoot := filepath.Join(root, "logs")
	mgr, err := worker.Listen(ctx, worker.Options{Store: db, LogRoot: logRoot, StateDir: root, Executable: path})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	lead := &talkFakeLead{events: make(chan runner.SessionEvent, 16)}
	slots := runner.NewPiTurns(2)
	ctl := runner.NewTaskController(runner.ControllerConfig{
		Store: db, Task: task, Repo: repo, Workspace: leadWS, LeadPrompt: "lead fixture",
		LeadSessionDir: filepath.Join(root, "lead-session"), LogRoot: logRoot,
		NewDriver: func(role config.Role) (runner.SessionDriver, error) {
			if role.Model == "fixture-lead" {
				return lead, nil
			}
			return runner.NewSessionDriverWithCLI(runner.CLI{PiTurns: slots, PiInferenceRetry: true}), nil
		},
		CreateWorker: func(_ context.Context, id string) (runner.Workspace, error) {
			dir := filepath.Join(root, id)
			return runner.Workspace{Dir: dir}, os.MkdirAll(dir, 0o700)
		},
	})
	env, closeTask, err := mgr.TaskEnvironment(ctx, task, leadWS, ctl)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTask()
	ctl.SetLeadEnv(env)
	go ctl.Run(ctx)

	agent := &deliveryAgent{binary: path}
	brief := filepath.Join(env["CLICKVIBE_WORKER_ROOT"], "talk.md")
	if err := os.WriteFile(brief, []byte("talk fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	var spawned runner.WorkerStatus
	if err := agent.workerCLI(ctx, runner.AgentRequest{WorkDir: leadWS.Dir, Env: env}, false, &spawned,
		"spawn", "--label", "talk", "--task-file", brief, "--files", "a.txt"); err != nil {
		t.Fatal(err)
	}
	lead.finish("Workers dispatched")

	waitPrompt := func(want string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			lead.mu.Lock()
			found := false
			for _, p := range lead.prompts {
				if strings.Contains(p, want) {
					found = true
				}
			}
			lead.mu.Unlock()
			if found {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("lead never saw %q", want)
	}
	waitPrompt("hello-fixture-413")

	mu.Lock()
	peerTarget = spawned.WorkerID
	mu.Unlock()
	peerBrief := filepath.Join(env["CLICKVIBE_WORKER_ROOT"], "peer.md")
	if err := os.WriteFile(peerBrief, []byte("peer-assignment-fixture-413"), 0o600); err != nil {
		t.Fatal(err)
	}
	var peer runner.WorkerStatus
	if err := agent.workerCLI(ctx, runner.AgentRequest{WorkDir: leadWS.Dir, Env: env}, false, &peer,
		"spawn", "--label", "peer", "--task-file", peerBrief, "--files", "b.txt"); err != nil {
		t.Fatal(err)
	}
	var talked json.RawMessage
	if err := agent.workerCLI(ctx, runner.AgentRequest{WorkDir: leadWS.Dir, Env: env}, false, &talked,
		"talk", spawned.WorkerID, "--message", "decision-fixture-413"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	var decisionDelivered, peerDelivered bool
	for time.Now().Before(deadline) && (!decisionDelivered || !peerDelivered) {
		messages, err := db.ListActorMessages(ctx, task.ID, 20)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range messages {
			if m.Kind != store.MailboxTalk || m.ToActorID != spawned.WorkerID || m.DeliveredAt.IsZero() {
				continue
			}
			decisionDelivered = decisionDelivered || m.FromActorID == store.LeadActorID(task.ID) &&
				strings.Contains(string(m.Payload), "decision-fixture-413")
			peerDelivered = peerDelivered || m.FromActorID == peer.WorkerID &&
				strings.Contains(string(m.Payload), "peer-note-fixture-413")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !decisionDelivered || !peerDelivered {
		t.Fatalf("missing Worker mailbox delivery: Lead reply=%t, peer talk=%t", decisionDelivered, peerDelivered)
	}
	if err := os.WriteFile(filepath.Join(root, "release-sentinel"), []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := seenDecision && seenPeer
		mu.Unlock()
		if got {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	gotDecision, gotPeer := seenDecision, seenPeer
	mu.Unlock()
	if !gotDecision || !gotPeer {
		t.Fatalf("the running Pi Worker did not see both messages: Lead reply=%t, peer talk=%t", gotDecision, gotPeer)
	}
	turns, err := db.ActorTurns(ctx, task.ID, spawned.WorkerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("worker turns = %d, want 1", len(turns))
	}
}
