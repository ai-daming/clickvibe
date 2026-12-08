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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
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

func TestAPIRouting(t *testing.T) {
	h := New(Options{Token: "test-token"})
	for _, path := range []string{"/api", "/api/", "/api/v1/does-not-exist", "/api/v1/does-not-exist/"} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodHead} {
			t.Run(method+" "+path, func(t *testing.T) {
				rec := request(h, method, path, "", nil)
				requireAPIError(t, rec, http.StatusNotFound, "not_found", "resource not found")
			})
		}
	}

	known := "/api/v1/tasks/task-id/actors"
	rec := request(h, http.MethodPost, known, "", nil)
	requireCode(t, rec, http.StatusMethodNotAllowed)
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Errorf("Allow = %q, want GET, HEAD", allow)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := request(h, method, known, "", nil)
		requireAPIError(t, rec, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
	}
}

func TestAPIRoutingPreservesSSEFlush(t *testing.T) {
	db := openStore(t, 1)
	for range 3 {
		if err := db.AppendEvent(t.Context(), "wave.progress", "", nil); err != nil {
			t.Fatal(err)
		}
	}
	h := New(Options{Store: db, Token: "test-token"})
	rec := request(h, http.MethodGet, "/api/v1/events/stream?after=1", "", map[string]string{"Authorization": authHeader})
	requireCode(t, rec, http.StatusOK)
	if rec.Header().Get("Content-Type") != "text/event-stream" || !rec.Flushed ||
		!strings.Contains(rec.Body.String(), "event: resync") {
		t.Fatalf("SSE response headers = %v, flushed = %t, body = %q", rec.Header(), rec.Flushed, rec.Body)
	}
}

