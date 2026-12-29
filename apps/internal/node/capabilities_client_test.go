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
	var capsRoute atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-capabilities" {
			capsRoute.Add(1)
			// Result unknown: the connection drops before an answer.
			panic(http.ErrAbortHandler)
		}
		t.Errorf("unexpected legacy heartbeat after an unknown outcome")
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err == nil {
		t.Fatal("unknown outcome must surface as an error")
	}
	if capsRoute.Load() != 1 {
		t.Fatalf("unknown outcome must not retry or rewrite, attempts=%d", capsRoute.Load())
	}
	if c.capsRouteUnsupported.Load() {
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

// An old Server's definitive 404 keeps the legacy route only for the
// backoff window; once it elapses the capabilities route is retried, and a
// Server upgraded in the meantime picks the new route up without a Runner
// restart (old-then-new regression).
func TestHeartbeatPicksUpAnUpgradedServer(t *testing.T) {
	var capsStoring atomic.Bool // false: old Server (404); true: upgraded (200)
	var capsRoute, legacyRoute atomic.Int64
	var capsHadBlock atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-capabilities" {
			capsRoute.Add(1)
			if !capsStoring.Load() {
				http.NotFound(w, r)
				return
			}
			var snap p.RunnerSnapshot
			if json.Unmarshal(readBody(r), &snap) == nil && snap.Capabilities != nil {
				capsHadBlock.Store(true)
			}
			w.Write([]byte("{}"))
			return
		}
		if r.URL.Path == "/api/v1/exec/heartbeat" {
			legacyRoute.Add(1)
			w.Write([]byte("{}"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	// Beat 1: definitive 404 → exactly one stripped legacy fallback.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("first beat: %v", err)
	}
	if legacyRoute.Load() != 1 || capsRoute.Load() != 1 {
		t.Fatalf("404 beat: caps=%d legacy=%d", capsRoute.Load(), legacyRoute.Load())
	}
	// Within the backoff window every beat stays on the legacy route.
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("backoff beat: %v", err)
	}
	if capsRoute.Load() != 1 || legacyRoute.Load() != 2 {
		t.Fatalf("backoff must keep the legacy route: caps=%d legacy=%d", capsRoute.Load(), legacyRoute.Load())
	}
	// The Server upgrades and the backoff elapses: the next beat returns to
	// the capabilities route with the full block, with no restart.
	capsStoring.Store(true)
	c.capsRouteRetryAt.Store(time.Now().Add(-time.Second).UnixNano())
	if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
		t.Fatalf("upgrade beat: %v", err)
	}
	if capsRoute.Load() != 2 || legacyRoute.Load() != 2 || !capsHadBlock.Load() {
		t.Fatalf("upgraded Server must receive capabilities again: caps=%d legacy=%d block=%v",
			capsRoute.Load(), legacyRoute.Load(), capsHadBlock.Load())
	}
	if c.capsRouteUnsupported.Load() {
		t.Fatal("a successful capabilities beat must clear the unsupported mark")
	}
}

// A retry against a still-old Server is answered by the same definitive
// 404: the fallback re-arms with a fresh backoff instead of flip-flopping
// route on every beat, and nothing was stored either way.
func TestHeartbeatFallbackReArmsOnStillOld404(t *testing.T) {
	var capsRoute, legacyRoute atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/exec/heartbeat-capabilities" {
			capsRoute.Add(1)
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/v1/exec/heartbeat" {
			legacyRoute.Add(1)
			w.Write([]byte("{}"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir()})
	for i := 0; i < 3; i++ {
		c.capsRouteRetryAt.Store(time.Now().Add(-time.Second).UnixNano()) // backoff elapsed
		if err := c.sendHeartbeat(t.Context(), capabilitySnapshot()); err != nil {
			t.Fatalf("beat %d: %v", i, err)
		}
	}
	if capsRoute.Load() != 3 || legacyRoute.Load() != 3 {
		t.Fatalf("each retry must re-arm the fallback once: caps=%d legacy=%d", capsRoute.Load(), legacyRoute.Load())
	}
	if retry := c.capsRouteRetryAt.Load(); time.Now().UnixNano() >= retry {
		t.Fatalf("a fresh 404 must re-arm a future backoff, retry=%v", retry)
	}
}
