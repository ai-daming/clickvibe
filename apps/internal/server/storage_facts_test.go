package server

// Fact-file handling for the storage view (#597): the #598 single deploy
// fact and the per-project git map, filtered to managed projects; and
// the hardened bounded read that refuses special files and symlinked
// paths without ever leaking or blocking.

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestStorageDeploySingleFactAndGitMapFilter pins the #598 shape: deploy.json is one
// top-level fact object, git.json is the per-project map. Stale facts
// never alert.
func TestStorageDeploySingleFactAndGitMapFilter(t *testing.T) {
	t.Parallel()
	_, clock, h, root, project := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fresh := clock.Now().Add(-2 * 24 * time.Hour).UTC().Format(time.RFC3339)
	deployBody := fmt.Sprintf(`{"at":%q,"freed_bytes":12345,"reclaimable_bytes":4096,"consecutive_failures":0,"reason":"ok"}`, fresh)
	if err := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(deployBody), 0600); err != nil {
		t.Fatal(err)
	}
	gitBody := fmt.Sprintf(`{%q:{"at":%q,"freed_bytes":777,"reclaimable_bytes":null,"consecutive_failures":0,"reason":"ok"},"../escaped":{"at":%q,"freed_bytes":1,"reclaimable_bytes":null,"consecutive_failures":0,"reason":"ok"}}`, project.Name, fresh, fresh)
	if err := os.WriteFile(filepath.Join(dir, "git.json"), []byte(gitBody), 0600); err != nil {
		t.Fatal(err)
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "escaped") {
		t.Fatal("an unknown git project key must never reach the view:", body)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if v.Deploy == nil || v.Deploy.FreedBytes == nil || *v.Deploy.FreedBytes != 12345 || v.Deploy.Stale {
		t.Fatalf("the single deploy fact must be visible: %+v", v.Deploy)
	}
	if v.Deploy.ReclaimableBytes == nil || *v.Deploy.ReclaimableBytes != 4096 {
		t.Fatalf("reclaimable_bytes must survive: %+v", v.Deploy)
	}
	gf, ok := v.Git[project.Name]
	if !ok || gf.FreedBytes == nil || *gf.FreedBytes != 777 {
		t.Fatal("the managed git fact must be visible:", body)
	}

	// A stale deploy fact with failures never alerts; a fresh one does.
	stale := fmt.Sprintf(`{"at":%q,"freed_bytes":null,"reclaimable_bytes":null,"consecutive_failures":4,"reason":"prune failed"}`, clock.Now().Add(-10*24*time.Hour).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(stale), 0600); err != nil {
		t.Fatal(err)
	}
	w = storageGet(h, "admin", "pass")
	for _, a := range mustAlerts(t, w) {
		if a.Kind == "reclaim_failures" && strings.Contains(a.Label, "deploy") {
			t.Fatal("a stale deploy fact must not alert")
		}
	}
	failing := fmt.Sprintf(`{"at":%q,"freed_bytes":null,"reclaimable_bytes":null,"consecutive_failures":4,"reason":"prune failed"}`, clock.Now().Add(-1*time.Hour).UTC().Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(failing), 0600); err != nil {
		t.Fatal(err)
	}
	var sawDeployFailure bool
	for _, a := range mustAlerts(t, storageGet(h, "admin", "pass")) {
		if a.Kind == "reclaim_failures" && strings.Contains(a.Label, "deploy") {
			sawDeployFailure = true
		}
	}
	if !sawDeployFailure {
		t.Fatal("a fresh deploy fact with 3+ failures must alert")
	}

	// A zero or future deploy time is unusable: no fake zeros, no alert.
	for _, bad := range []string{"0001-01-01T00:00:00Z", clock.Now().Add(time.Hour).UTC().Format(time.RFC3339)} {
		badBody := fmt.Sprintf(`{"at":%q,"freed_bytes":0,"reclaimable_bytes":0,"consecutive_failures":0,"reason":"ok"}`, bad)
		if err := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(badBody), 0600); err != nil {
			t.Fatal(err)
		}
		w = storageGet(h, "admin", "pass")
		var v storageView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.Deploy != nil && !v.Deploy.Stale && v.Deploy.FreedBytes != nil && *v.Deploy.FreedBytes == 0 {
			t.Fatalf("a %q deploy fact must not show healthy zeros", bad)
		}
	}
}

func mustAlerts(t *testing.T, w *httptest.ResponseRecorder) []storageAlert {
	t.Helper()
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	return v.Alerts
}

// TestStorageFactFileSpecialFiles: a FIFO or a symlink at a fact-file
// path must neither block nor be followed, and a symlinked parent
// directory is refused as well. mkfifo and symlink exist on every
// supported platform.
func TestStorageFactFileSpecialFiles(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "deploy.json"), 0600); err != nil {
		t.Fatal("mkfifo must be available:", err)
	}
	tgt := filepath.Join(dir, "trend.json")
	if err := os.WriteFile(tgt, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tgt, filepath.Join(dir, "git.json")); err != nil {
		t.Fatal("symlink must be available:", err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- storageGet(h, "admin", "pass")
	}()
	select {
	case w := <-done:
		if w.Code != 200 {
			t.Fatal("GET must be 200:", w.Code)
		}
		if strings.Contains(w.Body.String(), "freed_bytes") {
			t.Fatal("special-file fact paths must contribute no facts")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the GET blocked on a special fact file")
	}
}

// TestStorageFactFileSymlinkedParent: when the storage directory itself
// is a symlink, the whole fact read must refuse it — no redirect to a
// planted directory, no facts, no leak.
func TestStorageFactFileSymlinkedParent(t *testing.T) {
	t.Parallel()
	_, _, h, root, _ := storageServer(t)
	real := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(real, 0700); err != nil {
		t.Fatal(err)
	}
	fact := fmt.Sprintf(`{"at":%q,"freed_bytes":99,"reclaimable_bytes":null,"consecutive_failures":0,"reason":"ok"}`, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(real, "deploy.json"), []byte(fact), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "storage")); err != nil {
		t.Fatal(err)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- storageGet(h, "admin", "pass")
	}()
	select {
	case w := <-done:
		if w.Code != 200 {
			t.Fatal("GET must be 200:", w.Code)
		}
		var v storageView
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.Deploy != nil && v.Deploy.FreedBytes != nil && *v.Deploy.FreedBytes == 99 {
			t.Fatal("a symlinked fact directory must be refused, not followed")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the GET blocked on a symlinked fact directory")
	}
}