func requireAPIError(t *testing.T, rec *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	requireCode(t, rec, status)
	if contentType := rec.Header().Get("Content-Type"); contentType != "application/json" {
		t.Fatalf("Content-Type = %q", contentType)
	}
	want := `{"error":{"code":` + strconv.Quote(code) + `,"message":` + strconv.Quote(message) + `}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("error body = %s, want %s", got, want)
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

func TestRepoConfigETagPreconditions(t *testing.T) {
	db := openStore(t, 20)
	ctx := t.Context()
	cfg, err := config.Parse([]byte(`{"node_id":"api-etag-test","state_dir":"state","repos":[{"repo":"acme/example"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	repos := service.Repos{Config: cfg, Store: db}
	updates := 0
	h := New(Options{Store: db, Token: "test-token",
		Repo: repos.Get,
		UpdateRepo: func(ctx context.Context, tx *store.Tx, name, expected string, payload []byte) (config.Repo, string, error) {
			updates++
			return repos.Update(ctx, tx, name, expected, payload)
		},
	})
	path := "/api/v1/repos/acme/example/config"
	auth := map[string]string{"Authorization": "Bearer test-token"}
	generatedTag := regexp.MustCompile(`^"[0-9a-f]{64}"$`)
	requireRepoConfig := func(rec *httptest.ResponseRecorder, label string) string {
		t.Helper()
		requireCode(t, rec, http.StatusOK)
		var doc struct {
			Repo   string `json:"repo"`
			ETag   string `json:"etag"`
			Config struct {
				RequiredLabel string `json:"required_label"`
			} `json:"config"`
		}
		etag := rec.Header().Get("ETag")
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil ||
			!generatedTag.MatchString(etag) || doc.ETag != etag ||
			doc.Repo != "acme/example" || doc.Config.RequiredLabel != label {
			t.Fatalf("repo config response ETag = %q, body = %s, err = %v", etag, rec.Body, err)
		}
		return etag
	}

	baseTag := requireRepoConfig(request(h, "GET", path, "", auth), "")
	headers := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "etag-put-1", "If-Match": baseTag}
	first := request(h, "PUT", path, `{"required_label":"ready"}`, headers)
	putTag := requireRepoConfig(first, "ready")
	if putTag == baseTag {
		t.Fatalf("first PUT reused base ETag %q", baseTag)
	}
	replay := request(h, "PUT", path, `{"required_label":"ready"}`, headers)
	requireCode(t, replay, 200)
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Header().Get("ETag") != putTag ||
		replay.Body.String() != first.Body.String() || updates != 1 {
		t.Fatalf("idempotent replay: %v %s, applies %d", replay.Header(), replay.Body, updates)
	}

	legacyPayload := `{"required_label":"legacy"}`
	if err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Override("acme/example")
		if err != nil {
			return err
		}
		return tx.PutOverride("acme/example", current.ETag, store.Override{Payload: []byte(legacyPayload), ETag: `W/"legacy"`})
	}); err != nil {
		t.Fatal(err)
	}
	repaired := requireRepoConfig(request(h, "GET", path, "", auth), "legacy")

	// Preconditions that must be rejected before UpdateRepo is ever invoked.
	const invalidIfMatch = "If-Match must be a single strong ETag"
	for _, tc := range []struct {
		name, value, code, message string
		set                        bool
	}{
		{"missing", "", "missing_if_match", "If-Match header is required", false},
		{"empty", "", "missing_if_match", "If-Match header is required", true},
		{"wildcard", "*", "invalid_if_match", invalidIfMatch, true},
		{"weak", `W/"legacy"`, "invalid_if_match", invalidIfMatch, true},
		{"malformed", `"unclosed`, "invalid_if_match", invalidIfMatch, true},
		{"list", repaired + `, "other"`, "invalid_if_match", invalidIfMatch, true},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			hdrs := map[string]string{"Authorization": "Bearer test-token", "Idempotency-Key": "rejected-" + tc.name}
			if tc.set {
				hdrs["If-Match"] = tc.value
			}
			requireAPIError(t, request(h, "PUT", path, legacyPayload, hdrs), 400, tc.code, tc.message)
		})
	}
	dup := httptest.NewRequest(http.MethodPut, path, strings.NewReader(legacyPayload))
	dup.Header.Set("Authorization", "Bearer test-token")
	dup.Header.Add("If-Match", repaired)
	dup.Header.Add("If-Match", `"other"`)
	repeated := httptest.NewRecorder()
	h.ServeHTTP(repeated, dup)
	requireAPIError(t, repeated, 400, "invalid_if_match", invalidIfMatch)
	if updates != 1 {
		t.Fatalf("precondition rejections reached UpdateRepo: applies %d", updates)
	}

	// A stale but well-formed strong tag conflicts and leaves the row intact.
	requireCode(t, request(h, "PUT", path, legacyPayload, map[string]string{"Authorization": "Bearer test-token", "If-Match": baseTag}), 409)
	// A quoted tag carrying the raw obs-text byte 0xe9 also reaches comparison.
	requireCode(t, request(h, "PUT", path, legacyPayload, map[string]string{"Authorization": "Bearer test-token", "If-Match": "\"caf\xe9\""}), 409)
	row, err := db.Override(ctx, "acme/example")
	if err != nil || row.ETag != `W/"legacy"` || string(row.Payload) != legacyPayload {
		t.Fatalf("conflicting PUT mutated the seeded row: %+v err=%v", row, err)
	}

	// The key remains available because the invalid request did not reach the journal.
	fix := request(h, "PUT", path, `{"required_label":"repaired"}`, map[string]string{
		"Authorization": "Bearer test-token", "If-Match": repaired, "Idempotency-Key": "rejected-weak",
	})
	fixed := requireRepoConfig(fix, "repaired")
	if fixed == repaired {
		t.Fatalf("repair PUT reused fallback ETag %q", repaired)
	}
	if row, err = db.Override(ctx, "acme/example"); err != nil || row.ETag == `W/"legacy"` ||
		!strings.Contains(string(row.Payload), "repaired") {
		t.Fatalf("persisted override row %+v err=%v lacks the repaired policy", row, err)
	}
	if got := requireRepoConfig(request(h, "GET", path, "", auth), "repaired"); got != fixed {
		t.Fatalf("GET ETag = %q, want repaired PUT ETag %q", got, fixed)
	}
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

