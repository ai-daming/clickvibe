package daemonclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "test-token-secret"

// newNodeClient builds a Client pointed at srv with the standard test token,
// injecting the server's own http client.
func newNodeClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	return New("node-a", srv.URL, testToken, srv.Client())
}

// requireBearer fails the test unless the request carries the test token.
func requireBearer(t *testing.T, r *http.Request) {
	t.Helper()
	if got := r.Header.Get("Authorization"); got != "Bearer "+testToken {
		t.Errorf("Authorization header = %q, want %q", got, "Bearer "+testToken)
	}
}

// errMustNotLeakToken guards the no-token-logging invariant.
func errMustNotLeakToken(t *testing.T, err error) {
	t.Helper()
	if err != nil && strings.Contains(err.Error(), testToken) {
		t.Fatalf("error message leaks token: %v", err)
	}
}

// --- node info / authentication -------------------------------------------

func TestNodeInfoDecodesAndAuthenticates(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		requireBearer(t, r)
		w.Header().Set("Content-Type", "application/json")
		// Full contract payload: extra fields must be tolerated.
		fmt.Fprint(w, `{
			"node_id": "node-a",
			"version": "1.1.0",
			"healthy": true,
			"slots": {"used": 2, "capacity": 8},
			"repos": ["1b-Coach/MR-1b", "ai-daming/clickvibe"],
			"backends": {"pi": true}
		}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	info, err := c.NodeInfo(context.Background())
	if err != nil {
		t.Fatalf("NodeInfo: %v", err)
	}
	if gotPath != "/api/v1/node/info" || gotMethod != http.MethodGet {
		t.Errorf("request = %s %s, want GET /api/v1/node/info", gotMethod, gotPath)
	}
	if info.NodeID != "node-a" || !info.Healthy {
		t.Errorf("info = %+v, want node-a/healthy", info)
	}
	if len(info.Repos) != 2 || info.Repos[0] != "1b-Coach/MR-1b" {
		t.Errorf("repos = %v", info.Repos)
	}
	if c.ID() != "node-a" {
		t.Errorf("ID() = %q", c.ID())
	}
}

func TestNodeInfoUnauthorizedIsTypedError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"error":{"code":"unauthorized","message":"missing or invalid bearer token"}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.NodeInfo(context.Background())
	errMustNotLeakToken(t, err)

	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("NodeInfo error type %T, want *Error: %v", err, err)
	}
	if apiErr.Status != http.StatusUnauthorized || apiErr.Code != "unauthorized" {
		t.Errorf("apiErr = %+v", apiErr)
	}
}

// --- snapshot / task detail -------------------------------------------------

func TestSnapshotDecodesTasksAndStringCursor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		if r.URL.Path != "/api/v1/tasks" {
			t.Errorf("path = %q", r.URL.Path)
		}
		// stream_cursor is a string per contract, tasks carry the wire names.
		fmt.Fprint(w, `{"tasks":[{
			"id": "t-1",
			"issue_key": "ai-daming/clickvibe#12",
			"repo": "ai-daming/clickvibe",
			"title": "fix button",
			"issue_number": 12,
			"state": "ready_to_merge",
			"depends_on": [],
			"steering": ["make it blue"],
			"review_rounds": 2,

			"revision": 7,
			"created_at": "2025-01-02T03:04:05Z",
			"updated_at": "2025-01-02T04:05:06Z",
			"pr_url": "https://github.com/ai-daming/clickvibe/pull/3",
			"pr_number": 3,
			"review_report": "LGTM after round 2",
			"reconcile_reason": ""
		}],"stream_cursor":"42"}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if snap.Cursor != "42" {
		t.Errorf("Cursor = %q, want \"42\" (wire string)", snap.Cursor)
	}
	if len(snap.Tasks) != 1 {
		t.Fatalf("tasks = %d", len(snap.Tasks))
	}
	task := snap.Tasks[0]
	if task.ID != "t-1" || task.IssueKey != "ai-daming/clickvibe#12" || task.State != "ready_to_merge" {
		t.Errorf("task identity = %+v", task)
	}
	if task.IssueNumber != 12 || task.ReviewRounds != 2 || task.Revision != 7 || task.PRNumber != 3 {
		t.Errorf("task numbers = %+v", task)
	}
	if task.PRURL == "" || task.ReviewReport == "" || task.ReconcileReason != "" {
		t.Errorf("task optional strings = %+v", task)
	}
	if !task.UpdatedAt.Equal(time.Date(2025, 1, 2, 4, 5, 6, 0, time.UTC)) {
		t.Errorf("UpdatedAt = %v", task.UpdatedAt)
	}
	if len(task.Steering) != 1 || task.Steering[0] != "make it blue" {
		t.Errorf("Steering = %v", task.Steering)
	}
}

func TestTaskDetailWithAndWithoutAttention(t *testing.T) {
	responses := map[string]string{
		"/api/v1/tasks/t-1": `{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
			"issue_number":1,"state":"needs_input","depends_on":[],"steering":[],
			"review_rounds":0,"revision":3,"pending_effect":"merge:abc123",
			"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z",
			"runs": [], "run_tree": [],
			"attention":{"id":9,"task_id":"t-1","kind":"needs_input","revision":2,
			"prompt_text":"which branch?","status":"open","external_refs":{"feishu":"oc_x"},
			"created_at":"2025-01-02T03:04:05Z"}}`,
		"/api/v1/tasks/t-2": `{"id":"t-2","issue_key":"o/r#2","repo":"o/r","title":"y",
			"issue_number":2,"state":"running","depends_on":[],"steering":[],
			"review_rounds":0,"revision":4,
			"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z",
			"runs": [], "run_tree": [], "attention": null}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		body, ok := responses[r.URL.Path]
		if !ok {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)

	detail, err := c.Task(context.Background(), "t-1")
	if err != nil {
		t.Fatalf("Task(t-1): %v", err)
	}
	if detail.ID != "t-1" || detail.State != "needs_input" {
		t.Errorf("embedded task = %+v", detail.Task)
	}
	if detail.Attention == nil {
		t.Fatal("attention = nil, want decoded")
	}
	a := detail.Attention
	if a.ID != 9 || a.Revision != 2 || a.TaskID != "t-1" || a.Kind != "needs_input" ||
		a.PromptText != "which branch?" || a.Status != "open" {
		t.Errorf("attention = %+v", a)
	}
	if a.ExternalRefs["feishu"] != "oc_x" {
		t.Errorf("external_refs = %v", a.ExternalRefs)
	}
	if detail.PendingEffect != "merge:abc123" {
		t.Errorf("Task(t-1).PendingEffect = %q, want \"merge:abc123\"", detail.PendingEffect)
	}

	detail, err = c.Task(context.Background(), "t-2")
	if err != nil {
		t.Fatalf("Task(t-2): %v", err)
	}
	if detail.Attention != nil {
		t.Errorf("attention = %+v, want nil", detail.Attention)
	}
	if detail.PendingEffect != "" {
		t.Errorf("Task(t-2).PendingEffect = %q, want empty", detail.PendingEffect)
	}
}

func TestTaskDetailDecodesRunStatsFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		fmt.Fprint(w, `{"id":"t-1","runs":[
			{"role":"worker","actor_id":"w-1","backend":"pi","model":"gpt-5.2","status":"done",
			 "tokens_in":3200000,"tokens_out":8100,"duration_ms":2880000,
			 "started_at":"2025-01-02T03:10:00Z","finished_at":"2025-01-02T03:58:00Z"},
			{"status":"interrupted","finished_at":null}
		]}`)
	}))
	defer srv.Close()

	detail, err := newNodeClient(t, srv).Task(t.Context(), "t-1")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Date(2025, 1, 2, 3, 10, 0, 0, time.UTC)
	want := []TaskRun{
		{Role: "worker", ActorID: "w-1", Backend: "pi", Model: "gpt-5.2", Status: "done",
			TokensIn: 3_200_000, TokensOut: 8100, DurationMS: 2_880_000,
			StartedAt: started, FinishedAt: started.Add(48 * time.Minute)},
		{Status: "interrupted"},
	}
	if !reflect.DeepEqual(detail.Runs, want) {
		t.Fatalf("runs = %+v, want %+v", detail.Runs, want)
	}
}

func TestTaskEmptyIDRejectedWithoutRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("no request should be made for an empty task id")
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.Task(context.Background(), "")
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("err = %v, want ErrInvalidArgument", err)
	}
}

// --- custom base path --------------------------------------------------------

func TestCustomBasePathRespected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		if r.URL.Path != "/daemon/edge/api/v1/node/info" {
			t.Errorf("path = %q, want custom base path preserved", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":[],"backends":{}}`)
	}))
	defer srv.Close()

	c := New("node-a", srv.URL+"/daemon/edge/", testToken, srv.Client())
	if _, err := c.NodeInfo(context.Background()); err != nil {
		t.Fatalf("NodeInfo behind base path: %v", err)
	}
}

