//go:build workbench

package server

import (
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
)

// Issue #1197 workbench serve fixture: hosts the exact runtime-usage
// acceptance environment as a real Server behind a real HTTP mux so the Web
// live adapter (apps/web/live/runtimeUsage1197.live.tsx) and the browser
// workbench can drive GET /api/usage/runtime and /api/usage against it.
// Test-tool scope only: it starts exclusively under this build tag and an
// explicit environment variable — no product switch anywhere.
//
// Run (bounds itself to the go test timeout; stop it by ending the test):
//
//	RUNTIME_USAGE_SERVE_ADDR=127.0.0.1:18091 \
//	  go test -tags workbench ./internal/server -run '^TestUsageRuntimeServe1197$' -count=1 -timeout 30m -v
//
// Authentication: admin:pw Basic on every /api read; the ops channel
// runner token stays exec-secret. Ordinary (unauthenticated) reads get 401.
//
// Stable fixture facts (all asserted by TestUsageRuntimeHistory1197):
//   - project demo, issue t1; team session sess-1197, instance inst-a on
//     runner 0123456789abcdef (a second runner fedcba9876543210 reports the
//     same-named model with a different credential — exact runner/scope).
//   - launch 7 (member worker): attempt 1 initial, failed with recorded
//     cause "rate_limit: upstream 429"; the fallback is its own actual
//     launch 8, attempt 2 failure-switch to backup, outcome confirmed. The
//     confirmed request anchors exactly one usage fact, RequestID req-7b
//     (tokens 100 in / 20 out).
//   - launch 9 (member worker-2): cooldown-skip (skipped position 0,
//     "cooling down until 02:05 after 429"), outcome unreported.
//   - launches 10/11 (member worker-3, instance inst-b): primary 429, the
//     fallback ended timeout — terminal class timeout; launch 12 (member
//     solo): first launch with no backup, unclassified cause → error.
//   - launch 13: selection citation whose bytes never landed → bounded gap.
//   - launches 14/15 (member rot): same request key claimed with two
//     different credentials → per-request attribution stays unknown.
//   - confirmed plan "Pro 计划" over runner A's credential only.
//   - intake: its own source, conversation conv-1197, key key-1197, one
//     confirmed request req-intake, credential NOT in the plan.
func TestUsageRuntimeServe1197(t *testing.T) {
	addr := os.Getenv("RUNTIME_USAGE_SERVE_ADDR")
	if addr == "" {
		t.Skip("RUNTIME_USAGE_SERVE_ADDR not set")
	}
	s, _, _ := rt1197Fixture(t)
	// The production handler assembly: the same connector the Server wires
	// in cmd/clickvibe-server (connector.New + s.Handler), so the Web live
	// adapter drives the real project list and console routes — not a test
	// stub.
	ui, err := connector.New(s, connector.Config{DataDir: t.TempDir()})
	if err != nil {
		t.Fatalf("connector: %v", err)
	}
	h := s.Handler(credentialRunnerToken, "admin", "pw", ui)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Logf("runtime-usage fixture serving on http://%s (admin:pw)", addr)
	select {
	case <-t.Context().Done():
		_ = srv.Close()
	case <-time.After(30 * time.Minute):
		_ = srv.Close()
	}
}
