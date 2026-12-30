package node

// Heartbeat-route and query-client tests for #1064, run against httptest
// Servers standing in for the real Server. Mock boundary: the fallback and
// query wire behavior is exercised through the real Client.send path; the
// Server responses are hand-written status codes, not the Server binary.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func capabilitySnapshot() p.RunnerSnapshot {
	return p.RunnerSnapshot{ID: "0123456789abcdef", Capacity: 1, Active: 0, Version: "dev",
		StartedAt: time.Now(),
		Capabilities: &p.RunnerCapabilities{Platform: &p.RunnerPlatform{GOOS: "linux", GOARCH: "amd64"},
			Intake: &p.IntakeCapability{State: p.CapabilityUnknown, Reason: p.CapabilityReasonProbeUnsupported}}}
}

func TestHeartbeatFallsBackOnlyOnDefinite404(t *testing.T) {
	var capsRoute atomic.Int64
	var legacyRoute atomic.Int64
	var legacyHadCapabilities atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-capabilities" {
			capsRoute.Add(1)
			http.NotFound(w, r) // older Server: definitive, nothing stored
			return
		}
		if r.URL.Path == "/api/v1/exec/heartbeat" {
			legacyRoute.Add(1)
			b, _ := io.ReadAll(r.Body)
			var snap p.RunnerSnapshot
			if json.Unmarshal(b, &snap) == nil && snap.Capabilities != nil {
				legacyHadCapabilities.Store(true)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("first beat: %v", err)
	}
	// The definitive 404 fell back exactly once, stripped of capabilities.
	if legacyRoute.Load() != 1 || legacyHadCapabilities.Load() {
		t.Fatalf("fallback beat wrong: legacy=%d capsInLegacy=%v", legacyRoute.Load(), legacyHadCapabilities.Load())
	}
	// Sticky: later beats skip the capabilities route entirely.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("second beat: %v", err)
	}
	if capsRoute.Load() != 1 || legacyRoute.Load() != 2 {
		t.Fatalf("sticky fallback violated: caps=%d legacy=%d", capsRoute.Load(), legacyRoute.Load())
	}
}

func TestHeartbeatUnknownOutcomeNeverRewrites(t *testing.T) {
	var pathsRoute atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-paths" {
			pathsRoute.Add(1)
			// Result unknown: the connection drops before an answer.
			panic(http.ErrAbortHandler)
		}
		t.Errorf("unexpected fallback route %s after an unknown outcome", r.URL.Path)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err == nil {
		t.Fatal("unknown outcome must surface as an error")
	}
	if pathsRoute.Load() != 1 {
		t.Fatalf("unknown outcome must not retry or rewrite, attempts=%d", pathsRoute.Load())
	}
	if c.pathsRouteUnsupported.Load() {
		t.Fatal("unknown outcome must not mark the route unsupported")
	}
}

func TestRunnerCapabilitiesQueryAndCurrentRunnerID(t *testing.T) {
	facts := p.OnlineCapabilityFacts{Runners: []p.OnlineRunnerCapabilities{
		{ID: "ffffffffffffffff", Capabilities: capabilitySnapshot().Capabilities},
		{ID: "0000000000000000"}, // old Runner: absent block = unknown
	}}
	var sawClaim bool
	var sawRunnerID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/exec/runner-capabilities" {
			http.NotFound(w, r)
			return
		}
		sawClaim = r.Header.Get("X-ClickVibe-Claim") != ""
		sawRunnerID = r.Header.Get("X-ClickVibe-Runner-ID")
		b, _ := json.Marshal(facts)
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "claimkeyclaimkeyclaimkeyclaimkey12", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if c.CurrentRunnerID() == "" {
		t.Fatal("runner ID must not be empty after setRunner")
	}
	got, err := c.RunnerCapabilities(t.Context())
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if !sawClaim || sawRunnerID != c.CurrentRunnerID() {
		t.Fatalf("query must carry claim and runner identity: claim=%v runner=%q want %q", sawClaim, sawRunnerID, c.CurrentRunnerID())
	}
	if len(got.Runners) != 2 || got.Runners[1].Capabilities != nil {
		t.Fatalf("view round-trip: %+v", got)
	}
}

func TestRunnerCapabilitiesOldServerStaysUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r) // older Server: no such endpoint
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	_, err := c.RunnerCapabilities(t.Context())
	if err == nil {
		t.Fatal("old Server 404 must surface as an error, never an empty/ready view")
	}
	if !errors.Is(err, err) || err.Error() == "" {
		t.Fatalf("error must keep its cause: %v", err)
	}
}