func TestNewInvalidBaseURLFailsAllRequests(t *testing.T) {
	c := New("node-a", "://bad url", testToken, nil)
	if _, err := c.NodeInfo(context.Background()); err == nil {
		t.Error("NodeInfo should fail with invalid base URL")
	}
	if err := c.Scan(context.Background(), "o/r", "k"); err == nil {
		t.Error("Scan should fail with invalid base URL")
	}
	if err := c.Stream(context.Background(), "", func(Event) error { return nil }); err == nil {
		t.Error("Stream should fail with invalid base URL")
	}
}

// --- mutations: scan / reply / steer / action --------------------------------

func TestScanSendsRepoAndIdempotencyKey(t *testing.T) {
	var hits int
	var gotKey, gotRepo string
	var gotMethod, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		requireBearer(t, r)
		gotMethod, gotPath = r.Method, r.URL.Path
		gotKey = r.Header.Get("Idempotency-Key")
		var body struct {
			Repo string `json:"repo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotRepo = body.Repo
		w.Header().Set("Idempotent-Replay", "false")
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"status":"queued"}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	if err := c.Scan(context.Background(), "Owner/Repo", "scan-key-1"); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if hits != 1 || gotMethod != http.MethodPost || gotPath != "/api/v1/discovery/scan" {
		t.Errorf("hits=%d request = %s %s", hits, gotMethod, gotPath)
	}
	if gotKey != "scan-key-1" {
		t.Errorf("Idempotency-Key = %q", gotKey)
	}
	if gotRepo != "Owner/Repo" {
		t.Errorf("body repo = %q", gotRepo)
	}
	// A second call with the same stable key must not be withheld client-side:
	// the client never retries or dedupes; the daemon replays idempotently.
	if err := c.Scan(context.Background(), "Owner/Repo", "scan-key-1"); err != nil {
		t.Fatalf("Scan replay: %v", err)
	}
	if hits != 2 {
		t.Errorf("hits = %d, want exactly one request per call", hits)
	}
}

func TestScanValidation(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()

	c := newNodeClient(t, srv)
	if err := c.Scan(context.Background(), "o/r", ""); !errors.Is(err, ErrMissingKey) {
		t.Errorf("empty key err = %v, want ErrMissingKey", err)
	}
	if err := c.Scan(context.Background(), "not-a-repo", "k"); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("bad repo err = %v, want ErrInvalidArgument", err)
	}
	if hits != 0 {
		t.Errorf("hits = %d, want 0 (rejections are client-side)", hits)
	}
	// Contract: an empty repo scans all configured repos.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Repo string `json:"repo"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Repo != "" {
			t.Errorf("body repo = %q, want empty", body.Repo)
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprint(w, `{"status":"queued"}`)
	}))
	defer srv2.Close()
	if err := New("n", srv2.URL, testToken, srv2.Client()).Scan(context.Background(), "", "k"); err != nil {
		t.Fatalf("Scan all: %v", err)
	}
}

// captureMutation records the wire shape of one mutation request.
type captureMutation struct {
	mu      sync.Mutex
	hits    int
	method  string
	path    string
	key     string
	body    string
	respond func(w http.ResponseWriter, r *http.Request, body string)
}

