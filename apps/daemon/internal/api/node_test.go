package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// nodeDrainViaStore enters drain mode directly through the store, simulating
// drain state set by another control path.
func nodeDrainViaStore(ctx context.Context, db *store.Store) (any, error) {
	err := db.Change(ctx, func(tx *store.Tx) error { return tx.SetNodeDrain(store.DrainStage) })
	return nil, err
}

const authHeader = "Bearer test-token"

// nodeRequest issues an authenticated request with optional extra headers.
func nodeRequest(h http.Handler, method, path, body string, extra map[string]string) *httptest.ResponseRecorder {
	headers := map[string]string{"Authorization": authHeader}
	for key, value := range extra {
		headers[key] = value
	}
	return request(h, method, path, body, headers)
}

func TestNodeEndpointsRequireAuth(t *testing.T) {
	db := openStore(t, 100)
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 3})
	for _, spec := range []struct{ method, path, body string }{
		{"PUT", "/api/v1/node/config", `{"max_concurrent_tasks":2}`},
		{"POST", "/api/v1/node/drain", `{}`},
		{"POST", "/api/v1/node/undrain", ``},
		{"POST", "/api/v1/node/shutdown?kill_runners=true", ``},
		{"GET", "/api/v1/node/info", ``},
	} {
		rec := request(h, spec.method, spec.path, spec.body, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without token: status = %d, want 401", spec.method, spec.path, rec.Code)
		}
	}
}

