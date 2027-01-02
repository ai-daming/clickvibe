//go:build workbench

package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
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
//     same-named model with a different credential, starts t2 under the new
//     default, and is then marked offline).
//   - t1's ident-worker uses the prior model (one initial archived selection).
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
	s, _, claim := rt1197Fixture(t)
	seedRuntimeUsageCohorts1197(t, s, claim)
	// Keep the online Runner online while the external driver runs.
	now := s.now()
	s.now = func() time.Time { return now }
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

func seedRuntimeUsageCohorts1197(t *testing.T, s *Server, oldClaim string) {
	t.Helper()
	s.leases.Lock()
	old := s.active[oldClaim]
	oldJob := old.Job
	for i := range old.snapshot.Members {
		member := &old.snapshot.Members[i]
		if member.ID == "ident-worker" {
			member.Model, member.Provider = "same-model", "openai"
		}
	}
	s.leases.Unlock()
	// The existing snapshot already distinguishes the fallback worker. Add
	// another member's original selection to represent the prior configuration.
	sum := rt1197Summary(28, 1, "ident-worker", rt1197InstA)
	sel := rt1197Selection(28, 1, "ident-worker", rt1197InstA, p.CredentialSelectionInitial,
		p.CredentialOutcomeUnreported, rt1197Cred("a"), "2026-03-01T01:58:00Z")
	rt1197Archive(t, s, oldJob, sum, sel, `{"version":1,"requests":1,"reported":0}`, nil)

	ctx := context.WithValue(t.Context(), claimRunnerKey{}, runnerIdentity{id: rt1197RunnerB})
	job, err := s.Claim(ctx)
	if err != nil || job.Claim == "" || job.Issue.ID != "t2" {
		t.Fatalf("claim new team: issue=%s err=%v", job.Issue.ID, err)
	}
	s.leases.Lock()
	s.active[job.Claim].Started = true
	s.leases.Unlock()
	raw, err := json.Marshal(p.TeamSnapshot{
		Session: "sess-1197-new", Instance: "inst-new",
		Members: []p.MemberSnapshot{{ID: "worker", Role: "worker", State: "running", Model: "proj-x", Provider: "openai"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(job.Claim, strings.NewReader(string(raw)), "", "")
	runtimeOfflineRunner(t, s, rt1197RunnerB)
}