func (cm *captureMutation) handler(w http.ResponseWriter, r *http.Request) {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	cm.hits++
	cm.method, cm.path = r.Method, r.URL.Path
	cm.key = r.Header.Get("Idempotency-Key")
	body, _ := io.ReadAll(r.Body)
	cm.body = string(body)
	if cm.respond != nil {
		cm.respond(w, r, cm.body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"task":{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
		"issue_number":1,"state":"running","depends_on":[],"steering":[],
		"review_rounds":0,"revision":8,
		"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z"}}`)
}

func TestReplySteerActionWireFormat(t *testing.T) {
	// JSON body fields each case must produce (omitempty honoured).
	replyFields := map[string]bool{"text": true, "attention_id": true, "revision": true, "reply_source": true}
	textOnly := map[string]bool{"text": true}
	casOnly := map[string]bool{"attention_id": true, "revision": true}
	empty := map[string]bool{}
	cases := []struct {
		name       string
		call       func(c *Client) error
		wantPath   string
		wantFields map[string]bool
	}{
		{
			name: "reply",
			call: func(c *Client) error {
				return c.Reply(context.Background(), "t-1", "k-reply", Command{Text: "please hurry", AttentionID: 9, Revision: 7})
			},
			wantPath:   "/api/v1/tasks/t-1/reply",
			wantFields: replyFields,
		},
		{
			name: "steer",
			call: func(c *Client) error {
				return c.Steer(context.Background(), "t-1", "k-steer", Command{Text: "make it blue"})
			},
			wantPath:   "/api/v1/tasks/t-1/steer",
			wantFields: textOnly,
		},
		{
			name: "action approve_merge",
			call: func(c *Client) error {
				return c.Action(context.Background(), "t-1", "approve_merge", "k-ap", Command{AttentionID: 9, Revision: 7})
			},
			wantPath:   "/api/v1/tasks/t-1/actions/approve_merge",
			wantFields: casOnly,
		},
		{
			name:       "action resume",
			call:       func(c *Client) error { return c.Action(context.Background(), "t-1", "resume", "k-resume", Command{}) },
			wantPath:   "/api/v1/tasks/t-1/actions/resume",
			wantFields: empty,
		},
		{
			name: "action resolve_unmerged",
			call: func(c *Client) error {
				return c.Action(context.Background(), "t-1", "resolve_unmerged", "k-ru", Command{})
			},
			wantPath:   "/api/v1/tasks/t-1/actions/resolve_unmerged",
			wantFields: empty,
		},
		{
			name:       "action cancel",
			call:       func(c *Client) error { return c.Action(context.Background(), "t-1", "cancel", "k-cancel", Command{}) },
			wantPath:   "/api/v1/tasks/t-1/actions/cancel",
			wantFields: empty,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cm := &captureMutation{}
			srv := httptest.NewServer(http.HandlerFunc(cm.handler))
			defer srv.Close()

			if err := tc.call(newNodeClient(t, srv)); err != nil {
				t.Fatalf("mutation: %v", err)
			}
			if cm.method != http.MethodPost || cm.path != tc.wantPath {
				t.Errorf("request = %s %s, want POST %s", cm.method, cm.path, tc.wantPath)
			}
			if !strings.HasPrefix(cm.key, "k-") {
				t.Errorf("Idempotency-Key = %q", cm.key)
			}
			var body map[string]any
			if err := json.Unmarshal([]byte(cm.body), &body); err != nil {
				t.Fatalf("body %q not JSON: %v", cm.body, err)
			}
			for field := range body {
				if !tc.wantFields[field] {
					t.Errorf("unexpected field %q in %q (omitempty violated)", field, cm.body)
				}
			}
			for field := range tc.wantFields {
				if _, ok := body[field]; !ok {
					t.Errorf("missing field %q in %q", field, cm.body)
				}
			}
			if tc.name == "reply" {
				if body["text"] != "please hurry" || body["attention_id"] != float64(9) || body["revision"] != float64(7) ||
					body["reply_source"] != "feishu" {
					t.Errorf("reply body = %v", body)
				}
			}
		})
	}
}

func TestReplySourcePreservesLegacyCommandAndSinglePost(t *testing.T) {
	command := Command{Text: "use this option", AttentionID: 9, Revision: 7}
	for name, call := range map[string]func(*Client) error{
		"Reply": func(c *Client) error { return c.Reply(t.Context(), "t-1", "stable-key", command) },
		"ReplyTask": func(c *Client) error {
			_, err := c.ReplyTask(t.Context(), "t-1", "stable-key", command)
			return err
		},
	} {
		for _, status := range []int{http.StatusOK, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("%s/%d", name, status), func(t *testing.T) {
				cm := &captureMutation{respond: func(w http.ResponseWriter, _ *http.Request, body string) {
					// Like older daemon handlers, this decoder accepts unknown fields.
					var legacy Command
					if err := json.Unmarshal([]byte(body), &legacy); err != nil || legacy != command {
						t.Errorf("legacy reply command = %+v, %v", legacy, err)
					}
					var wire map[string]any
					if err := json.Unmarshal([]byte(body), &wire); err != nil || wire["reply_source"] != "feishu" {
						t.Errorf("display metadata = %v, %v", wire, err)
					}
					w.WriteHeader(status)
				}}
				srv := httptest.NewServer(http.HandlerFunc(cm.handler))
				defer srv.Close()
				err := call(newNodeClient(t, srv))
				if status == http.StatusOK && err != nil {
					t.Fatalf("legacy handler: %v", err)
				}
				if status != http.StatusOK {
					var daemonErr *Error
					if !errors.As(err, &daemonErr) || daemonErr.Status != status {
						t.Fatalf("503 reply error = %v", err)
					}
				}
				cm.mu.Lock()
				defer cm.mu.Unlock()
				if cm.hits != 1 || cm.method != http.MethodPost || cm.path != "/api/v1/tasks/t-1/reply" || cm.key != "stable-key" {
					t.Errorf("calls = %d %s %s with key %q", cm.hits, cm.method, cm.path, cm.key)
				}
			})
		}
	}
}

func TestEmptyCommandSerialisesToEmptyObject(t *testing.T) {
	cm := &captureMutation{}
	srv := httptest.NewServer(http.HandlerFunc(cm.handler))
	defer srv.Close()

	c := newNodeClient(t, srv)
	if err := c.Steer(context.Background(), "t-1", "k", Command{}); err != nil {
		t.Fatalf("Steer: %v", err)
	}
	if cm.body != "{}" {
		t.Errorf("body = %q, want {}", cm.body)
	}
}

func TestMutationValidatedClientSide(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer srv.Close()

	c := newNodeClient(t, srv)
	err := c.Action(context.Background(), "t-1", "restart", "k", Command{Text: "x"})
	if !errors.Is(err, ErrUnsupportedAction) {
		t.Errorf("err = %v, want ErrUnsupportedAction", err)
	}
	err = c.Reply(context.Background(), "t-1", "", Command{Text: "x"})
	if !errors.Is(err, ErrMissingKey) {
		t.Errorf("err = %v, want ErrMissingKey", err)
	}
	err = c.Steer(context.Background(), "", "k", Command{Text: "x"})
	if !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("err = %v, want ErrInvalidArgument", err)
	}
	if hits != 0 {
		t.Errorf("hits = %d, want 0", hits)
	}
}

// CAS: the daemon 409s stale revisions; the client surfaces it as *Error so
// callers can distinguish conflicts and never retry blindly.
func TestMutationCASConflictIsTyped409(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		var cmd Command
		_ = json.NewDecoder(r.Body).Decode(&cmd)
		if cmd.Revision == 5 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"conflict","message":"state or configuration changed"}}`)
			return
		}
		fmt.Fprint(w, `{"task":{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
			"issue_number":1,"state":"running","depends_on":[],"steering":[],
			"review_rounds":0,"revision":9,
			"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z"}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)

	err := c.Steer(context.Background(), "t-1", "k-cas", Command{Text: "go", Revision: 6})
	if err != nil {
		t.Fatalf("Steer with fresh revision: %v", err)
	}

	err = c.Steer(context.Background(), "t-1", "k-cas-stale", Command{Text: "go", Revision: 5})
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T (%v), want *Error", err, err)
	}
	if apiErr.Status != http.StatusConflict || apiErr.Code != "conflict" {
		t.Errorf("apiErr = %+v, want 409/conflict", apiErr)
	}
	if hits != 2 {
		t.Errorf("hits = %d, want 2 (no client-side retry)", hits)
	}
}

// Idempotency: the daemon journals (key -> body); same key + same body replays
// with Idempotent-Replay:true, same key + different body conflicts with 409.
func TestMutationIdempotencyReplayAndConflict(t *testing.T) {
	var mu sync.Mutex
	journal := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("Idempotency-Key")
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		prev, seen := journal[key]
		if !seen {
			journal[key] = string(body)
		}
		mu.Unlock()
		if seen && prev != string(body) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"idempotency_key_conflict","message":"key was already used for a different request"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if seen {
			w.Header().Set("Idempotent-Replay", "true")
		}
		fmt.Fprint(w, `{"task":{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
			"issue_number":1,"state":"needs_input","depends_on":[],"steering":[],
			"review_rounds":0,"revision":5,
			"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z"}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	ctx := context.Background()

	// Stable key retried across a client restart replays cleanly.
	if err := c.Reply(ctx, "t-1", "feishu-reply-1", Command{Text: "the answer is blue", AttentionID: 9, Revision: 5}); err != nil {
		t.Fatalf("Reply 1: %v", err)
	}
	if err := c.Reply(ctx, "t-1", "feishu-reply-1", Command{Text: "the answer is blue", AttentionID: 9, Revision: 5}); err != nil {
		t.Fatalf("Reply replay: %v", err)
	}

	// Same key with a different payload must surface as a typed 409.
	err := c.Reply(ctx, "t-1", "feishu-reply-1", Command{Text: "actually make it red", AttentionID: 9, Revision: 5})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict || apiErr.Code != "idempotency_key_conflict" {
		t.Fatalf("err = %v (%T), want 409 idempotency_key_conflict", err, err)
	}
}

// Failure propagation: 5xx responses are typed errors and the client never
// retries a mutation on its own.
func TestMutationNoRetryOnServerError(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"internal_error","message":"internal error"}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	err := c.Reply(context.Background(), "t-1", "k", Command{Text: "x"})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError || apiErr.Code != "internal_error" {
		t.Fatalf("err = %v, want 500 internal_error", err)
	}
	if hits != 1 {
		t.Errorf("hits = %d, want exactly 1 (mutations are never retried)", hits)
	}
}

func TestNonJSONErrorBodyIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintf(w, "<html>%s</html>", strings.Repeat("x", 4096))
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.Snapshot(context.Background())
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T, want *Error", err)
	}
	if apiErr.Status != http.StatusBadGateway || apiErr.Code != "http_error" {
		t.Errorf("apiErr = %+v", apiErr)
	}
	if len([]rune(apiErr.Message)) > maxErrorSnippet {
		t.Errorf("message length %d not bounded", len([]rune(apiErr.Message)))
	}
}

// --- deadlines ---------------------------------------------------------------

func TestJSONRequestHasShortDeadlineByDefault(t *testing.T) {
	orig := defaultJSONTimeout
	defaultJSONTimeout = 30 * time.Millisecond
	t.Cleanup(func() { defaultJSONTimeout = orig })

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // stall past the client deadline
	}))
	defer srv.Close()
	defer close(release)

	c := newNodeClient(t, srv)
	_, err := c.NodeInfo(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

func TestJSONRequestKeepsCallerDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"node_id":"n","healthy":true,"repos":[],"slots":{"used":0,"capacity":0},"backends":{},"version":"1"}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The caller's (generous) deadline must be kept, not replaced by the
	// shorter default: even with a nanosecond default this succeeds.
	orig := defaultJSONTimeout
	defaultJSONTimeout = time.Nanosecond
	t.Cleanup(func() { defaultJSONTimeout = orig })
	if _, err := c.NodeInfo(ctx); err != nil {
		t.Fatalf("NodeInfo with caller deadline: %v", err)
	}
}

// --- redirects ----------------------------------------------------------------

func TestCrossOriginRedirectRejected(t *testing.T) {
	var evilHits int
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHits++
		if r.Header.Get("Authorization") != "" {
			t.Error("Authorization must never reach another origin")
		}
	}))
	defer evil.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requireBearer(t, r)
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.NodeInfo(context.Background())
	if err == nil {
		t.Fatal("cross-origin redirect must be rejected")
	}
	if !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Errorf("err = %v, want refusal mentioning cross-origin redirect", err)
	}
	if evilHits != 0 {
		t.Errorf("evil server saw %d requests, want 0", evilHits)
	}
}

func TestSameOriginRedirectKeepsAuth(t *testing.T) {
	var redirectedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/node/info" {
			requireBearer(t, r)
			http.Redirect(w, r, "/api/v1/node/info2", http.StatusFound)
			return
		}
		redirectedAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":[],"backends":{}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	if _, err := c.NodeInfo(context.Background()); err != nil {
		t.Fatalf("NodeInfo with same-origin redirect: %v", err)
	}
	if redirectedAuth != "Bearer "+testToken {
		t.Errorf("redirected Authorization = %q", redirectedAuth)
	}
}

// Reads keep the documented same-origin redirect behavior even for 307/308:
// keyless GETs are followed and keep auth; only mutations are no-follow.
func TestReadFollowsSameOrigin308(t *testing.T) {
	var redirectedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/node/info" {
			requireBearer(t, r)
			http.Redirect(w, r, "/api/v1/node/info2", http.StatusPermanentRedirect)
			return
		}
		redirectedAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":[],"backends":{}}`)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	if _, err := c.NodeInfo(context.Background()); err != nil {
		t.Fatalf("NodeInfo with same-origin 308: %v", err)
	}
	if redirectedAuth != "Bearer "+testToken {
		t.Errorf("redirected Authorization = %q", redirectedAuth)
	}
}

