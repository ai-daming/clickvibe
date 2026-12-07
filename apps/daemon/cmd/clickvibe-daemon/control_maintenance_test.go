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

	handler := newControlHandler(cfg, repos, runtime, func() {})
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