func TestProtectedApprovalPathsReadAtExactRevision(t *testing.T) {
	db := openStore(t, 100)
	task := insertTask(t, db)
	paths := []string{"core/schema  v2.sql"}
	for i := range 90 {
		paths = append(paths, "core/"+strconv.Itoa(i)+"-"+strings.Repeat("界<&\\", 140)+".sql")
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		task.State = store.ReadyToMerge
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewProtectedPathsAttention(task, "protected approval", paths)
	}); err != nil {
		t.Fatal(err)
	}
	handler := New(Options{Store: db, Token: "test-token"})
	headers := map[string]string{"Authorization": authHeader}
	taskURL := "/api/v1/tasks/" + task.ID
	evidenceURL := taskURL + "/approval-paths/" + strconv.FormatInt(task.Revision, 10)
	requireCode(t, request(handler, "GET", evidenceURL, "", nil), http.StatusUnauthorized)
	requireCode(t, request(handler, "GET", taskURL+"/approval-paths/"+strconv.FormatInt(task.Revision+1, 10), "", headers), http.StatusNotFound)
	requireCode(t, request(handler, "GET", "/api/v1/tasks/unknown/approval-paths/"+strconv.FormatInt(task.Revision, 10), "", headers), http.StatusNotFound)
	var detail struct {
		Attention struct {
			ProtectedPaths struct {
				Paths []string
				Total int
			} `json:"protected_paths"`
			ExternalRefs map[string]string `json:"external_refs"`
		}
	}
	rec := request(handler, "GET", taskURL, "", headers)
	requireCode(t, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	projection := detail.Attention.ProtectedPaths
	if projection.Total != len(paths) || len(projection.Paths) == 0 || len(projection.Paths) >= len(paths) ||
		!slices.Equal(projection.Paths, paths[:len(projection.Paths)]) || len(detail.Attention.ExternalRefs) != 0 {
		t.Fatalf("detail did not retain a bounded path prefix: got %d of %d", len(projection.Paths), projection.Total)
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		attention, err := tx.OpenAttention(task.ID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, hitl.ChannelControlAPI, "fixture")
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query string
		want  []string
	}{
		{"", paths},
		{"?start=91", paths[90:]},
	} {
		rec := request(handler, "GET", evidenceURL+tc.query, "", headers)
		requireCode(t, rec, http.StatusOK)
		var evidence struct {
			Paths []string
			Total int
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &evidence); err != nil || evidence.Total != len(paths) ||
			!slices.Equal(evidence.Paths, tc.want) {
			t.Fatalf("retrieval %q: got %d of %d, err=%v", tc.query, len(evidence.Paths), evidence.Total, err)
		}
	}
	const legacy = "保护路径审批 · 命中受保护路径 \"core/schema  v2.sql\"…"
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		if err := tx.SaveTask(&task); err != nil {
			return err
		}
		return tx.NewAttention(task, hitl.KindReadyToMerge, legacy)
	}); err != nil {
		t.Fatal(err)
	}
	legacyURL := taskURL + "/approval-paths/" + strconv.FormatInt(task.Revision, 10)
	requireCode(t, request(handler, "GET", legacyURL, "", headers), http.StatusNotFound)
	legacyDetail := request(handler, "GET", taskURL, "", headers)
	requireCode(t, legacyDetail, http.StatusOK)
	if strings.Contains(legacyDetail.Body.String(), "protected_paths") ||
		!strings.Contains(legacyDetail.Body.String(), "core/schema  v2.sql") {
		t.Fatal("legacy detail changed or exposed legacy text as structured evidence")
	}
}