// Mutations never follow redirects: a 307/308 (same- or cross-origin) is
// surfaced as a typed error and exactly one request is sent — following a
// redirect could apply the same mutation twice.
func TestMutationRedirectNotFollowed(t *testing.T) {
	cases := []struct {
		name     string
		code     int
		location string
	}{
		{"307 same-origin", http.StatusTemporaryRedirect, "/api/v1/tasks/t-1/moved"},
		{"308 same-origin", http.StatusPermanentRedirect, "/api/v1/tasks/t-1/moved"},
		{"307 cross-origin", http.StatusTemporaryRedirect, "EVIL/steal"},
		{"308 cross-origin", http.StatusPermanentRedirect, "EVIL/steal"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var evilMu sync.Mutex
			var evilHits int
			var evilAuth string
			evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				evilMu.Lock()
				evilHits++
				evilAuth = r.Header.Get("Authorization")
				evilMu.Unlock()
			}))
			defer evil.Close()

			var hits int
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				requireBearer(t, r)
				http.Redirect(w, r, strings.ReplaceAll(tc.location, "EVIL", evil.URL), tc.code)
			}))
			defer srv.Close()

			c := newNodeClient(t, srv)
			err := c.Reply(context.Background(), "t-1", "k-redir", Command{Text: "x"})
			errMustNotLeakToken(t, err)
			var apiErr *Error
			if !errors.As(err, &apiErr) {
				t.Fatalf("err = %v (%T), want *Error", err, err)
			}
			if apiErr.Status != tc.code || apiErr.Code != "redirect_not_followed" {
				t.Errorf("apiErr = %+v, want status %d code redirect_not_followed", apiErr, tc.code)
			}
			if hits != 1 {
				t.Errorf("origin hits = %d, want exactly 1 (redirect must not be followed)", hits)
			}
			evilMu.Lock()
			defer evilMu.Unlock()
			if evilHits != 0 {
				t.Errorf("redirect target saw %d requests (Authorization %q), want 0", evilHits, evilAuth)
			}
		})
	}
}

// transportCapture records the wire facts the no-replay contract hinges on:
// whether the request body was rewindable (GetBody) and which idempotency
// key travelled with it.
type transportCapture struct {
	mu      sync.Mutex
	method  string
	getBody bool
	key     string
}

func (tc *transportCapture) RoundTrip(req *http.Request) (*http.Response, error) {
	tc.mu.Lock()
	tc.method, tc.getBody, tc.key = req.Method, req.GetBody != nil, req.Header.Get("Idempotency-Key")
	tc.mu.Unlock()
	body := `{"task":{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
		"issue_number":1,"state":"running","depends_on":[],"steering":[],
		"review_rounds":0,"revision":8,
		"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T03:04:05Z"}}`
	if req.URL.Path == "/api/v1/node/info" {
		body = `{"node_id":"node-a","version":"1","healthy":true,"repos":[],"slots":{"used":0,"capacity":1},"backends":{}}`
	}
	return &http.Response{
		Status:     "200 OK",
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

// Mutations keep the stable Idempotency-Key for daemon-side journaling but
// drop the rewindable body: net/http's transport would otherwise classify the
// request as replayable and silently re-POST it on a reused connection.
func TestMutationKeepsKeyButBodyNotRewindable(t *testing.T) {
	tc := &transportCapture{}
	c := New("node-a", "http://node.test", testToken, &http.Client{Transport: tc})

	task, err := c.ReplyTask(context.Background(), "t-1", "k-stable", Command{Text: "x"})
	if err != nil {
		t.Fatalf("ReplyTask: %v", err)
	}
	if task.ID != "t-1" {
		t.Errorf("task = %+v", task)
	}
	tc.mu.Lock()
	defer tc.mu.Unlock()
	if tc.method != http.MethodPost {
		t.Errorf("method = %q, want POST", tc.method)
	}
	if tc.key != "k-stable" {
		t.Errorf("Idempotency-Key = %q, want the stable key retained for daemon semantics", tc.key)
	}
	if tc.getBody {
		t.Error("GetBody set on mutation request: net/http could rewind and replay it on a reused connection")
	}
}

// --- Discover -----------------------------------------------------------------

// stubNode serves /api/v1/node/info with a canned payload.
func stubNode(t *testing.T, payload string) (*httptest.Server, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/node/info" {
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		requireBearer(t, r)
		fmt.Fprint(w, payload)
	}))
	return srv, srv.Close
}

func TestDiscoverBuildsLowercaseRoutingAcrossNodes(t *testing.T) {
	srvA, closeA := stubNode(t, `{"node_id":"node-a","version":"1","healthy":true,
		"slots":{"used":0,"capacity":4},"repos":["1b-Coach/MR-1b"],"backends":{}}`)
	defer closeA()
	srvB, closeB := stubNode(t, `{"node_id":"node-b","version":"1","healthy":true,
		"slots":{"used":1,"capacity":4},"repos":["ai-daming/ClickVibe","ai-daming/other"],"backends":{}}`)
	defer closeB()

	cA := New("node-a", srvA.URL, testToken, srvA.Client())
	cB := New("node-b", srvB.URL, testToken, srvB.Client())

	routing, err := Discover(context.Background(), map[string]*Client{"b": cB, "a": cA})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	want := map[string]string{
		"1b-coach/mr-1b":      "node-a",
		"ai-daming/clickvibe": "node-b",
		"ai-daming/other":     "node-b",
	}
	if len(routing) != len(want) {
		t.Fatalf("routing = %v", routing)
	}
	for repo, node := range want {
		c, ok := routing[repo]
		if !ok {
			t.Errorf("missing %q in routing", repo)
			continue
		}
		if c.ID() != node {
			t.Errorf("routing[%q] = node %q, want %q", repo, c.ID(), node)
		}
	}
}

