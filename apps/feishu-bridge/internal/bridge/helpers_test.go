package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	testBot       = "main-bot"
	testChat      = "oc_group"
	testRepo      = "1b-coach/mr-1b"
	testIssue     = "1b-coach/mr-1b#7"
	testApprover  = "ou_admin"
	testRequester = "ou_requester"
	testOther     = "ou_other"
	testNode      = "daming-ubuntu"
)

// fakeClock is a mutex-guarded injectable clock (design: clock injection for
// succinct tests).
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// mutation is one recorded Daemon write.
type mutation struct {
	Method string
	Path   string
	Key    string
	Body   string
}

// mockDaemon is an offline Daemon Control API: task snapshot/detail, task
// mutations and an SSE stream fed by the test.
type mockDaemon struct {
	mu         sync.Mutex
	tasks      map[string]daemonclient.Task
	attention  map[string]*daemonclient.Attention
	snapshot   []daemonclient.Task
	cur        string
	mutations  []mutation
	failStatus map[string]int // path substring -> status override

	sse chan string

	server *httptest.Server
}

func newMockDaemon() *mockDaemon {
	m := &mockDaemon{
		tasks:      make(map[string]daemonclient.Task),
		attention:  make(map[string]*daemonclient.Attention),
		failStatus: make(map[string]int),
		sse:        make(chan string, 64),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/tasks", m.handleTasks)
	mux.HandleFunc("/api/v1/tasks/", m.handleTask)
	mux.HandleFunc("/api/v1/events/stream", m.handleStream)
	m.server = httptest.NewServer(mux)
	return m
}

func (m *mockDaemon) close() { m.server.Close() }

func (m *mockDaemon) client() *daemonclient.Client {
	return daemonclient.New(testNode, m.server.URL, "test-token", nil)
}

// setTask registers the task detail served by GET /tasks/{id} and the
// task.updated payload builder.
func (m *mockDaemon) setTask(task daemonclient.Task, attention *daemonclient.Attention) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tasks[task.ID] = task
	m.attention[task.ID] = attention
}

func (m *mockDaemon) setSnapshot(tasks []daemonclient.Task, cursor string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot = tasks
	m.cur = cursor
}

func (m *mockDaemon) setFailure(pathSubstring string, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failStatus[pathSubstring] = status
}

// clearFailure removes an injected failure so the daemon recovers.
func (m *mockDaemon) clearFailure(pathSubstring string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failStatus, pathSubstring)
}

func (m *mockDaemon) recorded() []mutation {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]mutation, len(m.mutations))
	copy(out, m.mutations)
	return out
}

func (m *mockDaemon) countMutations(pathSubstring string) int {
	n := 0
	for _, call := range m.recorded() {
		if strings.Contains(call.Path, pathSubstring) {
			n++
		}
	}
	return n
}

func (m *mockDaemon) sendFrame(frame string) error {
	select {
	case m.sse <- frame:
		return nil
	case <-time.After(3 * time.Second):
		return fmt.Errorf("sse frame not consumed: %.40s", frame)
	}
}

// sendEvent queues one typed SSE frame.
func (m *mockDaemon) sendEvent(id, eventType string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return m.sendFrame(fmt.Sprintf("id: %s\nevent: %s\ndata: %s\n\n", id, eventType, data))
}

func (m *mockDaemon) handleTasks(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	tasks := append([]daemonclient.Task(nil), m.snapshot...)
	cursor := m.cur
	m.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "stream_cursor": cursor})
}

func (m *mockDaemon) handleTask(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/tasks/")
	if rest == "" {
		writeJSON(w, http.StatusNotFound, errBody("not_found", "unknown task route"))
		return
	}
	if strings.Contains(rest, "/") {
		// Mutation: /reply, /steer or /actions/{action}.
		m.recordMutation(r)
		if status := m.failureFor(r.URL.Path); status != 0 {
			writeJSON(w, status, errBody("conflict", "injected failure"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"task": map[string]any{}})
		return
	}
	taskID := rest
	m.mu.Lock()
	task, ok := m.tasks[taskID]
	attention := m.attention[taskID]
	m.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody("not_found", "unknown task"))
		return
	}
	body := map[string]any{}
	encodeInto(body, task)
	if attention != nil {
		body["attention"] = attention
	} else {
		body["attention"] = nil
	}
	writeJSON(w, http.StatusOK, body)
}

