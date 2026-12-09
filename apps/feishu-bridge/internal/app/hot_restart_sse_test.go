package app

// Hot-restart test for the real Feishu Bridge process stream path: two
// consecutive app.Run lifetimes share one named SQLite database and one
// fake daemon. The first run consumes an accepted frame and waits until the
// durable cursor is committed before cancellation; a relevant transition is
// published only while the process is disconnected; the fresh run must
// resume with exactly the prior cursor via Last-Event-ID, without a second
// snapshot, and durably apply the missed frame.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// hotDaemonFake is a minimal daemon stand-in for the hot-restart path. It
// records snapshot requests and per-connection Last-Event-ID headers and
// forwards frames pushed by the test over the SSE channel until the request
// context ends.
type hotDaemonFake struct {
	mu         sync.Mutex
	snapshots  int
	lastResume string // Last-Event-ID of the most recent stream connection
	active     int    // currently open stream connections
	sse        chan string
	ready      chan struct{} // closed on the first stream connection
	srv        *httptest.Server
}

func newHotDaemonFake(t *testing.T) *hotDaemonFake {
	t.Helper()
	d := &hotDaemonFake{
		sse:   make(chan string, 4),
		ready: make(chan struct{}),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/node/info", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"node_id":"node1","healthy":true,"repos":["octo/demo"]}`)
	})
	mux.HandleFunc("/api/v1/tasks", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.snapshots++
		d.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"tasks":[],"stream_cursor":"0"}`)
	})
	mux.HandleFunc("/api/v1/intakes/pending", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("repo") != "octo/demo" ||
			r.URL.Query().Get("issue_key") != "octo/demo#7" {
			http.Error(w, "unexpected Intake binding lookup", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"pending":false}`)
	})
	mux.HandleFunc("/api/v1/events/stream", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		d.lastResume = r.Header.Get("Last-Event-ID")
		d.active++
		select {
		case <-d.ready:
		default:
			close(d.ready)
		}
		d.mu.Unlock()
		defer func() {
			d.mu.Lock()
			d.active--
			d.mu.Unlock()
		}()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "retry: 50\n\n")
		flusher.Flush()
		for {
			select {
			case frame := <-d.sse:
				if _, err := fmt.Fprint(w, frame); err != nil {
					return
				}
				flusher.Flush()
			case <-r.Context().Done():
				return
			}
		}
	})
	d.srv = httptest.NewServer(mux)
	t.Cleanup(d.srv.Close)
	return d
}

func (d *hotDaemonFake) snapshotCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshots
}

func (d *hotDaemonFake) resumeHeader() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastResume
}

func (d *hotDaemonFake) activeStreams() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.active
}

// push sends one pre-rendered SSE frame; it fails the test when the running
// process does not consume it within the bound.
func (d *hotDaemonFake) push(t *testing.T, frame string) {
	t.Helper()
	select {
	case d.sse <- frame:
	case <-time.After(10 * time.Second):
		t.Fatalf("sse frame not consumed")
	}
}

// waitStreamReady blocks until the process under test opened its stream
// connection or the bound expires.
func (d *hotDaemonFake) waitStreamReady(t *testing.T) {
	t.Helper()
	select {
	case <-d.ready:
	case <-time.After(10 * time.Second):
		t.Fatalf("timeout waiting for stream connection")
	}
}

// hotConfig builds a minimal programmatic config: no bots (so no Feishu
// WebSocket requirement), one daemon node and one retained route. Both
// process lifetimes share the same SQLite file.
func hotConfig(t *testing.T, daemonURL string) config.Config {
	return config.Config{
		Database:         t.TempDir() + "/bridge.sqlite",
		AttachmentDir:    t.TempDir(),
		MaxAttachmentMB:  10,
		IntakeDebounceMS: 50,
		Daemons:          []config.Daemon{{NodeID: testNodeID, BaseURL: daemonURL, Token: "t"}},
		Bots:             map[string]config.Bot{},
		Routes: []config.Route{{
			Bot: testBotName, ChatID: testChatID, Repo: testRepo,
			NotifyMode: config.NotifyCompact, AllowIntake: true,
		}},
	}
}

// hotObserver opens a read-only store view on the running process's
// database, retrying until the file exists. The main store keeps an
// exclusive process lock, so assertions go through this side channel.
func hotObserver(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		db, err := store.OpenReadOnly(dbPath)
		if err == nil {
			t.Cleanup(func() { db.Close() })
			return db
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout opening read-only observer on %s", dbPath)
	return nil
}

// runHot waits for cond with a bounded deadline and refreshes the observed
// values through the read-only observer.
func hotWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", what)
}

