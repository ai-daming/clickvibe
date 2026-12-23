//go:build runner_grace_acceptance

package node

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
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
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

func TestRunnerDefaultGraceAcceptance(t *testing.T) {
	runtime := t.TempDir()
	const body = "original delivery evidence"
	const publishID = "grace-acceptance-artifact"
	claim := hexClaim("827a")
	dir := filepath.Join(runtime, claim)
	local := filepath.Join(dir, "artifacts", "lead", "report.txt")
	archived := filepath.Join(runtime, "archived-content")

	// The cache protection message marks completion of each claim sweep,
	// including rounds that never reclaim a workspace.
	cache := filepath.Join(runtime, "user-cache-fixture")
	graceWrite(t, filepath.Join(cache, "sentinel"), "user cache evidence")
	t.Setenv("GOCACHE", cache)
	protected := newClaimDir(t, runtime, hexClaim("827b"))
	held, err := Lock(filepath.Join(protected, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	graceWrite(t, filepath.Join(protected, "sentinel"), "live claim evidence")

	logPath := filepath.Join(runtime, "acceptance.jsonl")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(logContent(t, logPath))
		}
	})
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logFile, nil)))
	defer slog.SetDefault(oldLogger)

	job := p.Job{Claim: claim, Project: p.Project{Name: "grace-acceptance"}, Issue: p.Issue{ID: "827"}}
	var claimed, online atomic.Bool
	var refused, uploads, accepted, results atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/" + p.ClaimAny, "/api/v1/exec/" + p.ClaimWork, "/api/v1/exec/" + p.ClaimQueue:
			if claimed.CompareAndSwap(false, true) {
				_ = json.NewEncoder(w).Encode(job)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		case "/api/v1/exec/artifact":
			content, err := io.ReadAll(r.Body)
			q := r.URL.Query()
			if err != nil || string(content) != body || r.Method != http.MethodPut ||
				q.Get("event") != publishID || q.Get("kind") != "artifact" ||
				r.Header.Get("X-ClickVibe-Claim") != claim {
				t.Errorf("invalid artifact upload: %s %v %q %v", r.Method, q, content, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !online.Load() {
				refused.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if err := os.WriteFile(archived, content, 0600); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			uploads.Add(1)
		case "/api/v1/exec/event":
			var ev p.Event
			if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if ev.ID == publishID {
				digest, err := fileDigest(archived)
				if err != nil || ev.To != digest || ev.Kind != "artifact" ||
					ev.Text != "report.txt" || ev.Session != p.RunSession(claim) ||
					r.Header.Get("X-ClickVibe-Claim") != claim {
					t.Errorf("artifact event without matching archived content: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				accepted.Add(1)
				graceLog(t, "archive event accepted", time.Now(), "digest=%s", digest)
			}
		case "/api/v1/exec/result":
			results.Add(1)
		}
		_, _ = io.WriteString(w, "{}")
	}))
	defer srv.Close()

	cfg := Config{Name: "grace-acceptance", Server: srv.URL, Runtime: runtime, Capacity: 2, PollSeconds: 1,
		GoBuildCache: filepath.Join(runtime, "managed-cache-fixture"),
		Models:       p.Models{Lead: []string{"fixture"}, Worker: []string{"fixture"}, Reviewer: []string{"fixture"}}}
	if sweepGrace(cfg) != 30*time.Minute {
		t.Fatal("Runner default grace must be 30 minutes")
	}

	onceCtx, stopOnce := context.WithTimeout(t.Context(), 15*time.Second)
	archiveErr := Serve(onceCtx, cfg, "fixture-token", "", true, func(ctx context.Context, _ p.Job, _ p.Models, work string, sink p.Sink, _ ...team.RunOption) (p.Result, error) {
		graceWrite(t, filepath.Join(work, "artifacts", "lead", "report.txt"), body)
		_, err := sink.(*Client).ArchiveArtifact(ctx, p.Event{ID: publishID, Kind: "artifact", Text: "report.txt"}, strings.NewReader(body), "")
		return p.Result{Status: "no_changes"}, err
	})
	stopOnce()
	if archiveErr == nil || !strings.Contains(archiveErr.Error(), "archive pending") ||
		!strings.Contains(archiveErr.Error(), "HTTP 500") || refused.Load() == 0 || results.Load() != 0 {
		t.Fatalf("expected a failed archive and no terminal delivery, got %v, refused=%d results=%d", archiveErr, refused.Load(), results.Load())
	}
	graceCheckContent(t, local, body)
	digest, err := fileDigest(local)
	if err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(dir, artifactReceipts, digest)
	if _, err := os.Stat(receipt); !os.IsNotExist(err) {
		t.Fatalf("failed archive must have no receipt: %v", err)
	}
	graceLog(t, "failed archive retained original", time.Now(), "error=%v digest=%s", archiveErr, digest)

	ctx, cancel := context.WithTimeout(t.Context(), 34*time.Minute)
	resident := make(chan error, 1)
	go func() { resident <- Serve(ctx, cfg, "fixture-token", "", false, nil) }()
	defer func() {
		cancel()
		if err := <-resident; err != nil {
			t.Errorf("resident Runner: %v", err)
		}
	}()

	failure := graceWaitLog(t, ctx, logPath, "archive recovery", "HTTP 500", time.Time{})
	graceCheckContent(t, local, body)
	graceLog(t, "resident retry failed and preserved original", failure, "http=500")
	online.Store(true)
	graceLog(t, "archive endpoint recovered", time.Now(), "waiting for resident drain")
	graceWait(t, ctx, "receipt and retired spool", func() bool {
		info, err := os.Stat(receipt)
		if os.IsNotExist(err) {
			return false
		}
		if err != nil || !info.Mode().IsRegular() || info.Size() != 0 {
			t.Fatalf("invalid receipt: %v %v", info, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if pendingEntry(entry.Name()) || strings.HasPrefix(entry.Name(), tempwrite.DirPrefix) {
				return false
			}
		}
		return true
	})
	graceCheckContent(t, archived, body)
	graceCheckContent(t, local, body)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	observed := time.Now()
	mtime := info.ModTime()
	cutoff := mtime.Add(30 * time.Minute)
	graceLog(t, "receipt and retired spool observed", observed, "digest=%s claim_mtime=%s age=%s grace_ends=%s",
		digest, mtime.Format(time.RFC3339Nano), observed.Sub(mtime), cutoff.Format(time.RFC3339Nano))

	scan := graceWaitLog(t, ctx, logPath, "gocache", "inherited GOCACHE", observed)
	if scan.Sub(mtime) >= 30*time.Minute {
		t.Fatalf("expected a periodic sweep inside grace, age=%s", scan.Sub(mtime))
	}
	graceCheckContent(t, local, body)
	graceLog(t, "periodic scan retained confirmed workspace", scan, "age=%s", scan.Sub(mtime))
	graceWait(t, ctx, "natural grace cutoff", func() bool {
		if time.Now().Before(cutoff) {
			graceCheckContent(t, local, body)
			return false
		}
		return true
	})
	reclaim := graceWaitLog(t, ctx, logPath, "sweep", "reclaimed "+claimLabel(claim)+" workspace", scan)
	if reclaim.Before(cutoff) {
		t.Fatalf("workspace reclaimed before default grace, age=%s", reclaim.Sub(mtime))
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("periodic reclaim did not remove the workspace: %v", err)
	}
	if uploads.Load() != 1 || accepted.Load() != 1 || results.Load() != 0 {
		t.Fatalf("archive replay counts uploads=%d events=%d results=%d", uploads.Load(), accepted.Load(), results.Load())
	}
	graceCheckContent(t, archived, body)
	graceCheckContent(t, filepath.Join(protected, "sentinel"), "live claim evidence")
	graceCheckContent(t, filepath.Join(cache, "sentinel"), "user cache evidence")
	graceLog(t, "periodic sweep reclaimed workspace", reclaim, "age=%s uploads=%d events=%d", reclaim.Sub(mtime), uploads.Load(), accepted.Load())
}

func graceWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func graceCheckContent(t *testing.T, path, body string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil || string(content) != body {
		t.Fatalf("%s: got %q, %v", filepath.Base(path), content, err)
	}
}

func graceWait(t *testing.T, ctx context.Context, what string, check func() bool) {
	t.Helper()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for !check() {
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-tick.C:
		}
	}
}

func graceWaitLog(t *testing.T, ctx context.Context, path, message, detail string, after time.Time) (at time.Time) {
	t.Helper()
	graceWait(t, ctx, message+" "+detail, func() bool {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			var row struct {
				Time   time.Time
				Msg    string
				Detail string
				Err    string
			}
			if json.Unmarshal([]byte(line), &row) == nil && row.Time.After(after) &&
				row.Msg == message && (strings.Contains(row.Detail, detail) || strings.Contains(row.Err, detail)) {
				at = row.Time
				return true
			}
		}
		return false
	})
	return at
}

func graceLog(t *testing.T, stage string, at time.Time, format string, args ...any) {
	t.Helper()
	t.Logf(at.Format(time.RFC3339Nano)+" "+stage+" "+format, args...)
}
