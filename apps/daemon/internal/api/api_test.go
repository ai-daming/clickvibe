package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func openStore(t *testing.T, retention int) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), retention)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func request(h http.Handler, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req)
	return response
}

func requireCode(t *testing.T, response *httptest.ResponseRecorder, expected int) {
	t.Helper()
	if response.Code != expected {
		t.Fatalf("status = %d, want %d, body = %s", response.Code, expected, response.Body)
	}
}

func insertTask(t *testing.T, db *store.Store) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, "example/project", now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, "example/project", now, []store.Task{{
		IssueKey: "example/project#1", Repo: "example/project", IssueNumber: 1,
		Title: "test issue", State: store.Running, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	tasks, _, err := db.Tasks(ctx, store.Filter{})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("fixture tasks = %v, err = %v", tasks, err)
	}
	return tasks[0]
}

func TestAuthActionReplayAndSnapshot(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	applies := 0
	h := New(Options{Store: db, Token: "test-token", NodeID: "node-1", MaxConcurrentTasks: 2,
		ApplyAction: func(_ context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			task, err := tx.Task(id)
			if err != nil {
				return task, err
			}
			if action != "steer" {
				return store.Task{}, store.ErrConflict
			}
			var body struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(raw, &body); err != nil || body.Text == "" {
				return store.Task{}, ErrInvalid
			}
			task.Steering = append(task.Steering, body.Text)
			applies++
			err = tx.SaveTask(&task)
			return task, err
		},
	})

	for _, token := range []string{"", "Bearer wrong"} {
		resp := request(h, "GET", "/api/v1/node/info", "", map[string]string{"Authorization": token})
		requireCode(t, resp, 401)
	}
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "steer-1"}
	node := request(h, "GET", "/api/v1/node/info", "", headers)
	requireCode(t, node, 200)
	if !strings.Contains(node.Body.String(), `"capacity":2`) {
		t.Fatalf("node slot capacity missing: %s", node.Body)
	}
	path := "/api/v1/tasks/" + task.ID + "/steer"
	for range 2 {
		resp := request(h, "POST", path, `{"text":"use the existing implementation"}`, headers)
		requireCode(t, resp, 200)
	}
	replay := request(h, "POST", path, `{"text":"use the existing implementation"}`, headers)
	if replay.Header().Get("Idempotent-Replay") != "true" || applies != 1 {
		t.Fatalf("idempotency: response header %q, apply calls %d", replay.Header().Get("Idempotent-Replay"), applies)
	}
	requireCode(t, request(h, "POST", path, `{"text":"different"}`, headers), 409)
	requireCode(t, request(h, "POST", "/api/v1/tasks/"+task.ID+"/actions/approve_merge", "", map[string]string{"Authorization": "Bearer test-token"}), 409)
	requireCode(t, request(h, "POST", "/api/v1/tasks/no-such-task/steer", `{"text":"unknown task"}`, headersWithoutKey(headers)), 404)
	detail := request(h, "GET", "/api/v1/tasks/"+task.ID, "", headers)
	requireCode(t, detail, 200)
	if !strings.Contains(detail.Body.String(), `"attention":null`) || !strings.Contains(detail.Body.String(), `"runs":[]`) {
		t.Fatalf("task detail omitted empty attention/runs distinction: %s", detail.Body)
	}
	list := request(h, "GET", "/api/v1/tasks?repo=example/project&state=running&needs_attention=false", "", headers)
	requireCode(t, list, 200)
	if !strings.Contains(list.Body.String(), `"stream_cursor":"2"`) || !strings.Contains(list.Body.String(), task.ID) {
		t.Fatalf("snapshot lacks expected task/event boundary: %s", list.Body)
	}
}

func headersWithoutKey(headers map[string]string) map[string]string {
	return map[string]string{"Authorization": headers["Authorization"]}
}

