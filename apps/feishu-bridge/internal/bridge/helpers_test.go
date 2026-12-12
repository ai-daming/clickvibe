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
	runs       map[string][]daemonclient.TaskRun
	snapshot   []daemonclient.Task
	cur        string
	mutations  []mutation
	failStatus map[string]int    // path substring -> status override
	failBody   map[string]string // path substring -> raw body override
	// mutationResult is the {task: ...} envelope payload returned by
	// accepted mutations (default: empty object).
	mutationResult map[string]any
	// nodeInfo / nodeInfoStatus drive GET /api/v1/node/info for the
	// boundQueueSummary probes; status 0 (default) answers 404 so probes
	// degrade.
	nodeInfo       *daemonclient.NodeInfo
	nodeInfoStatus int

	sse chan string

	mux    *http.ServeMux
	server *httptest.Server // lazily created on first client() call

	// snapStatus injects a failure into the GET /api/v1/tasks snapshot
	// probe only (boundQueueSummary degradation); mutation routes, the
	// per-task detail GET and POSTs are unaffected.
	snapStatus       int
	leadReplies      []daemonclient.LeadReply
	leadConversation bool
	// episodes carries the read-only external_wait_episode detail projection
	// of the agreed #455 release wire: a present entry renders on the task
	// detail (zero time = no live episode), an absent entry means an older
	// daemon. Nil map = all tasks older daemon.
	episodes map[string]*daemonclient.ExternalWaitEpisode
}

func newMockDaemon() *mockDaemon {
	m := &mockDaemon{
		tasks:          make(map[string]daemonclient.Task),
		attention:      make(map[string]*daemonclient.Attention),
		runs:           make(map[string][]daemonclient.TaskRun),
		failStatus:     make(map[string]int),
		failBody:       make(map[string]string),
		mutationResult: map[string]any{},
		sse:            make(chan string, 64),
	}
	m.mux = http.NewServeMux()
	m.mux.HandleFunc("/api/v1/tasks", m.handleTasks)
	m.mux.HandleFunc("/api/v1/tasks/", m.handleTask)
	m.mux.HandleFunc("/api/v1/events/stream", m.handleStream)
	m.mux.HandleFunc("/api/v1/node/info", m.handleNodeInfo)
	return m
}

// close releases the TCP server if one was ever created; in-memory
// (RoundTripper-only) tests never allocate one.
func (m *mockDaemon) close() {
	m.mu.Lock()
	server := m.server
	m.mu.Unlock()
	if server != nil {
		server.Close()
	}
}

// client returns a client over a lazily created loopback server. Offline
// inbound tests prefer roundTripperClient / postFailClient (no TCP).
func (m *mockDaemon) client() *daemonclient.Client {
	m.mu.Lock()
	server := m.server
	if server == nil {
		server = httptest.NewServer(m.mux)
		m.server = server
	}
	m.mu.Unlock()
	return daemonclient.New(testNode, server.URL, "test-token", nil)
}

// roundTripperClient serves the same mock daemon entirely in-memory (no
// TCP, no httptest.NewServer), so tests run without loopback networking.
func (m *mockDaemon) roundTripperClient() *daemonclient.Client {
	return m.roundTripperClientWithNode(testNode)
}

// roundTripperClientWithNode is roundTripperClient under another node id,
// for multi-node fixtures (issue #455: node-local event ids and keys).
func (m *mockDaemon) roundTripperClientWithNode(node string) *daemonclient.Client {
	return daemonclient.New(node, "http://in-memory", "test-token", &http.Client{Transport: m.transport(nil)})
}

// postFailClient is an in-memory client whose transport fails every
// mutation POST at the transport layer with err (simulated timeout /
// connection reset with an unknown write outcome); reads keep hitting the
// mock mux. Like roundTripperClient it never creates a server.
func (m *mockDaemon) postFailClient(err error) *daemonclient.Client {
	return daemonclient.New(testNode, "http://in-memory", "test-token", &http.Client{Transport: m.transport(err)})
}

// transport wraps the mock mux: when postErr is non-nil, POSTs fail with it
// before reaching the mux (so they are never recorded as mutations).
func (m *mockDaemon) transport(postErr error) roundTripperFunc {
	return roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if postErr != nil && r.Method == http.MethodPost {
			if r.Body != nil {
				_ = r.Body.Close()
			}
			return nil, postErr
		}
		rec := httptest.NewRecorder()
		m.mux.ServeHTTP(rec, r)
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return rec.Result(), nil
	})
}

// roundTripperFunc adapts a function to an http.RoundTripper.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// setNodeInfo configures the node info probe response (status 0 -> 404).
func (m *mockDaemon) setNodeInfo(info *daemonclient.NodeInfo, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeInfo, m.nodeInfoStatus = info, status
}

// setMutationResult overrides the {task: ...} envelope payload returned by
// accepted mutations.
func (m *mockDaemon) setMutationResult(result map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.mutationResult = result
}