func TestDiscoverRejectsConflictingOwnershipDeterministically(t *testing.T) {
	srvA, closeA := stubNode(t, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":["o/dup","o/a"],"backends":{}}`)
	defer closeA()
	srvB, closeB := stubNode(t, `{"node_id":"node-b","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":["O/DUP","o/b"],"backends":{}}`)
	defer closeB()

	build := func() map[string]*Client {
		return map[string]*Client{
			"node-b": New("node-b", srvB.URL, testToken, srvB.Client()),
			"node-a": New("node-a", srvA.URL, testToken, srvA.Client()),
		}
	}

	var firstMsg string
	for i := 0; i < 2; i++ {
		routing, err := Discover(context.Background(), build())
		if err == nil {
			t.Fatalf("run %d: Discover succeeded with routing %v", i, routing)
		}
		if !errors.Is(err, ErrRepoOwnership) {
			t.Fatalf("run %d: err = %v, want ErrRepoOwnership", i, err)
		}
		if !strings.Contains(err.Error(), `"o/dup"`) || !strings.Contains(err.Error(), `"node-a"`) || !strings.Contains(err.Error(), `"node-b"`) {
			t.Fatalf("run %d: err = %v, want deterministic node/repo names", i, err)
		}
		if i == 0 {
			firstMsg = err.Error()
		} else if firstMsg != err.Error() {
			t.Fatalf("nondeterministic error:\n %q\n %q", firstMsg, err.Error())
		}
	}
}

func TestDiscoverRejectsNodeIDMismatch(t *testing.T) {
	srv, closeSrv := stubNode(t, `{"node_id":"someone-else","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":["o/r"],"backends":{}}`)
	defer closeSrv()

	c := New("node-a", srv.URL, testToken, srv.Client())
	_, err := Discover(context.Background(), map[string]*Client{"node-a": c})
	if !errors.Is(err, ErrNodeMismatch) {
		t.Fatalf("err = %v, want ErrNodeMismatch", err)
	}
	if !strings.Contains(err.Error(), "someone-else") {
		t.Errorf("err = %v, want reported node id in message", err)
	}
}

func TestDiscoverRejectsMalformedRepo(t *testing.T) {
	srv, closeSrv := stubNode(t, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":["justname"],"backends":{}}`)
	defer closeSrv()

	c := New("node-a", srv.URL, testToken, srv.Client())
	_, err := Discover(context.Background(), map[string]*Client{"node-a": c})
	if !errors.Is(err, ErrInvalidRepo) {
		t.Fatalf("err = %v, want ErrInvalidRepo", err)
	}
}

func TestDiscoverPropagatesNodeFailureDeterministically(t *testing.T) {
	srvA, closeA := stubNode(t, `{"node_id":"node-a","version":"1","healthy":true,"slots":{"used":0,"capacity":1},"repos":["o/a"],"backends":{}}`)
	defer closeA()
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"internal_error","message":"internal error"}}`)
	}))
	defer srvB.Close()

	build := func() map[string]*Client {
		return map[string]*Client{
			"node-a": New("node-a", srvA.URL, testToken, srvA.Client()),
			"node-b": New("node-b", srvB.URL, testToken, srvB.Client()),
		}
	}
	var firstMsg string
	for i := 0; i < 2; i++ {
		_, err := Discover(context.Background(), build())
		if err == nil {
			t.Fatal("Discover must fail when a node fails")
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
			t.Fatalf("err = %v, want wrapped 500", err)
		}
		if !strings.Contains(err.Error(), `"node-b"`) {
			t.Fatalf("err = %v, want failing node named", err)
		}
		if i == 0 {
			firstMsg = err.Error()
		} else if firstMsg != err.Error() {
			t.Fatal("nondeterministic discovery failure")
		}
	}
}

func TestDiscoverNilClientAndEmptyMap(t *testing.T) {
	if routing, err := Discover(context.Background(), nil); err != nil || len(routing) != 0 {
		t.Fatalf("Discover(nil) = %v, %v", routing, err)
	}
	_, err := Discover(context.Background(), map[string]*Client{"x": nil})
	if err == nil || !strings.Contains(err.Error(), "nil client") {
		t.Fatalf("err = %v, want nil client rejection", err)
	}
}

// --- task envelope mutations (ReplyTask / SteerTask / ActionTask) ------------

// The *Task variants decode the daemon's {task: ...} success envelope with
// exactly one POST: no retry, no follow-up GET back-fill.
func TestReplySteerActionTaskDecodeEnvelope(t *testing.T) {
	envelope := `{"task":{"id":"t-1","issue_key":"o/r#1","repo":"o/r","title":"x",
		"issue_number":1,"state":"queued","depends_on":[],"steering":[],
		"review_rounds":1,"revision":12,
		"created_at":"2025-01-02T03:04:05Z","updated_at":"2025-01-02T04:05:06Z"}}`
	cases := []struct {
		name     string
		call     func(c *Client) (Task, error)
		wantPath string
	}{
		{
			name: "reply task",
			call: func(c *Client) (Task, error) {
				return c.ReplyTask(context.Background(), "t-1", "k-reply", Command{Text: "done"})
			},
			wantPath: "/api/v1/tasks/t-1/reply",
		},
		{
			name: "steer task",
			call: func(c *Client) (Task, error) {
				return c.SteerTask(context.Background(), "t-1", "k-steer", Command{Text: "go"})
			},
			wantPath: "/api/v1/tasks/t-1/steer",
		},
		{
			name: "action task approve_merge",
			call: func(c *Client) (Task, error) {
				return c.ActionTask(context.Background(), "t-1", "approve_merge", "k-merge", Command{AttentionID: 9, Revision: 7})
			},
			wantPath: "/api/v1/tasks/t-1/actions/approve_merge",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits int
			var gotMethod, gotPath, gotKey string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits++
				gotMethod, gotPath = r.Method, r.URL.Path
				gotKey = r.Header.Get("Idempotency-Key")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, envelope)
			}))
			defer srv.Close()

			task, err := tc.call(newNodeClient(t, srv))
			if err != nil {
				t.Fatalf("call: %v", err)
			}
			if hits != 1 {
				t.Errorf("hits = %d, want exactly 1 POST", hits)
			}
			if gotMethod != http.MethodPost || gotPath != tc.wantPath {
				t.Errorf("request = %s %s, want POST %s", gotMethod, gotPath, tc.wantPath)
			}
			if gotKey == "" {
				t.Error("Idempotency-Key header missing")
			}
			if task.ID != "t-1" || task.State != "queued" || task.Repo != "o/r" || task.Revision != 12 {
				t.Errorf("decoded task = %+v", task)
			}
			if task.IssueNumber != 1 || task.ReviewRounds != 1 {
				t.Errorf("decoded task numbers = %+v", task)
			}
		})
	}
}

// Empty successful responses (and envelopes without a task object) must
// yield the zero Task and nil error — never a decode failure: the mutation
// itself already succeeded and is journalled server-side.
func TestTaskMethodsTolerateEmptySuccessResponses(t *testing.T) {
	responses := []string{"", "   ", "{}", `{"task":null}`}
	for _, body := range responses {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, body)
		}))
		c := newNodeClient(t, srv)
		task, err := c.ReplyTask(context.Background(), "t-1", "k", Command{Text: "x"})
		if err != nil || task.ID != "" || task.State != "" {
			t.Errorf("ReplyTask body %q: task = %+v, err = %v; want zero Task, nil", body, task, err)
		}
		task, err = c.SteerTask(context.Background(), "t-1", "k", Command{Text: "x"})
		if err != nil || task.ID != "" {
			t.Errorf("SteerTask body %q: task = %+v, err = %v; want zero Task, nil", body, task, err)
		}
		task, err = c.ActionTask(context.Background(), "t-1", "resume", "k", Command{})
		if err != nil || task.ID != "" {
			t.Errorf("ActionTask body %q: task = %+v, err = %v; want zero Task, nil", body, task, err)
		}
		srv.Close()
	}
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (f testRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Failures stay typed single-POST failures: exactly one request, no retry,
// no follow-up GET; client-side validation never hits the wire.
func TestTaskMethodsFailWithSingleRequest(t *testing.T) {
	var hits int
	c := New("node-a", "http://node.test", testToken, &http.Client{
		Transport: testRoundTripper(func(r *http.Request) (*http.Response, error) {
			hits++
			if r.Method != http.MethodPost {
				t.Fatalf("unexpected method %q", r.Method)
			}
			_ = r.Body.Close()
			return &http.Response{
				StatusCode: http.StatusConflict,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"conflict","message":"state changed"}}`)),
			}, nil
		}),
	})
	_, err := c.ReplyTask(context.Background(), "t-1", "k", Command{Text: "x"})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("ReplyTask err = %v, want typed 409", err)
	}
	_, err = c.ActionTask(context.Background(), "t-1", "resume", "k", Command{})
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("ActionTask err = %v, want typed 409", err)
	}
	if hits != 2 {
		t.Errorf("hits = %d, want exactly one request per failed call", hits)
	}

	// Client-side rejections: no request at all.
	before := hits
	if _, err := c.ActionTask(context.Background(), "t-1", "restart", "k", Command{}); !errors.Is(err, ErrUnsupportedAction) {
		t.Errorf("ActionTask bad action err = %v, want ErrUnsupportedAction", err)
	}
	if _, err := c.ReplyTask(context.Background(), "", "k", Command{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("ReplyTask empty id err = %v, want ErrInvalidArgument", err)
	}
	if _, err := c.SteerTask(context.Background(), "t-1", "", Command{}); !errors.Is(err, ErrMissingKey) {
		t.Errorf("SteerTask empty key err = %v, want ErrMissingKey", err)
	}
	if hits != before {
		t.Errorf("hits = %d, want unchanged (client-side rejections only)", hits)
	}
}