func (m *mockDaemon) recordMutation(r *http.Request) {
	body := readAll(r)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mutations = append(m.mutations, mutation{
		Method: r.Method,
		Path:   r.URL.Path,
		Key:    r.Header.Get("Idempotency-Key"),
		Body:   body,
	})
}

func (m *mockDaemon) failureFor(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for substr, status := range m.failStatus {
		if strings.Contains(path, substr) {
			return status
		}
	}
	return 0
}

func (m *mockDaemon) handleStream(w http.ResponseWriter, r *http.Request) {
	if ct := r.Header.Get("Last-Event-ID"); ct != "" {
		// Recorded for debugging; resume semantics are the daemon's concern.
		_ = ct
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher := w.(http.Flusher)
	_, _ = fmt.Fprint(w, "retry: 50\n\n")
	flusher.Flush()
	for {
		select {
		case frame := <-m.sse:
			if _, err := fmt.Fprint(w, frame); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// externalRoute returns the second route used for detached external tasks:
// a distinct bot+chat bound to the external repo.
func externalRoute() config.Route {
	return config.Route{
		Bot:            "ext-bot",
		ChatID:         "oc_ext",
		Repo:           "ai-daming/clickvibe",
		BaseBranch:     "main",
		GHConfigDir:    "/etc/clickvibe/gh",
		NotifyMode:     "compact",
		AllowIntake:    true,
		MergeApprovers: []string{testApprover},
	}
}

// newTestService builds a Service over a temp SQLite store.
func newTestService(t *testing.T, routes ...config.Route) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bridge.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := &config.Config{Routes: routes}
	return &Service{Config: cfg, Store: st, Owners: map[string]*daemonclient.Client{}}, st
}

// seedBinding creates a bound thread via the same store path production
// uses (placeholder + root outbox) and links the daemon task.
func seedBinding(t *testing.T, st *store.Store, issueKey, requester, lastState string) *store.Binding {
	t.Helper()
	ctx := context.Background()
	binding, err := st.ReserveExternalBinding(ctx, store.Binding{
		IssueKey:        issueKey,
		DaemonNodeID:    testNode,
		Bot:             testBot,
		ChatID:          testChat,
		RootMessageID:   "omroot_7",
		ThreadID:        "ot_thread_7",
		RequesterOpenID: requester,
	}, store.Outbox{Key: "root:" + issueKey, Payload: []byte(`{"text":"root"}`)})
	if err != nil {
		t.Fatalf("seed binding: %v", err)
	}
	if lastState != "" {
		if err := st.RecordNotification(ctx, issueKey, lastState, 0, store.Outbox{}); err != nil {
			t.Fatalf("seed last state: %v", err)
		}
	}
	return binding
}

// pendingKeys lists the stable keys of pending outbox items.
func pendingKeys(t *testing.T, st *store.Store) []string {
	t.Helper()
	items, err := st.PendingOutbox(context.Background(), 200)
	if err != nil {
		t.Fatalf("pending outbox: %v", err)
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	return keys
}

func countKeys(t *testing.T, st *store.Store, prefix string) int {
	t.Helper()
	n := 0
	for _, key := range pendingKeys(t, st) {
		if strings.HasPrefix(key, prefix) {
			n++
		}
	}
	return n
}

// waitFor polls cond until it holds or the deadline expires.
func waitFor(t *testing.T, st *store.Store, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s (pending keys: %v)", msg, pendingKeys(t, st))
}

func testRoute(mode string) config.Route {
	return config.Route{
		Bot:            testBot,
		ChatID:         testChat,
		Repo:           testRepo,
		BaseBranch:     "main",
		GHConfigDir:    "/etc/clickvibe/gh",
		NotifyMode:     mode,
		AllowIntake:    true,
		MergeApprovers: []string{testApprover},
	}
}

func decodePayload(t *testing.T, item store.Outbox) store.OutboundPayload {
	t.Helper()
	var payload store.OutboundPayload
	if err := json.Unmarshal(item.Payload, &payload); err != nil {
		t.Fatalf("decode outbox payload %s: %v", item.Key, err)
	}
	return payload
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func readAll(r *http.Request) string {
	data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return ""
	}
	return string(data)
}

func encodeInto(body map[string]any, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		return
	}
	var decoded map[string]any
	if json.Unmarshal(data, &decoded) == nil {
		for k, val := range decoded {
			body[k] = val
		}
	}
}

func errBody(code, message string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": message}}
}
