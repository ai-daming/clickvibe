package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
)

// queueMockServer is an offline daemon node serving exactly the two read-only
// endpoints boundQueueSummary probes, with request counters.
type queueMockServer struct {
	mu        sync.Mutex
	infoHits  int
	snapHits  int
	infoBody  string
	snapBody  string
	infoGate  chan struct{} // optional stall for /node/info
	snapGate  chan struct{} // optional stall for /tasks
	infoFail  bool
	snapFail  bool
	seenPaths []string
	server    *httptest.Server
}

func newQueueMockServer(infoBody, snapBody string) *queueMockServer {
	m := &queueMockServer{infoBody: infoBody, snapBody: snapBody}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/node/info", m.handleInfo)
	mux.HandleFunc("/api/v1/tasks", m.handleSnapshot)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	m.server = httptest.NewServer(mux)
	return m
}

func (m *queueMockServer) handleInfo(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.infoHits++
	m.seenPaths = append(m.seenPaths, r.URL.Path)
	gate, fail, body := m.infoGate, m.infoFail, m.infoBody
	m.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if fail {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"internal_error","message":"internal error"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func (m *queueMockServer) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.snapHits++
	m.seenPaths = append(m.seenPaths, r.URL.Path)
	gate, fail, body := m.snapGate, m.snapFail, m.snapBody
	m.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if fail {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"internal_error","message":"internal error"}}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func (m *queueMockServer) hits() (info, snap int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.infoHits, m.snapHits
}

func (m *queueMockServer) client() *daemonclient.Client {
	return daemonclient.New(testNode, m.server.URL, "queue-test-token", m.server.Client())
}

func (m *queueMockServer) close() { m.server.Close() }

// queueTask builds a wire Task with the given identity and state.
func queueTask(id, repo string, number int, state string, created time.Time) daemonclient.Task {
	return daemonclient.Task{
		ID:          id,
		IssueKey:    repo + "#" + fmt.Sprint(number),
		Repo:        repo,
		IssueNumber: number,
		State:       state,
		CreatedAt:   created,
		UpdatedAt:   created,
	}
}

// fullQueueSnapshot renders a snapshot JSON body holding a busy node:
// cross-repo actives, opaque needs_input holders and a same-repo queue with
// two tasks ahead of the target. Titles are included on purpose so tests can
// assert they never leak into the summary.
func fullQueueSnapshot(targetID, repo string, targetNumber int) string {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	tasks := []daemonclient.Task{
		queueTask("act-1", "ai-daming/clickvibe", 224, stateRunning, base),
		queueTask("act-2", "1b-coach/mr-1b", 9, stateRunning, base.Add(time.Minute)),
		queueTask("act-3", "ai-daming/clickvibe", 237, stateReviewing, base.Add(2*time.Minute)),
		queueTask("act-4", "ai-daming/clickvibe", 240, stateMerging, base.Add(3*time.Minute)),
		queueTask("hold-1", "ai-daming/clickvibe", 241, stateNeedsInput, base.Add(4*time.Minute)),
		queueTask("hold-2", "1b-coach/mr-1b", 10, stateNeedsInput, base.Add(5*time.Minute)),
		queueTask("q-ahead-1", repo, targetNumber-2, stateQueued, base.Add(6*time.Minute)),
		queueTask("q-ahead-2", repo, targetNumber-1, stateQueued, base.Add(7*time.Minute)),
		queueTask("q-other", "other-org/other-repo", 3, stateQueued, base.Add(8*time.Minute)),
		queueTask(targetID, repo, targetNumber, stateQueued, base.Add(9*time.Minute)),
	}
	for i := range tasks {
		tasks[i].Title = "敏感标题-" + tasks[i].ID
	}
	body, err := json.Marshal(map[string]any{"tasks": tasks, "stream_cursor": "77"})
	if err != nil {
		panic(err)
	}
	return string(body)
}

func nodeInfoBody(used, capacity int, draining bool) string {
	return fmt.Sprintf(`{"node_id":%q,"version":"1","healthy":true,
		"slots":{"used":%d,"capacity":%d},"draining":%v,"repos":[],"backends":{}}`,
		testNode, used, capacity, draining)
}

// TestBoundQueueSummaryFullQueue covers the happy path: slot metadata,
// observable actives across repos, opaque needs_input holders, queue counts
// and the approximate same-repo position — with exactly one GET per endpoint
// and no other tasks' titles leaking.
func TestBoundQueueSummaryFullQueue(t *testing.T) {
	m := newQueueMockServer(nodeInfoBody(4, 4, false), fullQueueSnapshot("t-target", testRepo, 245))
	defer m.close()

	target := queueTask("t-target", testRepo, 245, stateQueued, time.Date(2025, 6, 1, 8, 9, 0, 0, time.UTC))
	summary := boundQueueSummary(context.Background(), m.client(), target)

	if summary == "" {
		t.Fatal("summary is empty, want queue details")
	}
	if strings.ContainsAny(summary, "\n\r") {
		t.Errorf("summary must stay single-line: %q", summary)
	}
	for _, want := range []string{
		"并发槽位 4/4 已占用",
		"ai-daming/clickvibe#224",
		"1b-coach/mr-1b#9",
		"ai-daming/clickvibe#237",
		"ai-daming/clickvibe#240",
		"2 个等待输入任务的槽位占用暂不可见",
		"排队任务共 4 个",
		"本仓库内约 2 个排队任务排在它前面",
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q: %s", want, summary)
		}
	}
	if strings.Contains(summary, "敏感标题") {
		t.Errorf("summary leaks other tasks' titles: %s", summary)
	}
	if strings.Contains(summary, "t-target") || strings.Contains(summary, "t-act") {
		// Internal ids are not needed: identities are repo#N only.
		t.Errorf("summary leaks raw task ids: %s", summary)
	}
	if info, snap := m.hits(); info != 1 || snap != 1 {
		t.Errorf("probe hits = (info %d, snapshot %d), want exactly one each", info, snap)
	}
}