func TestRepoConfigAndScan(t *testing.T) {
	db := openStore(t, 20)
	repo := config.Repo{Repo: "example/project", GHConfigDir: "/private/credentials", RequiredLabel: "ready"}
	var scans []string
	ctx := context.Background()

	h := New(Options{Store: db, Token: "test-token",
		Repo: func(_ context.Context, ref string) (config.Repo, string, error) {
			if ref != repo.Repo {
				return config.Repo{}, "", store.ErrNotFound
			}
			override, err := db.Override(ctx, ref)
			if err == store.ErrNotFound {
				return repo, `"base"`, nil
			}
			return repo, override.ETag, err
		},
		UpdateRepo: func(_ context.Context, tx *store.Tx, ref, tag string, data []byte) (config.Repo, string, error) {
			if ref != repo.Repo {
				return config.Repo{}, "", store.ErrNotFound
			}
			if tag != `"base"` {
				return config.Repo{}, "", store.ErrConflict
			}
			const nextTag = `"next"`
			return repo, nextTag, tx.PutOverride(ref, "", store.Override{Payload: data, ETag: nextTag})
		},
		RequestScan: func(repo string) { scans = append(scans, repo) },
	})
	headers := map[string]string{"Authorization": "Bearer test-token"}
	path := "/api/v1/repos/example/project/config"
	get := request(h, "GET", path, "", headers)
	requireCode(t, get, 200)
	if get.Header().Get("ETag") != `"base"` || strings.Contains(get.Body.String(), "credentials") {
		t.Fatalf("GET ETag or projection invalid: %v %s", get.Header(), get.Body)
	}
	if !strings.Contains(get.Body.String(), `"required_label":"ready"`) ||
		!strings.Contains(get.Body.String(), `"github_comment_feedback":false`) {
		t.Fatalf("GET omitted required label or disabled feedback: %s", get.Body)
	}
	headers["Idempotency-Key"] = "config-1"
	headers["If-Match"] = `"base"`
	for range 2 {
		put := request(h, "PUT", path, `{"merge_policy":"manual"}`, headers)
		requireCode(t, put, 200)
		if put.Header().Get("ETag") != `"next"` {
			t.Fatalf("GET new ETag missing: %v", put.Header())
		}
	}
	delete(headers, "Idempotency-Key")
	requireCode(t, request(h, "PUT", path, `{"enabled":false}`, headers), 409)

	headers["Idempotency-Key"] = "scan-1"
	delete(headers, "If-Match")
	for range 2 {
		requireCode(t, request(h, "POST", "/api/v1/discovery/scan", `{"repo":"example/project"}`, headers), 202)
	}
	if len(scans) != 1 || scans[0] != repo.Repo {
		t.Fatalf("scan triggers = %v", scans)
	}
	requireCode(t, request(h, "POST", "/api/v1/discovery/scan", `{"repo":"example/missing"}`, headersWithoutKey(headers)), 404)
}