// --- NodeInfo optional slot metadata -----------------------------------------

// Slots and Draining decode when present; absent fields stay nil so callers
// can reserve unknown from zero.
func TestNodeInfoSlotsAndDrainingDecoded(t *testing.T) {
	cases := []struct {
		name         string
		payload      string
		wantSlots    bool
		wantUsed     int
		wantCapacity int
		wantDraining bool // tri-state below
		drainingSet  bool
	}{
		{
			name: "full contract payload",
			payload: `{"node_id":"n","version":"1","healthy":true,
				"slots":{"used":2,"capacity":8},"draining":false,"repos":[],"backends":{}}`,
			wantSlots: true, wantUsed: 2, wantCapacity: 8, drainingSet: true,
		},
		{
			name: "draining node reports zero capacity",
			payload: `{"node_id":"n","version":"1","healthy":true,
				"slots":{"used":0,"capacity":0},"draining":true,"repos":[],"backends":{}}`,
			wantSlots: true, wantUsed: 0, wantCapacity: 0, wantDraining: true, drainingSet: true,
		},
		{
			name:    "older daemon without slots or draining",
			payload: `{"node_id":"n","version":"1","healthy":true,"repos":[],"backends":{}}`,
		},
		{
			payload:      `{"node_id":"n","version":"1","healthy":true,"slots":{"used":3},"repos":[],"backends":{}}`,
			name:         "partial slots object",
			wantSlots:    true,
			wantUsed:     3,
			wantCapacity: -1, // absent → unknown (nil), not zero
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tc.payload)
			}))
			defer srv.Close()

			info, err := newNodeClient(t, srv).NodeInfo(context.Background())
			if err != nil {
				t.Fatalf("NodeInfo: %v", err)
			}
			if tc.wantSlots {
				if info.Slots == nil {
					t.Fatal("Slots = nil, want decoded")
				}
				if info.Slots.Used == nil || *info.Slots.Used != tc.wantUsed {
					t.Errorf("Slots.Used = %v, want %d", info.Slots.Used, tc.wantUsed)
				}
				if tc.wantCapacity == -1 {
					if info.Slots.Capacity != nil {
						t.Errorf("Slots.Capacity = %d, want nil (unknown, not zero)", *info.Slots.Capacity)
					}
				} else if info.Slots.Capacity == nil || *info.Slots.Capacity != tc.wantCapacity {
					t.Errorf("Slots.Capacity = %v, want %d", info.Slots.Capacity, tc.wantCapacity)
				}
			} else if info.Slots != nil {
				t.Errorf("Slots = %+v, want nil (unknown)", info.Slots)
			}
			if !tc.drainingSet {
				if info.Draining != nil {
					t.Errorf("Draining = %v, want nil (unknown)", *info.Draining)
				}
			} else if info.Draining == nil || *info.Draining != tc.wantDraining {
				t.Errorf("Draining = %v, want %v", info.Draining, tc.wantDraining)
			}
		})
	}
}

// --- error surface: single-line, bounded, redacted ---------------------------

