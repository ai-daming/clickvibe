package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func ageDeadClaim(t *testing.T, dir string, old time.Time) {
	t.Helper()
	for _, path := range []string{dir, filepath.Join(dir, "spool.lock")} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func TestArtifactSpoolReconnectsBeforeAcknowledgingLocalCopy(t *testing.T) {
	runtime := t.TempDir()
	claim := strings.Repeat("c1", 24)
	dir := filepath.Join(runtime, claim)
	local := filepath.Join(dir, "artifacts", "dev", "report.txt")
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		t.Fatal(err)
	}
	body := "only local evidence"
	if err := os.WriteFile(local, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spool.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var online, eventOK, uploaded atomic.Bool
	var events, uploads atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ClickVibe-Claim") != claim {
			t.Error("claim header missing")
		}
		if !online.Load() {
			w.WriteHeader(503)
			return
		}
		switch r.URL.Path {
		case "/api/v1/exec/artifact":
			b, err := io.ReadAll(r.Body)
			if r.Method != http.MethodPut || err != nil || string(b) != body || r.URL.Query().Get("event") != "publish" {
				t.Errorf("artifact upload %s %q %v", r.Method, b, err)
			}
			uploaded.Store(true)
			uploads.Add(1)
		case "/api/v1/exec/event":
			var e p.Event
			if err := json.NewDecoder(r.Body).Decode(&e); err != nil || e.Text != "report.txt" || !uploaded.Load() {
				t.Errorf("event preceded its payload: %+v, %v", e, err)
			}
			if !eventOK.Load() {
				w.WriteHeader(503)
				return
			}
			events.Add(1)
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "runner", claim, dir)
	if _, err := c.ArchiveArtifact(t.Context(), p.Event{Kind: "artifact", Text: "report.txt", ID: "publish"}, strings.NewReader(body), ""); err != nil {
		t.Fatal(err)
	}
	if status, _ := confirmClaimArtifacts(dir); status != artifactCopyUnconfirmed {
		t.Fatalf("unpublished copy confirmed: %v", status)
	}
	drain := NewClient(srv.URL, "runner", "", runtime)
	online.Store(true)
	if err := drain.drain(t.Context()); err == nil || !uploaded.Load() {
		t.Fatalf("expected event refusal after upload: %v", err)
	}
	if status, _ := confirmClaimArtifacts(dir); status != artifactCopyUnconfirmed {
		t.Fatalf("unacknowledged copy confirmed: %v", status)
	}
	eventOK.Store(true)
	for range 2 {
		if err := drain.drain(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if events.Load() != 1 || uploads.Load() != 1 {
		t.Fatalf("durable events = %d, acknowledged uploads = %d", events.Load(), uploads.Load())
	}
	now := time.Now()
	ageDeadClaim(t, dir, now.Add(-2*time.Hour))
	cfg := storageConfig(t, runtime, "")
	rep := collectStorage(cfg, now, sweepFacts{})
	we, ok := entryByLabel(rep, "session#"+p.RunSession(claim))
	if !ok || !we.ConfirmedDead || we.EstimatedBytes == nil || *we.EstimatedBytes != we.Bytes {
		t.Fatalf("confirmed workspace preview: %+v", we)
	}
	failed, _, rec := sweepRuntimeFacts(cfg, now, func(string) {}, os.RemoveAll)
	if failed || !rec.Happened || !rec.Known || rec.Bytes != we.Bytes {
		t.Fatalf("sweep: %v %+v", failed, rec)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("confirmed workspace held: %v", err)
	}
}

func TestArtifactReceiptProtectsModifiedOrUnconfirmedLocalContent(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, strings.Repeat("b", 48))
	local := filepath.Join(dir, "artifacts", "lead", "only.txt")
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("unique"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "spool.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	digest, err := fileDigest(local)
	if err != nil {
		t.Fatal(err)
	}
	if err := confirmArtifactUpload(dir, digest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ageDeadClaim(t, dir, now.Add(-2*time.Hour))
	sweepRuntime(storageConfig(t, runtime, ""), now, func(string) {})
	if b, err := os.ReadFile(local); err != nil || string(b) != "changed" {
		t.Fatalf("unique evidence lost: %q %v", b, err)
	}
}

func TestExecuteUsesOnlyRuntimeLocks(t *testing.T) {
	runtime, repo := t.TempDir(), t.TempDir()
	gitDir := filepath.Join(repo, ".git")
	if err := os.Mkdir(gitDir, 0700); err != nil {
		t.Fatal(err)
	}
	j := p.Job{Claim: strings.Repeat("c", 48), Project: p.Project{Name: "demo", Path: repo}, Issue: p.Issue{ID: "2"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	defer srv.Close()
	// A stale project-side lock may still exist on disk after upgrade.
	// Holding it must neither block the Team nor produce another lock.
	cfg := Config{Runtime: runtime, Server: srv.URL}
	old := filepath.Join(gitDir, filepath.Base(teamPath(cfg, j))+".lock")
	lock, err := Lock(old)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := Execute(t.Context(), cfg, "runner", j, func(context.Context, p.Job, p.Models, string, p.Sink, ...team.RunOption) (p.Result, error) {
		return p.Result{Status: "no_changes"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(gitDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(old) {
		t.Fatalf("project locks changed: %v %v", entries, err)
	}
	if _, err := os.Lstat(filepath.Join(runtime, j.Claim, "artifact_dir")); !os.IsNotExist(err) {
		t.Fatalf("obsolete path record was written: %v", err)
	}
}