func TestSSEReplayAndResync(t *testing.T) {
	db := openStore(t, 3)
	ctx := context.Background()
	for i := 1; i <= 5; i++ {
		if err := db.AppendEvent(ctx, "wave.progress", "", map[string]int{"wave_index": i}); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewServer(New(Options{Store: db, Token: "test-token"}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second
	open := func(after, lastEventID string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("GET", server.URL+"/api/v1/events/stream?after="+after, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer test-token")
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	stale := open("1", "")
	body, err := io.ReadAll(stale.Body)
	stale.Body.Close()
	if err != nil || !strings.Contains(string(body), "event: resync") || !strings.Contains(string(body), `"stream_cursor":"5"`) {
		t.Fatalf("resync body = %q, err = %v", body, err)
	}
	stream := open("1", "4")
	defer stream.Body.Close()
	if stream.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("invalid SSE content type: %q", stream.Header.Get("Content-Type"))
	}
	var frame strings.Builder
	scanner := bufio.NewScanner(stream.Body)
	for scanner.Scan() {
		frame.WriteString(scanner.Text() + "\n")
		if strings.HasPrefix(scanner.Text(), "data: ") {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"id: 5", "event: wave.progress", `data: {"wave_index":5}`} {
		if !strings.Contains(frame.String(), expected) {
			t.Fatalf("replay lacks %q:\n%s", expected, frame.String())
		}
	}
}

func TestManualApprovalReplaysWithoutAnotherTransition(t *testing.T) {
	db := openStore(t, 20)
	ctx := context.Background()
	task := insertTask(t, db)
	task, err := db.UpdateTask(ctx, task.ID, task.State, func(task *store.Task) error {
		task.ReviewedSHA = "reviewed-head"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	att := store.Attention{Kind: hitl.KindReadyToMerge, Prompt: "Approve the PR?"}
	if err := (hitl.ControlAPI{Store: db}).Notify(ctx, att, task); err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Token: "test-token",
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			task, err := hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, raw)
			if errors.Is(err, hitl.ErrInvalid) {
				return store.Task{}, ErrInvalid
			}
			return task, err
		},
	})
	path := "/api/v1/tasks/" + task.ID + "/actions/approve_merge"
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "merge-approval"}
	first := request(h, "POST", path, "", headers)
	requireCode(t, first, 200)
	replayed := request(h, "POST", path, "", headers)
	requireCode(t, replayed, 200)
	if replayed.Header().Get("Idempotent-Replay") != "true" || first.Body.String() != replayed.Body.String() {
		t.Fatalf("expected the stored approval result, got %v %s", replayed.Header(), replayed.Body)
	}
	requireCode(t, request(h, "POST", path, "", headersWithoutKey(headers)), 409)
	queued, err := db.Task(ctx, task.ID)
	if err != nil || queued.State != store.Queued || queued.ResumeState != store.Merging || queued.ApprovedSHA != task.ReviewedSHA {
		t.Fatalf("unexpected approval result: %+v, error=%v", queued, err)
	}
	if slots, err := db.ActiveCount(ctx); err != nil || slots != 0 {
		t.Fatalf("approval must wait for scheduler slot: slots=%d error=%v", slots, err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok || claimed.ID != task.ID || claimed.State != store.Merging {
		t.Fatalf("approved task was not claimed for merging: %+v ok=%v error=%v", claimed, ok, err)
	}
}

func TestQueuedCancelRejectsSchedulerClaimThroughHTTP(t *testing.T) {
	db := openStore(t, 20)
	ctx := context.Background()
	task := insertTask(t, db)
	task, err := db.UpdateTask(ctx, task.ID, store.Running, func(task *store.Task) error {
		task.State = store.Queued
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	h := New(Options{Store: db, Token: "test-token",
		ApplyAction: func(ctx context.Context, tx *store.Tx, id, action string, raw []byte) (store.Task, error) {
			return hitl.Apply(ctx, tx, id, action, hitl.ChannelControlAPI, raw)
		},
	})
	path := "/api/v1/tasks/" + task.ID
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "queued-cancel"}
	detail := request(h, "GET", path, "", headers)
	requireCode(t, detail, http.StatusOK)
	var observed taskDetail
	if err := json.Unmarshal(detail.Body.Bytes(), &observed); err != nil {
		t.Fatal(err)
	}
	if observed.Revision <= 0 || observed.State != store.Queued || observed.Runs == nil || len(observed.Runs) != 0 {
		t.Fatalf("expected queued read with positive revision and empty runs: %+v", observed)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{task.Repo})
	if err != nil || !ok || claimed.ID != task.ID || claimed.State != store.Running {
		t.Fatalf("scheduler claim = %+v, %v, %v", claimed, ok, err)
	}
	body, err := json.Marshal(map[string]int64{"revision": observed.Revision})
	if err != nil {
		t.Fatal(err)
	}
	resp := request(h, "POST", path+"/actions/cancel", string(body), headers)
	requireCode(t, resp, http.StatusConflict)
	if !strings.Contains(resp.Body.String(), `"code":"conflict"`) {
		t.Fatalf("expected state conflict: %s", resp.Body)
	}
	current, err := db.Task(ctx, task.ID)
	if err != nil || current.State != store.Running || current.Revision != claimed.Revision {
		t.Fatalf("guarded cancel changed claimed task: %+v, %v", current, err)
	}
	requireCode(t, request(h, "POST", path+"/actions/cancel", "{}", headersWithoutKey(headers)), http.StatusOK)
	current, err = db.Task(ctx, task.ID)
	if err != nil || current.State != store.Cancelled {
		t.Fatalf("bare cancel did not cancel running task: %+v, %v", current, err)
	}
}
