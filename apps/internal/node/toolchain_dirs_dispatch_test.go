package node

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"log/slog"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue #1198 timeliness: the dispatch seam is Client.toolchainDirs, called
// once per claim in the Runner's claim loop. The claim branch reads it at
// dispatch time (TestServeClaimDecoratesToolchainDirs pins the decoration
// point itself), so every new execution of the active Runner must see the
// latest effective directories exactly as the real heartbeat-paths downlink
// last installed them. These tests drive the real HTTP route — update,
// removal, clear, an unknown-outcome failure and an old Server — and read
// the snapshot the way the claim branch does after each beat.
func dispatchTestConfig() Config {
	return Config{ToolchainPaths: []string{"/opt/local/bin"}}
}

func discardLogClient(server string) *Client {
	c := NewClient(server, "tok", "", "/nonexistent-runtime")
	c.bgLog = slog.New(slog.NewTextHandler(io.Discard, nil))
	return c
}

func beatPaths(t *testing.T, c *Client, snap p.RunnerSnapshot) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.sendHeartbeat(ctx, snap)
}

// The real heartbeat-paths downlink sequence drives the effective
// configuration: push revision 1, update it to revision 2 (the old console
// entry is gone), clear the console entries at revision 3, and resend
// revision 3 (the Server's idempotent repeat). Each dispatch read reflects
// exactly the latest installed revision, console entries first, local
// declarations after — never a stale mix.
func TestToolchainDirsDispatchTracksHeartbeatDownlinks(t *testing.T) {
	var mu sync.Mutex
	var next *p.ExpectedPathConfig
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		down := next
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.HeartbeatPathsResponse{ExpectedPaths: down})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := discardLogClient(srv.URL)
	cfg := dispatchTestConfig()
	setDown := func(d *p.ExpectedPathConfig) { mu.Lock(); next = d; mu.Unlock() }

	setDown(pushedConfig(1, tcPath(0, "/console/jdk-a/bin")))
	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("beat 1: %v", err)
	}
	got := c.toolchainDirs(cfg)
	if got == nil || got.Revision != 1 || !reflect.DeepEqual(got.Dirs, []string{"/console/jdk-a/bin", "/opt/local/bin"}) {
		t.Fatalf("dispatch after push: %+v, want revision 1 [console, local]", got)
	}

	// Update: the console replaces its entry at a newer revision; the next
	// dispatch must not keep the removed directory.
	setDown(pushedConfig(2, tcPath(0, "/console/jdk-b/bin")))
	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("beat 2: %v", err)
	}
	got = c.toolchainDirs(cfg)
	if got == nil || got.Revision != 2 || !reflect.DeepEqual(got.Dirs, []string{"/console/jdk-b/bin", "/opt/local/bin"}) {
		t.Fatalf("dispatch after update: %+v, want revision 2 without jdk-a", got)
	}

	// Clear: a newer revision with an empty list removes only the console
	// entries; the local declarations keep applying under the new revision.
	setDown(&p.ExpectedPathConfig{Revision: 3, Paths: []p.ExpectedPath{}})
	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("beat 3: %v", err)
	}
	got = c.toolchainDirs(cfg)
	if got == nil || got.Revision != 3 || !reflect.DeepEqual(got.Dirs, []string{"/opt/local/bin"}) {
		t.Fatalf("dispatch after clear: %+v, want revision 3 local-only", got)
	}

	// The Server's idempotent resend of the same revision changes nothing.
	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("beat 4: %v", err)
	}
	got = c.toolchainDirs(cfg)
	if got == nil || got.Revision != 3 || !reflect.DeepEqual(got.Dirs, []string{"/opt/local/bin"}) {
		t.Fatalf("dispatch after resend: %+v, want revision 3 local-only unchanged", got)
	}
}

// An unknown-outcome failure (5xx) never rewrites the effective
// configuration: the next dispatch keeps exactly the last definitively
// installed revision, stale by design, and the failure surfaces instead of
// being silently dropped.
func TestToolchainDirsDispatchUnknownOutcomeKeepsCurrentConfig(t *testing.T) {
	installed := false
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if installed {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		installed = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.HeartbeatPathsResponse{
			ExpectedPaths: pushedConfig(1, tcPath(0, "/console/jdk-a/bin")),
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := discardLogClient(srv.URL)
	cfg := dispatchTestConfig()

	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("beat 1: %v", err)
	}
	if got := c.toolchainDirs(cfg); got == nil || got.Revision != 1 {
		t.Fatalf("dispatch after install: %+v, want revision 1", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := c.sendHeartbeat(ctx, p.RunnerSnapshot{})
	if err == nil {
		t.Fatal("the 5xx beat must surface its failure, not report success")
	}
	got := c.toolchainDirs(cfg)
	if got == nil || got.Revision != 1 || !reflect.DeepEqual(got.Dirs, []string{"/console/jdk-a/bin", "/opt/local/bin"}) {
		t.Fatalf("dispatch after unknown outcome: %+v, want revision 1 unchanged", got)
	}
}

// An old Server answers the heartbeat-paths route with the definitive 404
// and keeps serving the capabilities route: the dispatch then reads the
// local declarations only, revision 0, exactly like a Runner that never
// received a pushed configuration.
func TestToolchainDirsDispatchOldServerKeepsLocalOnly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/heartbeat-paths", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})
	mux.HandleFunc("/api/v1/exec/heartbeat-capabilities", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := discardLogClient(srv.URL)
	cfg := dispatchTestConfig()

	if err := beatPaths(t, c, p.RunnerSnapshot{}); err != nil {
		t.Fatalf("old-server beat: %v", err)
	}
	got := c.toolchainDirs(cfg)
	if got == nil || got.Revision != 0 || !reflect.DeepEqual(got.Dirs, []string{"/opt/local/bin"}) {
		t.Fatalf("dispatch on old server: %+v, want revision 0 local-only", got)
	}
}