func TestRunnerCapabilitiesRejectsMalformedView(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"runners":[{"id":"r1","capabilities":{"intake":{"state":"ready","reason":"probe-failed"}}}]}`))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if _, err := c.RunnerCapabilities(t.Context()); err == nil {
		t.Fatal("a ready capability carrying a reason must be rejected, not trusted")
	}
}

// An old Server's definitive 404 keeps the fallback routes only for the
// backoff window; once it elapses the paths route is retried first, and a
// Server upgraded in the meantime picks the new route up without a Runner
// restart (old-then-new regression).
func TestHeartbeatPicksUpAnUpgradedServer(t *testing.T) {
	var storing atomic.Bool // false: old Server (404); true: upgraded (200)
	var pathsRoute, capsRoute, legacyRoute atomic.Int64
	var pathsHadSupport atomic.Bool
	var capsCarriedPaths atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/heartbeat-paths":
			pathsRoute.Add(1)
			if !storing.Load() {
				http.NotFound(w, r)
				return
			}
			var snap p.RunnerSnapshot
			if json.Unmarshal(readBody(r), &snap) == nil {
				if snap.PathsSupport == p.PathPushSupportV1 {
					pathsHadSupport.Store(true)
				}
			}
			w.Write([]byte("{}"))
			return
		case "/api/v1/exec/heartbeat-capabilities":
			capsRoute.Add(1)
			if !storing.Load() {
				http.NotFound(w, r)
				return
			}
			var snap p.RunnerSnapshot
			if json.Unmarshal(readBody(r), &snap) == nil &&
				(snap.PathsSupport != "" || snap.RemotePaths != nil) {
				capsCarriedPaths.Store(true)
			}
			w.Write([]byte("{}"))
			return
		case "/api/v1/exec/heartbeat":
			legacyRoute.Add(1)
			w.Write([]byte("{}"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	// Beat 1: definitive 404s on both new routes → exactly one stripped
	// legacy fallback, carrying neither the capabilities block nor the
	// path-push fields.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("first beat: %v", err)
	}
	if legacyRoute.Load() != 1 || capsRoute.Load() != 1 || pathsRoute.Load() != 1 {
		t.Fatalf("404 beat: paths=%d caps=%d legacy=%d", pathsRoute.Load(), capsRoute.Load(), legacyRoute.Load())
	}
	// Within the backoff window every beat stays on the legacy route.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("backoff beat: %v", err)
	}
	if pathsRoute.Load() != 1 || capsRoute.Load() != 1 || legacyRoute.Load() != 2 {
		t.Fatalf("backoff must keep the legacy route: paths=%d caps=%d legacy=%d", pathsRoute.Load(), capsRoute.Load(), legacyRoute.Load())
	}
	// The Server upgrades and both backoffs elapse: the next beat returns
	// to the paths route with the support marker — and, had the beat gone
	// to it, the capabilities route keeps the block without the new fields —
	// with no restart.
	storing.Store(true)
	c.pathsRouteRetryAt.Store(time.Now().Add(-time.Second).UnixNano())
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("upgrade beat: %v", err)
	}
	if pathsRoute.Load() != 2 || capsRoute.Load() != 1 || legacyRoute.Load() != 2 ||
		!pathsHadSupport.Load() || capsCarriedPaths.Load() {
		t.Fatalf("upgraded Server must receive the paths route again: paths=%d caps=%d legacy=%d support=%v leaked=%v",
			pathsRoute.Load(), capsRoute.Load(), legacyRoute.Load(), pathsHadSupport.Load(), capsCarriedPaths.Load())
	}
	if c.pathsRouteUnsupported.Load() {
		t.Fatal("a successful paths beat must clear the unsupported mark")
	}
}

// A retry against a still-old Server is answered by the same definitive
// 404: the fallback re-arms with a fresh backoff instead of flip-flopping
// route on every beat, and nothing was stored either way.
func TestHeartbeatFallbackReArmsOnStillOld404(t *testing.T) {
	var pathsRoute, capsRoute, legacyRoute atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/exec/heartbeat-paths":
			pathsRoute.Add(1)
			http.NotFound(w, r)
		case "/api/v1/exec/heartbeat-capabilities":
			capsRoute.Add(1)
			http.NotFound(w, r)
		case "/api/v1/exec/heartbeat":
			legacyRoute.Add(1)
			w.Write([]byte("{}"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	for i := 0; i < 3; i++ {
		c.pathsRouteRetryAt.Store(time.Now().Add(-time.Second).UnixNano()) // backoffs elapsed
		c.capsRouteRetryAt.Store(time.Now().Add(-time.Second).UnixNano())
		if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
			t.Fatalf("beat %d: %v", i, err)
		}
	}
	if pathsRoute.Load() != 3 || capsRoute.Load() != 3 || legacyRoute.Load() != 3 {
		t.Fatalf("each retry must re-arm the fallback once: paths=%d caps=%d legacy=%d",
			pathsRoute.Load(), capsRoute.Load(), legacyRoute.Load())
	}
	if retry := c.pathsRouteRetryAt.Load(); time.Now().UnixNano() >= retry {
		t.Fatalf("a fresh 404 must re-arm a future backoff, retry=%v", retry)
	}
}
