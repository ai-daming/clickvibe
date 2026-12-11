package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/discovery"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestControlMaintenanceWiring(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	t.Setenv("PATH", dir) // No real gh fallback.
	t.Setenv("FIXTURE_CALLS", calls)
	t.Setenv("GH_TOKEN", "ambient-fixture")
	t.Setenv(config.ControlTokenEnv, "fixture-token")
	fake := `#!/bin/sh
printf 'call\n' >> "$FIXTURE_CALLS"
[ "$1" = api ] && [ "$2" = --hostname ] && [ "$3" = github.com ] &&
[ "$4" = repos/Acme/Project/issues ] && [ "$5" = --method ] && [ "$6" = POST ] &&
[ "$7" = -f ] && [ "$9" = -f ] && [ "${11}" = -f ] &&
[ "${12}" = 'labels[]=hot-ready' ] && [ "$#" -eq 12 ] || exit 31
[ "$GH_CONFIG_DIR" = /fixture/gh ] && [ -z "$GH_TOKEN" ] &&
[ "$HTTPS_PROXY" = 'http://proxy.test:8080' ] || exit 32
case "$8" in title=*'internal/cache') ;; *) exit 33;; esac
case "${10}" in body=*'## Acceptance Criteria'*) ;; *) exit 34;; esac
printf '%s\n' '{"number":23,"html_url":"https://github.com/Acme/Project/issues/23","title":"Confirmed title","labels":[{"name":"Hot-Ready"}]}'
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(fmt.Appendf(nil, `{"node_id":"fixture","state_dir":%q,"proxy":{"url":"http://proxy.test:8080"},"repos":[{"repo":"Acme/Project","required_label":"base-ready","gh_config_dir":"/fixture/gh"}]}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(cfg.Database, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repos := service.Repos{Config: cfg, Store: db}
	_, etag, err := repos.Get(t.Context(), "acme/project")
	if err != nil {
		t.Fatal(err)
	}
	err = db.Change(t.Context(), func(tx *store.Tx) error {
		_, _, err := repos.Update(t.Context(), tx, "acme/project", etag, []byte(`{"required_label":"hot-ready"}`))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := db.GetOrStartCursor(t.Context(), "Acme/Project", time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	runtime := service.NewRuntime(repos)
	scans := make(chan config.Repo, 2)
	initialScan := true
	runtime.Discover = func(ctx context.Context, repo config.Repo) error {
		select {
		case scans <- repo:
		case <-ctx.Done():
		}
		if initialScan {
			initialScan = false
		} else {
			<-ctx.Done() // A delayed discovery must leave the create response available.
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := runtime.Start(ctx)
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitForScan := func() {
		t.Helper()
		select {
		case repo := <-scans:
			if repo.Repo != "Acme/Project" || repo.RequiredLabel != "hot-ready" {
				t.Fatal("scan did not use the canonical repository and current label")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("discovery did not receive the scan request")
		}
	}
	waitForScan() // The normal initial scan.

	client := github.New(repos.Resolve)
	client.Proxy = cfg.Proxy
	handler := newControlHandler(cfg, repos, runtime, nil, client.CreateIssue, func() {})
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/maintenance/issues", strings.NewReader(
			`{"repo":"acme/project","playbook_id":"prune-code","target_scope":"internal/cache"}`))
		req.Header.Set("Authorization", "Bearer fixture-token")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "wiring:fixture")
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	first := request()
	var payload struct {
		Number  int    `json:"issue_number"`
		URL     string `json:"issue_url"`
		Title   string `json:"title"`
		Warning string `json:"scan_warning"`
	}
	if first.Code != http.StatusCreated || json.Unmarshal(first.Body.Bytes(), &payload) != nil ||
		payload.Number != 23 || payload.URL != "https://github.com/Acme/Project/issues/23" ||
		payload.Title != "Confirmed title" || payload.Warning != "" {
		t.Fatalf("unexpected response: %d %s", first.Code, first.Body)
	}
	waitForScan() // The creation requested a scan through the production runtime.
	replay := request()
	if replay.Code != first.Code || replay.Body.String() != first.Body.String() || replay.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("unexpected replay: %d %s", replay.Code, replay.Body)
	}
	log, err := os.ReadFile(calls)
	if err != nil || string(log) != "call\n" {
		t.Fatalf("expected one fake gh invocation, got %q: %v", log, err)
	}
}

func TestControlMaintenanceDiscoveryReadiness(t *testing.T) {
	dir := t.TempDir()
	posts := filepath.Join(dir, "posts")
	t.Setenv("PATH", dir)
	t.Setenv("FIXTURE_POSTS", posts)
	t.Setenv(config.ControlTokenEnv, "fixture-token")
	floor := time.Now().UTC().Truncate(time.Second).Add(-time.Minute + 500*time.Millisecond)
	created := floor.Truncate(time.Second).Add(time.Second)
	fake := fmt.Sprintf(`#!/bin/sh
case "$4:$6" in
  'repos/Acme/Project/issues:POST')
    printf 'post\n' >> "$FIXTURE_POSTS"
    printf '%%s\n' '{"number":23,"html_url":"https://github.com/Acme/Project/issues/23","title":"Maintenance","labels":[]}' ;;
  'repos/Acme/Project/issues:GET')
    printf '%%s' '[[{"number":22,"title":"Historical","body":"## Dependencies\n- None","labels":[],"state":"open","created_at":"%s"}'
    if [ -e "$FIXTURE_POSTS" ]; then
      printf '%%s' ',{"number":23,"title":"Maintenance","body":"## Dependencies\n- None","labels":[],"state":"open","created_at":"%s"}'
    fi
    printf ']]\n' ;;
  'repos/Acme/Project/issues/23/dependencies/blocked_by:GET')
    printf '%%s\n' '[[]]' ;;
  *) exit 81 ;;
esac
`, floor.Truncate(time.Second).Format(time.RFC3339), created.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(fmt.Appendf(nil, `{"node_id":"fixture","state_dir":%q,"repos":[{"repo":"Acme/Project","enabled":false}]}`, dir))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(cfg.Database, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repos := service.Repos{Config: cfg, Store: db}
	runtime := service.NewRuntime(repos)
	runtime.Interval = time.Hour
	now := floor
	client := github.New(repos.Resolve)
	scanner := discovery.Scanner{Source: client, Store: db, Now: func() time.Time { return now }}
	scanned := make(chan error, 1)
	runtime.Discover = func(ctx context.Context, repo config.Repo) error {
		err := scanner.Scan(ctx, repo)
		now = created.Add(time.Second)
		select {
		case scanned <- err:
		case <-ctx.Done():
		}
		return err
	}
	handler := newControlHandler(cfg, repos, runtime, nil, client.CreateIssue, func() {})
	request := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer fixture-token")
		req.Header.Set("Content-Type", "application/json")
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	create := func() *httptest.ResponseRecorder {
		return request(http.MethodPost, "/api/v1/maintenance/issues",
			`{"repo":"acme/project","playbook_id":"prune-code","target_scope":"internal/cache"}`,
			map[string]string{"Idempotency-Key": "readiness:fixture"})
	}
	setEnabled := func(enabled bool) {
		t.Helper()
		path := "/api/v1/repos/Acme/Project/config"
		current := request(http.MethodGet, path, "", nil)
		if current.Code != http.StatusOK || current.Header().Get("ETag") == "" {
			t.Fatalf("read repo config: %d %s", current.Code, current.Body)
		}
		updated := request(http.MethodPut, path, fmt.Sprintf(`{"enabled":%t}`, enabled),
			map[string]string{"If-Match": current.Header().Get("ETag")})
		if updated.Code != http.StatusOK {
			t.Fatalf("update repo config: %d %s", updated.Code, updated.Body)
		}
	}
	assertRefused := func(guidance string) {
		t.Helper()
		response := create()
		if response.Code != http.StatusConflict || !strings.Contains(strings.ToLower(response.Body.String()), guidance) {
			t.Fatalf("expected readiness conflict with %q, got %d %s", guidance, response.Code, response.Body)
		}
		if _, err := os.Stat(posts); !os.IsNotExist(err) {
			t.Fatalf("unexpected GitHub POST or marker error: %v", err)
		}
		if err := db.Change(t.Context(), func(tx *store.Tx) error {
			var count int
			if err := tx.QueryRow("SELECT COUNT(*) FROM idempotency_keys WHERE key=?", "readiness:fixture").Scan(&count); err != nil {
				return err
			}
			if count != 0 {
				t.Fatal("readiness conflict consumed the key")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertRefused("enable")
	setEnabled(true)
	assertRefused("request a discovery scan")
	scan := request(http.MethodPost, "/api/v1/discovery/scan", `{"repo":"acme/project"}`, nil)
	if scan.Code != http.StatusAccepted {
		t.Fatalf("request discovery: %d %s", scan.Code, scan.Body)
	}
	// Run discovery with admissions paused so the new task stays queued.
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return tx.SetNodeDrain(store.DrainTask)
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := runtime.Start(ctx)
	t.Cleanup(func() { cancel(); <-done })
	waitForScan := func() {
		t.Helper()
		select {
		case err := <-scanned:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("production scan did not complete")
		}
	}
	waitForScan() // Runtime startup scan.
	waitForScan() // Explicit discovery request.
	first := create()
	if first.Code != http.StatusCreated || !strings.Contains(first.Body.String(), `"issue_number":23`) {
		t.Fatalf("create after discovery: %d %s", first.Code, first.Body)
	}
	waitForScan() // The successful create's asynchronous scan.
	tasks, _, err := db.Tasks(t.Context(), store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 || tasks[0].IssueNumber != 23 || tasks[0].State != store.Queued {
		t.Fatalf("expected only the new maintenance Issue queued, got %v", tasks)
	}
	setEnabled(false)
	replay := create()
	if replay.Code != first.Code || replay.Body.String() != first.Body.String() || replay.Header().Get("Idempotent-Replay") != "true" {
		t.Fatalf("unexpected replay after disabling repo: %d %s", replay.Code, replay.Body)
	}
	log, err := os.ReadFile(posts)
	if err != nil || string(log) != "post\n" {
		t.Fatalf("expected exactly one GitHub POST, got %q: %v", log, err)
	}
}