func TestHotRestartStreamResumesFromDurableCursor(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	da := newHotDaemonFake(t)
	cfg := hotConfig(t, da.srv.URL)

	// --- First lifetime: consume a frame and commit its cursor durably. ---
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	runErr1 := make(chan error, 1)
	go func() { runErr1 <- Run(ctx1, cfg, logger) }()

	da.waitStreamReady(t)
	obs := hotObserver(t, cfg.Database)

	// Frame 41 is an accepted heartbeat: no side effects, cursor advances.
	da.push(t, "id: 41\nevent: heartbeat\ndata: {}\n\n")
	hotWaitFor(t, "cursor committed to 41", func() bool {
		cursor, err := obs.Cursor(context.Background(), testNodeID)
		return err == nil && cursor == "41"
	})

	// Cancel only after the durable cursor commit; Run must return and the
	// stream request context must disconnect.
	cancel1()
	select {
	case err := <-runErr1:
		if err != nil && err != context.Canceled {
			t.Fatalf("first Run returned unexpected error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("timeout waiting for first Run to return")
	}
	hotWaitFor(t, "first stream disconnected", func() bool { return da.activeStreams() == 0 })
	if got := da.resumeHeader(); got != "0" {
		// Bootstrap persists the snapshot cursor 0 before subscribing.
		t.Fatalf("first connection must bootstrap from the snapshot cursor, got Last-Event-ID %q", got)
	}
	if got := da.snapshotCount(); got != 1 {
		t.Fatalf("first lifetime snapshots = %d, want 1", got)
	}

	// --- Relevant transition published only while disconnected. ---
	merged := daemonclient.Task{
		ID: "t1", IssueKey: "octo/demo#7", Repo: "octo/demo", Title: "导出功能",
		State: "merged", IssueNumber: 7, Revision: 2,
	}
	payload, err := json.Marshal(merged)
	if err != nil {
		t.Fatal(err)
	}
	missed := fmt.Sprintf("id: 42\nevent: task.updated\ndata: %s\n\n", payload)
	da.push(t, missed)

	// --- Second lifetime: same DB, resume from cursor 41, no snapshot. ---
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	runErr2 := make(chan error, 1)
	go func() { runErr2 <- Run(ctx2, cfg, logger) }()

	da.waitStreamReady(t)
	// The ready channel fires on the first-ever connection only; wait until
	// the fresh process's connection actually presented its resume header.
	hotWaitFor(t, "reconnect Last-Event-ID", func() bool { return da.resumeHeader() == "41" })
	if got := da.resumeHeader(); got != "41" {
		t.Fatalf("reconnect Last-Event-ID = %q, want exactly 41", got)
	}
	if got := da.snapshotCount(); got != 1 {
		t.Fatalf("snapshots after restart = %d, want still 1 (no unnecessary snapshot)", got)
	}

	// The replayed merged frame must durably advance the cursor and produce
	// the exactly-one durable application effect: the claimed binding and
	// the single merged notification outbox item (the shared semantic key
	// collapses root and notification). Frame 41 is never replayed.
	const mergedKey = "notify:octo/demo#7:merged"
	hotWaitFor(t, "replayed merged frame applied", func() bool {
		cursor, err := obs.Cursor(context.Background(), testNodeID)
		if err != nil || cursor != "42" {
			return false
		}
		binding, err := obs.BindingByIssue(context.Background(), "octo/demo#7")
		if err != nil || binding.TaskID != "t1" || binding.DaemonNodeID != testNodeID ||
			binding.LastNotifiedState != "merged" {
			return false
		}
		item, err := obs.OutboxItem(context.Background(), mergedKey)
		return err == nil && item.Key == mergedKey
	})
	binding, err := obs.BindingByIssue(context.Background(), "octo/demo#7")
	if err != nil {
		t.Fatalf("binding after replay: %v", err)
	}
	if binding.LastNotifiedState != "merged" || binding.TaskID != "t1" || binding.DaemonNodeID != testNodeID {
		t.Fatalf("unexpected durable binding after replay: %+v", binding)
	}
	items, err := obs.PendingOutbox(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	mergedCount := 0
	for _, it := range items {
		if it.Key == mergedKey {
			mergedCount++
		}
		if strings.Contains(string(it.Payload), "heartbeat") {
			t.Fatalf("frame 41 produced an unexpected outbox item: %s", it.Key)
		}
	}
	if mergedCount != 1 {
		t.Fatalf("durable merged outbox items = %d, want exactly 1", mergedCount)
	}

	cancel2()
	select {
	case err := <-runErr2:
		if err != nil && err != context.Canceled {
			t.Fatalf("second Run returned unexpected error: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("timeout waiting for second Run to return")
	}
	hotWaitFor(t, "second stream disconnected", func() bool { return da.activeStreams() == 0 })
}