// Daemon JSON error messages are surfaced single-line, bounded and with the
// configured token plus common credential formats redacted.
func TestJSONErrorMessageSanitized(t *testing.T) {
	message := "boom\n" + testToken + " leaked\nbearer  abc.def-ghi_jkl\npat ghp_4wkR9v2zzAa1Bb2Cc3Dd4Ee5Ff6Gg7Hh8Ii done\n" + strings.Repeat("pad ", 400)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"code":"internal_error","message":%s}}`, mustJSON(t, message))
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.Snapshot(context.Background())
	errMustNotLeakToken(t, err)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want typed 500", err)
	}
	msg := apiErr.Message
	if strings.ContainsAny(msg, "\n\r\t") {
		t.Errorf("message is not single-line: %q", msg)
	}
	if len([]rune(msg)) > maxErrorMessage {
		t.Errorf("message length %d exceeds bound %d", len([]rune(msg)), maxErrorMessage)
	}
	if strings.Contains(msg, "ghp_") {
		t.Errorf("GitHub PAT not redacted: %q", msg)
	}
	if !strings.Contains(msg, "Bearer "+"[REDACTED]") {
		t.Errorf("bearer credential not redacted: %q", msg)
	}
	if !strings.Contains(msg, "[REDACTED]") {
		t.Errorf("expected at least one [REDACTED] marker: %q", msg)
	}
}

// Non-JSON error snippets go through the same sanitization gate.
func TestNonJSONErrorSnippetSanitized(t *testing.T) {
	html := "<html>\n" + testToken + "\nkey=AKIAIOSFODNN7EXAMPLE\npassword=hunter2\n" + strings.Repeat("x", 4096) + "</html>"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprint(w, html)
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.Snapshot(context.Background())
	errMustNotLeakToken(t, err)
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %T, want *Error", err)
	}
	msg := apiErr.Message
	if strings.ContainsAny(msg, "\n\r") {
		t.Errorf("snippet is not single-line: %q", msg)
	}
	if len([]rune(msg)) > maxErrorSnippet {
		t.Errorf("snippet length %d exceeds bound %d", len([]rune(msg)), maxErrorSnippet)
	}
	if strings.Contains(msg, testToken) || strings.Contains(msg, "AKIAIOSFODNN7EXAMPLE") || strings.Contains(msg, "hunter2") {
		t.Errorf("credentials not redacted: %q", msg)
	}
	if !strings.Contains(msg, "password="+"[REDACTED]") {
		t.Errorf("password= pair not redacted: %q", msg)
	}
}

// The daemon-provided error code goes through the same sanitization gate as
// the message: bounded, single-line, credentials redacted, with truncation
// keeping an ellipsis so cut diagnostics stay recognizable.
func TestErrorCodeBoundedAndSanitized(t *testing.T) {
	code := "internal\nerror " + testToken + " bearer abcdef123456ghi " + strings.Repeat("c", 200)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, `{"error":{"code":%s,"message":"boom"}}`, mustJSON(t, code))
	}))
	defer srv.Close()

	c := newNodeClient(t, srv)
	_, err := c.Snapshot(context.Background())
	errMustNotLeakToken(t, err)
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want typed 500", err)
	}
	if len([]rune(apiErr.Code)) > maxErrorCode {
		t.Errorf("code length %d exceeds bound %d", len([]rune(apiErr.Code)), maxErrorCode)
	}
	if strings.ContainsAny(apiErr.Code, "\n\r\t") {
		t.Errorf("code is not single-line: %q", apiErr.Code)
	}
	if strings.Contains(apiErr.Code, testToken) || strings.Contains(apiErr.Code, "abcdef123456ghi") {
		t.Errorf("credentials not redacted from code: %q", apiErr.Code)
	}
	if !strings.HasPrefix(apiErr.Code, "internal error") {
		t.Errorf("diagnostic prefix dropped from code: %q", apiErr.Code)
	}
	if !strings.HasSuffix(apiErr.Code, "…") {
		t.Errorf("truncated code lost its ellipsis: %q", apiErr.Code)
	}
	if apiErr.Message != "boom" {
		t.Errorf("message = %q, want daemon message kept", apiErr.Message)
	}
}

// Overlapping credential renderings ("Authorization: Bearer ...", compact
// "Bearer:..."/"Bearer=..." forms, JSON-quoted headers, and bearer values
// nested inside key=value pairs) must all redact the token value: the bearer
// rule consumes the credential before the key=value rule can match it only
// partially and leak the remainder.
func TestBearerOverlapFormatsRedacted(t *testing.T) {
	secret := "abc.defGHI123456"
	snippets := []string{
		"Authorization: Bearer " + secret,
		"authorization: bearer " + secret,
		"Authorization:Bearer " + secret,
		"AUTHORIZATION: BEARER " + secret,
		`"Authorization": "Bearer ` + secret + `"`,
		"Authorization: Bearer\t" + secret,
		"Bearer:" + secret,
		"bearer=" + secret,
		"token=Bearer " + secret,
		"key='Bearer " + secret + "'",
	}
	for _, s := range snippets {
		got := sanitizeErrorText("", s, maxErrorMessage)
		if strings.Contains(got, secret) {
			t.Errorf("credential leaked for %q → %q", s, got)
		}
		if !strings.Contains(got, redactedPlaceholder) {
			t.Errorf("no redaction marker for %q → %q", s, got)
		}
	}
}

// mustJSON encodes v as a compact JSON string for embedding in a payload.
func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

func TestValidCursorForms(t *testing.T) {
	valid := []string{"0", "1", "42", "9223372036854775807"}
	invalid := []string{"", "-1", "+5", "1.0", "12x", " 7", "99999999999999999999"}
	for _, s := range valid {
		if !validCursor(s) {
			t.Errorf("validCursor(%q) = false, want true", s)
		}
	}
	for _, s := range invalid {
		if validCursor(s) {
			t.Errorf("validCursor(%q) = true, want false", s)
		}
	}
}

func TestActionConflictSummaryRedactsAndDistinguishesKeyReuse(t *testing.T) {
	client := New("node-a", "http://node.test", testToken, nil)
	for _, code := range []string{"conflict", "idempotency_key_conflict"} {
		t.Run(code, func(t *testing.T) {
			reason := "state mismatch\n" + testToken + " " + strings.Repeat("x", 800)
			body := []byte(fmt.Sprintf(`{"error":{"code":%q,"message":%q}}`, code, reason))
			err := client.decodeErrorResponse(http.StatusConflict, body)
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.IsIdempotencyConflict() != (code == "idempotency_key_conflict") {
				t.Fatalf("unexpected conflict classification: %v", err)
			}
			summary := client.ErrorSummary(err)
			if apiErr.Code != code || !strings.Contains(summary, "state mismatch [REDACTED]") ||
				strings.ContainsAny(summary, "\n\r") || strings.Contains(summary, testToken) ||
				len([]rune(apiErr.Message)) != maxErrorMessage || !strings.HasSuffix(apiErr.Message, "…") {
				t.Fatalf("unexpected redacted conflict summary: %q", summary)
			}
		})
	}
	if summary := client.ErrorSummary(errors.New("transport lost response\n" + testToken)); summary != "transport lost response [REDACTED]" {
		t.Fatalf("transport error summary = %q", summary)
	}
}