// setSnapshotFailure injects a failure into the GET /api/v1/tasks snapshot
// probe (status 0 = healthy) without affecting task detail or mutations.
func (m *mockDaemon) setSnapshotFailure(status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapStatus = status
}

// clearTask unregisters a task so its detail GET reports 404.
func (m *mockDaemon) clearTask(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.tasks, id)
	delete(m.attention, id)
}

// setFailureBody injects a raw response body with a status for mutations
// matching pathSubstring (status 0 means 200 with the raw body).
func (m *mockDaemon) setFailureBody(pathSubstring string, status int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.failStatus[pathSubstring] = status
	m.failBody[pathSubstring] = body
}

func (m *mockDaemon) handleNodeInfo(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	info, status := m.nodeInfo, m.nodeInfoStatus
	m.mu.Unlock()
	if status != 0 {
		writeJSON(w, status, errBody("unavailable", "injected node info failure"))
		return
	}
	if info == nil {
		writeJSON(w, http.StatusNotFound, errBody("not_found", "no node info"))
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// setTask registers the task detail served by GET /tasks/{id} and the
// task.updated payload builder.
func (m *mockDaemon) setTask(task daemonclient.Task, attention *daemonclient.Attention) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tasks[task.ID] = task
	m.attention[task.ID] = attention
	m.runs[task.ID] = []daemonclient.TaskRun{}
}

func (m *mockDaemon) setRuns(taskID string, runs []daemonclient.TaskRun, present bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if present {
		m.runs[taskID] = runs
	} else {
		delete(m.runs, taskID)
	}
}

// setEpisode configures the task detail's external_wait_episode projection;
// nil clears it (older-daemon wire).
func (m *mockDaemon) setEpisode(taskID string, episode *daemonclient.ExternalWaitEpisode) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.episodes == nil {
		m.episodes = map[string]*daemonclient.ExternalWaitEpisode{}
	}
	if episode == nil {
		delete(m.episodes, taskID)
		return
	}
	m.episodes[taskID] = episode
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
	if m.snapStatus != 0 {
		status := m.snapStatus
		m.mu.Unlock()
		writeJSON(w, status, errBody("unavailable", "injected snapshot failure"))
		return
	}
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
		if body, ok := m.bodyFor(r.URL.Path); ok {
			status := m.failureFor(r.URL.Path)
			if status == 0 {
				status = http.StatusOK
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
			return
		}
		if status := m.failureFor(r.URL.Path); status != 0 {
			writeJSON(w, status, errBody("conflict", "injected failure"))
			return
		}
		m.mu.Lock()
		envelope := map[string]any{"task": m.mutationResult}
		m.mu.Unlock()
		writeJSON(w, http.StatusOK, envelope)
		return
	}
	taskID := rest
	m.mu.Lock()
	task, ok := m.tasks[taskID]
	attention := m.attention[taskID]
	runs, runsPresent := m.runs[taskID]
	replies := append([]daemonclient.LeadReply(nil), m.leadReplies...)
	conversation := m.leadConversation
	m.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, errBody("not_found", "unknown task"))
		return
	}
	body := map[string]any{}
	encodeInto(body, task)
	if len(replies) > 0 {
		body["lead_replies"] = replies
	}
	if conversation {
		body["lead_conversation"] = true
	}
	m.mu.Lock()
	episode := m.episodes[taskID]
	m.mu.Unlock()
	if episode != nil {
		if episode.FirstFailedAt.IsZero() {
			body["external_wait_episode"] = struct{}{}
		} else {
			body["external_wait_episode"] = episode
		}
	}
	if runsPresent {
		body["runs"] = runs
	}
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

func (m *mockDaemon) bodyFor(path string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for substr, body := range m.failBody {
		if strings.Contains(path, substr) {
			return body, true
		}
	}
	return "", false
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
			if strings.HasPrefix(frame, "event: resync\n") || strings.Contains(frame, "\nevent: resync\n") {
				return // the daemon closes the old stream after a resync frame
			}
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
		GHConfigDir:    "/etc/clickvibe/gh",
		NotifyMode:     mode,
		AllowIntake:    true,
		MergeApprovers: []string{testApprover},
	}
}

// hasPlainResume reports whether text advertises the ordinary /resume
// command, distinguishing it from the exact /resume --confirm literal:
// "确认后回复 /resume --confirm" must not count as advertising /resume.
func hasPlainResume(text string) bool {
	return strings.Contains(strings.ReplaceAll(text, "/resume --confirm", ""), "/resume")
}

// outboxText fetches the pending payload stored under key and returns its
// rendered text.
func outboxText(t *testing.T, st *store.Store, key string) string {
	t.Helper()
	item, err := st.OutboxItem(context.Background(), key)
	if err != nil {
		t.Fatalf("outbox %s: %v", key, err)
	}
	return decodePayload(t, item).Text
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