// The snapshot is fresher than the caller's view: when it shows the target
// already running, the summary reports that instead of claiming it is still
// queued (and grounds no queue position).
func TestBoundQueueSummaryReportsNewerSnapshotState(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	snapTasks := []daemonclient.Task{
		queueTask("t-target", testRepo, 245, stateRunning, base),
		queueTask("q-1", testRepo, 244, stateQueued, base.Add(time.Minute)),
	}
	body, err := json.Marshal(map[string]any{"tasks": snapTasks, "stream_cursor": "9"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	m := newQueueMockServer(nodeInfoBody(2, 4, false), string(body))
	defer m.close()

	target := queueTask("t-target", testRepo, 245, stateQueued, base)
	summary := boundQueueSummary(context.Background(), m.client(), target)

	if !strings.Contains(summary, "运行中") || !strings.Contains(summary, "不再是排队等待") {
		t.Errorf("summary = %q, want newer running state reported", summary)
	}
	if strings.Contains(summary, "排在它前面") {
		t.Errorf("summary claims queue position for a started task: %s", summary)
	}
}

// waiting_deps is reported distinctly and no dependency identities are
// guessed; internal phrasing ("这里不猜测清单"-style) never reaches users.
func TestBoundQueueSummaryWaitingDepsDistinct(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	target := queueTask("t-target", testRepo, 245, stateWaitingDeps, base)
	target.DependsOn = []string{"t-other-1", "t-other-2"}
	snapTasks := []daemonclient.Task{
		target,
		queueTask("t-other-1", testRepo, 243, stateRunning, base.Add(time.Minute)),
	}
	body, err := json.Marshal(map[string]any{"tasks": snapTasks, "stream_cursor": "5"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	m := newQueueMockServer(nodeInfoBody(1, 4, false), string(body))
	defer m.close()

	summary := boundQueueSummary(context.Background(), m.client(), target)
	if !strings.Contains(summary, "等待前置依赖") || !strings.Contains(summary, "暂不占用执行槽位") {
		t.Errorf("summary = %q, want distinct waiting_deps clause", summary)
	}
	if strings.Contains(summary, "猜测") || strings.Contains(summary, "调度器") {
		t.Errorf("summary leaks internal phrasing: %s", summary)
	}
	if strings.Contains(summary, "t-other-1") || strings.Contains(summary, "t-other-2") || strings.Contains(summary, "依赖：") {
		t.Errorf("summary guesses dependency identities: %s", summary)
	}
}

// An older daemon without slots/draining metadata degrades those clauses but
// keeps the snapshot-derived ones; unsupported (failing) reads degrade to the
// base acknowledgement with no queue detail at all.
func TestBoundQueueSummaryDegradesGracefully(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	target := queueTask("t-target", testRepo, 245, stateQueued, base)
	snapBody := func(extra ...daemonclient.Task) string {
		tasks := append([]daemonclient.Task{target}, extra...)
		body, err := json.Marshal(map[string]any{"tasks": tasks, "stream_cursor": "3"})
		if err != nil {
			panic(err)
		}
		return string(body)
	}

	t.Run("node metadata unsupported", func(t *testing.T) {
		m := newQueueMockServer(`{"node_id":"n","version":"0.9","healthy":true,"repos":[]}`, snapBody())
		defer m.close()
		summary := boundQueueSummary(context.Background(), m.client(), target)
		if strings.Contains(summary, "槽位") || strings.Contains(summary, "排空") {
			t.Errorf("summary invents slot metadata: %s", summary)
		}
		if !strings.Contains(summary, "排队任务共 1 个") {
			t.Errorf("summary = %q, want snapshot clauses to survive", summary)
		}
	})

	t.Run("node info fails", func(t *testing.T) {
		m := newQueueMockServer(nodeInfoBody(4, 4, false), snapBody())
		m.infoFail = true
		defer m.close()
		summary := boundQueueSummary(context.Background(), m.client(), target)
		if strings.Contains(summary, "槽位") {
			t.Errorf("summary invents slot metadata on failed probe: %s", summary)
		}
		if !strings.Contains(summary, "排队任务共 1 个") {
			t.Errorf("summary = %q, want snapshot clauses to survive", summary)
		}
	})

	t.Run("snapshot fails", func(t *testing.T) {
		m := newQueueMockServer(nodeInfoBody(2, 4, true), snapBody())
		m.snapFail = true
		defer m.close()
		summary := boundQueueSummary(context.Background(), m.client(), target)
		if !strings.Contains(summary, "排空") || !strings.Contains(summary, "槽位 2/4") {
			t.Errorf("summary = %q, want node metadata clauses", summary)
		}
		if strings.Contains(summary, "排队") {
			t.Errorf("summary claims queue detail on failed snapshot: %s", summary)
		}
	})

	t.Run("both fail degrades to base acknowledgement", func(t *testing.T) {
		m := newQueueMockServer(nodeInfoBody(4, 4, false), snapBody())
		m.infoFail = true
		m.snapFail = true
		defer m.close()
		if summary := boundQueueSummary(context.Background(), m.client(), target); summary != "" {
			t.Errorf("summary = %q, want empty (caller keeps base ack)", summary)
		}
	})

	t.Run("nil client", func(t *testing.T) {
		if summary := boundQueueSummary(context.Background(), nil, target); summary != "" {
			t.Errorf("summary = %q, want empty for nil client", summary)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		m := newQueueMockServer(nodeInfoBody(4, 4, false), snapBody())
		defer m.close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if summary := boundQueueSummary(ctx, m.client(), target); summary != "" {
			t.Errorf("summary = %q, want empty on cancelled context", summary)
		}
	})

	t.Run("stalled probes time out within the shared deadline", func(t *testing.T) {
		m := newQueueMockServer(nodeInfoBody(4, 4, false), snapBody())
		defer m.close()
		m.mu.Lock()
		m.infoGate = make(chan struct{})
		m.snapGate = make(chan struct{})
		m.mu.Unlock()

		start := time.Now()
		summary := boundQueueSummary(context.Background(), m.client(), target)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("boundQueueSummary blocked %v, want ~%v deadline", elapsed, boundQueueDeadline)
		}
		if summary != "" {
			t.Errorf("summary = %q, want empty after deadline", summary)
		}
		m.mu.Lock()
		close(m.infoGate)
		close(m.snapGate)
		m.mu.Unlock()
	})
}

// Draining nodes report the pause; the whole text and every displayed
// identity stay bounded even for huge snapshots.
func TestBoundQueueSummaryDrainingAndBounds(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	longRepo := "very-long-org-name/and-a-very-long-repository-name-here"
	target := queueTask("t-target", longRepo, 999, stateQueued, base)
	tasks := []daemonclient.Task{target}
	for i := 0; i < 8; i++ {
		tasks = append(tasks, queueTask(fmt.Sprintf("act-%d", i), longRepo, 100+i, stateRunning, base.Add(time.Duration(i)*time.Minute)))
	}
	body, err := json.Marshal(map[string]any{"tasks": tasks, "stream_cursor": "11"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	m := newQueueMockServer(nodeInfoBody(0, 2, true), string(body))
	defer m.close()

	summary := boundQueueSummary(context.Background(), m.client(), target)
	if !strings.Contains(summary, "排空") {
		t.Errorf("summary = %q, want draining clause", summary)
	}
	if got := len([]rune(summary)); got > maxQueueSummaryRunes {
		t.Errorf("summary length %d exceeds bound %d", got, maxQueueSummaryRunes)
	}
	// At most maxQueueIdentities identities are listed, with a 等 N 个 count.
	listed := strings.Count(summary, longRepo+"#")
	if listed > maxQueueIdentities {
		t.Errorf("summary lists %d identities, want at most %d", listed, maxQueueIdentities)
	}
	if !strings.Contains(summary, fmt.Sprintf("等 %d 个", 8)) {
		t.Errorf("summary = %q, want hidden-identity count", summary)
	}
	for _, key := range strings.Split(summary, "、") {
		if strings.HasPrefix(key, longRepo) && len([]rune(key)) > maxQueueKeyRunes+len("…") {
			t.Errorf("unbounded identity %q in summary", key)
		}
	}
}

// composeQueueSummary is offline-safe: a snapshot that does not contain the
// target grounds no state claims about it beyond the caller's own view.
func TestComposeQueueSummaryWithoutTargetInSnapshot(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	snap := &daemonclient.Snapshot{Tasks: []daemonclient.Task{
		queueTask("act-1", testRepo, 224, stateRunning, base),
	}}
	target := queueTask("t-target", testRepo, 245, stateQueued, base)
	info := &daemonclient.NodeInfo{Slots: &daemonclient.NodeSlots{Used: ptrInt(1), Capacity: ptrInt(4)}}

	summary := composeQueueSummary(info, snap, target)
	if !strings.Contains(summary, "正在执行") || !strings.Contains(summary, "槽位 1/4") {
		t.Errorf("summary = %q, want node and active clauses", summary)
	}
	if strings.Contains(summary, "排在它前面") {
		t.Errorf("summary grounds a position without the target in the snapshot: %s", summary)
	}
}

// A snapshot older than the caller's action result must never downgrade the
// caller's newer state or claim a stale queue position — even when the
// snapshot itself still shows the task queued (the task may have advanced
// before the slot query). Node inventory clauses stay, and a snapshot at the
// caller's revision remains trusted for the FIFO estimate.
func TestComposeQueueSummaryPrefersCallerOverStaleSnapshot(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	stale := queueTask("t-target", testRepo, 245, stateQueued, base.Add(9*time.Minute))
	stale.Revision = 11
	snap := &daemonclient.Snapshot{Tasks: []daemonclient.Task{
		stale,
		queueTask("q-1", testRepo, 243, stateQueued, base.Add(time.Minute)),
	}}
	info := &daemonclient.NodeInfo{Slots: &daemonclient.NodeSlots{Used: ptrInt(1), Capacity: ptrInt(4)}}

	t.Run("action result newer and running", func(t *testing.T) {
		running := queueTask("t-target", testRepo, 245, stateRunning, base)
		running.Revision = 12
		summary := composeQueueSummary(info, snap, running)
		if !strings.Contains(summary, "它当前状态是「运行中」") {
			t.Errorf("summary = %q, want caller's newer running state", summary)
		}
		for _, banned := range []string{"不再是排队等待", "排队中", "排在它前面"} {
			if strings.Contains(summary, banned) {
				t.Errorf("summary contradicts the newer action result with %q: %s", banned, summary)
			}
		}
		if !strings.Contains(summary, "排队任务共 2 个") {
			t.Errorf("summary = %q, want node inventory clauses preserved", summary)
		}
	})

	t.Run("action result newer but still queued", func(t *testing.T) {
		queued := queueTask("t-target", testRepo, 245, stateQueued, base.Add(9*time.Minute))
		queued.Revision = 12
		summary := composeQueueSummary(info, snap, queued)
		if strings.Contains(summary, "排在它前面") {
			t.Errorf("summary claims a position from a stale snapshot: %s", summary)
		}
		if !strings.Contains(summary, "排队任务共 2 个") {
			t.Errorf("summary = %q, want node inventory clauses preserved", summary)
		}
	})

	t.Run("same revision snapshot is trusted", func(t *testing.T) {
		queued := queueTask("t-target", testRepo, 245, stateQueued, base.Add(9*time.Minute))
		queued.Revision = 11
		summary := composeQueueSummary(info, snap, queued)
		if !strings.Contains(summary, "本仓库内约 1 个排队任务排在它前面") {
			t.Errorf("summary = %q, want FIFO position from fresh-enough snapshot", summary)
		}
	})
}

// The position estimate is computed against the snapshot's own copy of the
// target: a caller view without ordering data (zero created_at) must not turn
// the estimate into "nothing is ahead".
func TestComposeQueueSummaryPositionUsesSnapshotCopy(t *testing.T) {
	base := time.Date(2025, 6, 1, 8, 0, 0, 0, time.UTC)
	snapTarget := queueTask("t-target", testRepo, 245, stateQueued, base.Add(9*time.Minute))
	snapTarget.Revision = 12
	snap := &daemonclient.Snapshot{Tasks: []daemonclient.Task{
		queueTask("q-ahead-1", testRepo, 243, stateQueued, base.Add(time.Minute)),
		queueTask("q-ahead-2", testRepo, 244, stateQueued, base.Add(2*time.Minute)),
		snapTarget,
	}}
	// Caller view: no created_at and no extra ordering data — only the
	// snapshot copy can ground the FIFO order.
	caller := daemonclient.Task{ID: "t-target", Repo: testRepo, IssueNumber: 245, State: stateQueued, Revision: 12}

	summary := composeQueueSummary(nil, snap, caller)
	if !strings.Contains(summary, "本仓库内约 2 个排队任务排在它前面") {
		t.Errorf("summary = %q, want position computed from the snapshot copy", summary)
	}
}

func ptrInt(v int) *int { return &v }