func TestHardShutdownRequiresExplicitRequestAndDeduplicatesIt(t *testing.T) {
	db := openStore(t, 100)
	calls := 0
	h := New(Options{Store: db, Token: "test-token", RequestShutdown: func() { calls++ }})
	const path = "/api/v1/node/shutdown"
	for _, query := range []string{"", "?kill_runners=false"} {
		if rec := nodeRequest(h, "POST", path+query, "", nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("hard shutdown without explicit request = %d", rec.Code)
		}
	}
	key := map[string]string{"Idempotency-Key": "hard-shutdown"}
	for range 2 {
		if rec := nodeRequest(h, "POST", path+"?kill_runners=true", "", key); rec.Code != http.StatusAccepted {
			t.Fatalf("hard shutdown status = %d, body = %s", rec.Code, rec.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("shutdown requested %d times", calls)
	}
}

func TestPutNodeConfigPersistsAndReplays(t *testing.T) {
	db := openStore(t, 100)
	wakes := 0
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 3, Wake: func() { wakes++ }})

	rec := nodeRequest(h, "PUT", "/api/v1/node/config", `{"max_concurrent_tasks":5}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("put config: status = %d, body = %s", rec.Code, rec.Body)
	}
	settings, err := db.NodeSettings(t.Context(), 3)
	if err != nil || settings.Capacity != 5 {
		t.Fatalf("persisted capacity = %d, err = %v, want 5", settings.Capacity, err)
	}
	if wakes != 1 {
		t.Fatalf("wakes after first write = %d, want 1", wakes)
	}
	if rec.Header().Get("ETag") == "" {
		t.Fatal("missing ETag on first write")
	}

	// Replay with the same key must return the recorded response without a
	// second wake or a second write.
	key := map[string]string{"Idempotency-Key": "node-cfg-1"}
	first := nodeRequest(h, "PUT", "/api/v1/node/config", `{"max_concurrent_tasks":5}`, key)
	replay := nodeRequest(h, "PUT", "/api/v1/node/config", `{"max_concurrent_tasks":5}`, key)
	if first.Code != http.StatusOK || replay.Code != http.StatusOK {
		t.Fatalf("replay statuses = %d/%d, want 200/200", first.Code, replay.Code)
	}
	if replay.Header().Get("Idempotent-Replay") != "true" {
		t.Fatal("replay header missing")
	}
	if wakes != 2 {
		t.Fatalf("wakes after replay = %d, want 2 (no wake on replay)", wakes)
	}
	settings, _ = db.NodeSettings(t.Context(), 3)
	if settings.Capacity != 5 {
		t.Fatalf("capacity after replay = %d, want 5", settings.Capacity)
	}
}

func TestPutNodeConfigRejectsInvalidBody(t *testing.T) {
	db := openStore(t, 100)
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 3})
	for _, body := range []string{
		`not json`,
		`{}`,
		`{"max_concurrent_tasks":0}`,
		`{"max_concurrent_tasks":-2}`,
		`{"max_concurrent_tasks":"3"}`,
		`{"max_concurrent_tasks":2,"unexpected":1}`,
	} {
		rec := nodeRequest(h, "PUT", "/api/v1/node/config", body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400, body = %s", body, rec.Code, rec.Body)
		}
	}
	settings, err := db.NodeSettings(t.Context(), 3)
	if err != nil || settings.Capacity != 3 {
		t.Fatalf("rejected writes must not persist: capacity = %d, err = %v", settings.Capacity, err)
	}
}

func TestNodeDrainLifecycle(t *testing.T) {
	db := openStore(t, 100)
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 4})

	rec := nodeRequest(h, "POST", "/api/v1/node/drain", ``, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("drain default: status = %d, body = %s", rec.Code, rec.Body)
	}
	settings, _ := db.NodeSettings(t.Context(), 4)
	if !settings.Draining || settings.DrainMode != store.DrainStage {
		t.Fatalf("default drain = %v/%s, want draining/stage", settings.Draining, settings.DrainMode)
	}

	// task mode is allowed.
	rec = nodeRequest(h, "POST", "/api/v1/node/drain", `{"mode":"task"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("drain task: status = %d, body = %s", rec.Code, rec.Body)
	}
	settings, _ = db.NodeSettings(t.Context(), 4)
	if !settings.Draining || settings.DrainMode != store.DrainTask {
		t.Fatalf("task drain = %v/%s, want draining/task", settings.Draining, settings.DrainMode)
	}

	for _, body := range []string{`{"mode":"bogus"}`, `{"mode":3}`, `garbage`, `{"mode":"stage"}{"mode":"task"}`, `{"mode":"stage"}}`} {
		rec = nodeRequest(h, "POST", "/api/v1/node/drain", body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("drain body %s: status = %d, want 400", body, rec.Code)
		}
	}

	rec = nodeRequest(h, "POST", "/api/v1/node/undrain", ``, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("undrain: status = %d, body = %s", rec.Code, rec.Body)
	}
	settings, _ = db.NodeSettings(t.Context(), 4)
	if settings.Draining || settings.DrainMode != "" {
		t.Fatalf("after undrain = %v/%s, want not draining", settings.Draining, settings.DrainMode)
	}
	rec = nodeRequest(h, "POST", "/api/v1/node/undrain", `{"x":1}`, nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("undrain with body: status = %d, want 400", rec.Code)
	}
}

func TestNodeInfoReportsDrainAndActiveRunners(t *testing.T) {
	db := openStore(t, 100)
	var activeCalls int
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 4,
		ActiveRunners: func(context.Context) (int, error) { activeCalls++; return 7, nil }})

	rec := nodeRequest(h, "GET", "/api/v1/node/info", ``, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("info: status = %d, body = %s", rec.Code, rec.Body)
	}
	var info struct {
		Slots         map[string]int `json:"slots"`
		Draining      bool           `json:"draining"`
		DrainMode     string         `json:"drain_mode"`
		ActiveRunners int            `json:"active_runners"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Slots["capacity"] != 4 || info.Draining || info.DrainMode != "" || info.ActiveRunners != 7 {
		t.Fatalf("info = %+v, want capacity 4, not draining, runners 7", info)
	}

	if _, err := nodeDrainViaStore(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	rec = nodeRequest(h, "GET", "/api/v1/node/info", ``, nil)
	info = struct {
		Slots         map[string]int `json:"slots"`
		Draining      bool           `json:"draining"`
		DrainMode     string         `json:"drain_mode"`
		ActiveRunners int            `json:"active_runners"`
	}{}
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if !info.Draining || info.DrainMode != store.DrainStage {
		t.Fatalf("draining info = %+v, want draining/stage", info)
	}
	if info.Slots["capacity"] != 0 {
		t.Fatalf("capacity while draining = %d, want 0", info.Slots["capacity"])
	}
	if activeCalls == 0 {
		t.Fatal("ActiveRunners callback never consulted")
	}
}

func TestNodeInfoActiveRunnersFallsBackToDBCount(t *testing.T) {
	db := openStore(t, 100)
	insertTask(t, db)
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 4})
	rec := nodeRequest(h, "GET", "/api/v1/node/info", ``, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("info: status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"active_runners":1`) {
		t.Fatalf("fallback active_runners missing, body = %s", rec.Body)
	}
}

func TestNodeInfoUnattachedRunnersTransitions(t *testing.T) {
	db := openStore(t, 100)
	insertTask(t, db)
	h := New(Options{Store: db, Token: "test-token", MaxConcurrentTasks: 4})

	for _, count := range []int{0, 2, 0} {
		db.SetUnattachedRunners(count)
		rec := nodeRequest(h, http.MethodGet, "/api/v1/node/info", "", nil)
		requireCode(t, rec, http.StatusOK)
		var info struct {
			Slots             map[string]int `json:"slots"`
			ActiveRunners     int            `json:"active_runners"`
			UnattachedRunners *int           `json:"unattached_runners"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		if info.UnattachedRunners == nil || *info.UnattachedRunners != count ||
			info.ActiveRunners != 1+count || info.Slots["used"] != 1+count || info.Slots["capacity"] != 4 {
			t.Fatalf("handoff count %d returned %s", count, rec.Body)
		}
	}
}
