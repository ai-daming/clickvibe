package node

// Issue #1079 tests: the AI CLI probe and the two custom path classes.
// Unit rules run against script fixtures; the sandbox cases run the real
// platform isolation (macOS sandbox-exec / Linux bwrap) whenever the
// environment permits, and skip honestly when the isolation tool is
// absent. The Serve case runs the real startup and periodic heartbeat
// against a test peer with the default configuration, asserting the
// observed blocks ride the existing #1064 capabilities route.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// scriptFixture writes an executable shell script with the given body.
func scriptFixture(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func probeConfig(t *testing.T, toolchain, cli []string) Config {
	return Config{
		Capacity: 1, PollSeconds: 1,
		Models:         p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}},
		ToolchainPaths: toolchain,
		CLIPaths:       cli,
	}
}

// A single process-wide canary: can this environment actually apply the
// platform isolation boundary? Some contained hosts (including the agent
// runtime) deny nested sandbox-exec; there the probe must fail closed to
// unknown/probe-failed, and the sandbox success/denial cases record that
// gap instead of pretending to run.
var sandboxCanary struct {
	once sync.Once
	ok   bool
}

func sandboxBoundaryUsable() bool {
	sandboxCanary.once.Do(func() {
		dir, err := os.MkdirTemp("", "cvcliprobe-")
		if err != nil {
			return
		}
		defer os.RemoveAll(dir)
		boxed, err := team.SandboxArgvRead([]string{"/bin/echo", "ok"}, dir, []string{dir}, []string{"/bin/echo"})
		if err != nil {
			return
		}
		_, _, err = boundedCommand(context.Background(), boxed, dir, probeEnv(dir, "/bin/echo"))
		sandboxCanary.ok = err == nil
	})
	return sandboxCanary.ok
}

func validateResult(t *testing.T, res *cliProbeResult) {
	t.Helper()
	caps := p.RunnerCapabilities{CLITools: res.tools, ModelCatalog: res.models, CustomPaths: res.paths}
	if err := caps.Validate(); err != nil {
		t.Fatalf("probe produced an invalid capability block: %v\n%+v", err, caps)
	}
}

// A CLI absent from the probe PATH reports unavailable with the fixed
// not-found reason, never a guess or a host fact.
func TestProbeCLIMissing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	if len(res.tools) != 3 {
		t.Fatalf("tools = %+v, want exactly claude/codex/pi", res.tools)
	}
	for _, o := range res.tools {
		if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonNotFound || o.Version != "" {
			t.Fatalf("missing CLI reported %+v, want unavailable/not-found without a version", o)
		}
	}
}

// A CLI the sandbox can launch reports available with a sanitized version
// and an available sandbox observation; the auth block follows the
// composed hook (unknown/probe-unsupported for this build's default).
func TestProbeCLIAvailableWithRealSandbox(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "claude"), `echo "claude 9.9.9 (fixture)"`)
	t.Setenv("PATH", dir)
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	var claude *p.CLIToolObservation
	for i := range res.tools {
		if res.tools[i].Name == p.CLIToolClaude {
			claude = &res.tools[i]
		}
	}
	if claude == nil {
		t.Fatal("claude observation missing")
	}
	if usable := team.SandboxToolUsable(); usable != nil || !sandboxBoundaryUsable() {
		// No real isolation tool, or the host denies applying the boundary:
		// the probe must conclude unknown, never substitute a host-side
		// direct run. Recorded environment gap, not a product failure.
		if claude.State != p.ObservationUnknown || claude.Reason != p.CapabilityReasonProbeFailed || claude.Version != "" {
			t.Fatalf("without a usable sandbox boundary claude = %+v, want unknown/probe-failed without a version", claude)
		}
		return
	}
	if claude.State != p.ObservationAvailable || claude.Version == "" ||
		claude.Sandbox == nil || claude.Sandbox.State != p.ObservationAvailable {
		t.Fatalf("claude = %+v, want available with version and sandbox available", claude)
	}
	if claude.Auth == nil || claude.Auth.State != p.AuthUnknown || claude.Auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("claude auth = %+v, want unknown/probe-unsupported from the default hook", claude.Auth)
	}
	for _, m := range res.models {
		if m.CLI == p.CLIToolClaude {
			t.Fatal("an absent model list must omit the catalog, not emit an empty one")
		}
	}
}

// A CLI the sandbox refuses to launch reports unavailable with the fixed
// sandbox-refused reason (#1024's Mac case) and never a version, even
// though the binary runs fine outside the boundary.
func TestProbeCLISandboxRefused(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary; the refusal path needs a working sandbox")
	}
	deny := filepath.Join(t.TempDir(), "cvprobe-deny")
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "codex"), "if echo x > \""+deny+"\" 2>/dev/null; then\n  echo wrote\n  exit 0\nfi\necho denied\nexit 3\n")
	defer os.Remove(deny)
	t.Setenv("PATH", dir)
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	var codex *p.CLIToolObservation
	for i := range res.tools {
		if res.tools[i].Name == p.CLIToolCodex {
			codex = &res.tools[i]
		}
	}
	if codex == nil {
		t.Fatal("codex observation missing")
	}
	if codex.State != p.ObservationUnavailable || codex.Reason != p.CLIReasonSandboxRefused ||
		codex.Sandbox == nil || codex.Sandbox.State != p.ObservationUnavailable || codex.Sandbox.Reason != p.CLIReasonSandboxRefused {
		t.Fatalf("codex = %+v, want unavailable/sandbox-refused in both blocks", codex)
	}
	if codex.Version != "" {
		t.Fatalf("a refused CLI must not report a version, got %q", codex.Version)
	}
	if _, err := os.Stat(deny); err == nil {
		// The only permitted write came from the unsandboxed direct run.
		if err := os.Remove(deny); err != nil {
			t.Fatal(err)
		}
	}
}

// A CLI that hangs past the probe's bound reports unavailable/timeout; the
// pass itself stays bounded and never leaks past the caller's context.
func TestProbeCLITimeout(t *testing.T) {
	old := cliCommandBound
	cliCommandBound = 300 * time.Millisecond
	defer func() { cliCommandBound = old }()
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "pi"), `sleep 30`)
	t.Setenv("PATH", dir)
	start := time.Now()
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("the pass waited %v for a hung CLI", elapsed)
	}
	validateResult(t, res)
	wantReason := p.CLIReasonTimeout
	if !sandboxBoundaryUsable() {
		wantReason = p.CapabilityReasonProbeFailed // fail closed: the boundary itself is unusable
	}
	for _, o := range res.tools {
		if o.Name == p.CLIToolPi {
			if (o.State != p.ObservationUnavailable && o.State != p.ObservationUnknown) || o.Reason != wantReason {
				t.Fatalf("hung pi = %+v, want %s in both blocks", o, wantReason)
			}
			if sandboxBoundaryUsable() && (o.Sandbox == nil || o.Sandbox.Reason != wantReason) {
				t.Fatalf("hung pi sandbox = %+v, want %s", o.Sandbox, wantReason)
			}
		}
	}
}

// Both custom path classes resolve through ResolveDeclaredPath and report
// by kind plus zero-based configuration order; a cli declaration resolves
// into the actual known CLI probe (overriding PATH), a toolchain
// declaration reports only supported development tools, and an invalid
// declaration reports unavailable/path-invalid.
func TestProbeCustomPathsBothKinds(t *testing.T) {
	toolDir := t.TempDir()
	scriptFixture(t, filepath.Join(toolDir, "go"), `echo "go1.99 fixture"`)
	scriptFixture(t, filepath.Join(toolDir, "codex"), `echo "impostor"`) // never an AI CLI identity
	cliFile := filepath.Join(t.TempDir(), "codex")
	scriptFixture(t, cliFile, `while [ "$1" = "login" ]; do echo "not logged in"; exit 1; done
echo "codex 1.2.3 fixture"
exit 0
`)
	empty := t.TempDir()
	t.Setenv("PATH", empty) // no ambient claude/codex/pi
	cfg := probeConfig(t, []string{toolDir, filepath.Join(empty, "missing")}, []string{cliFile, filepath.Join(empty, "gone")})
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)

	if len(res.paths) != 4 {
		t.Fatalf("paths = %+v, want four observations", res.paths)
	}
	tc0, tc1 := res.paths[0], res.paths[1]
	if tc0.Kind != p.PathKindToolchain || tc0.Index != 0 || tc0.State != p.ObservationAvailable {
		t.Fatalf("toolchain[0] = %+v", tc0)
	}
	if len(tc0.Tools) != 1 || tc0.Tools[0].Name != "go" || tc0.Tools[0].Version == "" {
		t.Fatalf("toolchain[0] tools = %+v, want go with a version and no codex identity", tc0.Tools)
	}
	if tc1.State != p.ObservationUnavailable || tc1.Reason != p.CLIReasonPathInvalid {
		t.Fatalf("toolchain[1] = %+v, want unavailable/path-invalid", tc1)
	}
	cli0, cli1 := res.paths[2], res.paths[3]
	if cli0.Kind != p.PathKindCLI || cli0.Index != 0 || cli0.State != p.ObservationAvailable ||
		len(cli0.Tools) != 1 || cli0.Tools[0].Name != p.CLIToolCodex {
		t.Fatalf("cli[0] = %+v", cli0)
	}
	if cli1.State != p.ObservationUnavailable || cli1.Reason != p.CLIReasonPathInvalid {
		t.Fatalf("cli[1] = %+v, want unavailable/path-invalid", cli1)
	}
	// The custom cli declaration resolved into the actual codex probe,
	// even though PATH carries no codex: available through the sandbox,
	// with the fixture's version and the default hook's auth conclusion
	// (the fixture answers "not logged in" to a login query).
	var codex *p.CLIToolObservation
	for i := range res.tools {
		if res.tools[i].Name == p.CLIToolCodex {
			codex = &res.tools[i]
		}
	}
	if codex == nil {
		t.Fatal("custom cli path did not resolve into a codex probe")
	}
	if team.SandboxToolUsable() == nil && sandboxBoundaryUsable() &&
		(codex.State != p.ObservationAvailable || codex.Version == "") {
		t.Fatalf("codex via custom path = %+v, want available with a version", codex)
	}
	for _, o := range res.tools {
		if o.Name == p.CLIToolClaude && o.Reason != p.CLIReasonNotFound {
			t.Fatalf("claude = %+v, want not-found on an empty PATH", o)
		}
	}
}

// Raw external output never travels: the sanitizers keep only a first,
// bounded, path-free, control-free line.
func TestVersionSanitization(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1.2.3\nmore\n", "1.2.3"},
		{"  spaced out\t\n", "spaced out"},
		{"trailing\x00ctrl\x07\n", "trailingctrl"},
		{"/usr/local/bin/x\n", ""},
		{"weird\\path\n", ""},
		{"~/tilde\n", ""},
		{"", ""},
		{strings.Repeat("x", 100) + "\n", strings.Repeat("x", 64)},
	}
	for _, c := range cases {
		if got := sanitizeVersion(c.in); got != c.want {
			t.Fatalf("sanitizeVersion(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if sanitizeVersion("a/b\n") != "" {
		t.Fatal("a path-shaped version must never travel")
	}
}

// The heartbeat merges the latest completed pass atomically: no pass, no
// blocks; one pass, exactly its blocks — a beat never probes inline.
func TestHeartbeatMergesLatestCompletedCLIProbe(t *testing.T) {
	c := NewClient("http://test.invalid", "tok", "", "")
	caps := c.probeBaseCapabilities(context.Background())
	if caps.CLITools != nil || caps.ModelCatalog != nil || caps.CustomPaths != nil {
		t.Fatal("without a completed pass the blocks must stay omitted")
	}
	c.cliProbe.Store(&cliProbeResult{
		tools:  []p.CLIToolObservation{{Name: p.CLIToolCodex, State: p.ObservationAvailable, Version: "1.0"}},
		models: []p.CLIModels{{CLI: p.CLIToolCodex, Models: []string{"gpt-5"}}},
		paths:  []p.PathObservation{{Kind: p.PathKindToolchain, Index: 0, State: p.ObservationAvailable}},
	})
	caps = c.probeBaseCapabilities(context.Background())
	if err := caps.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(caps.CLITools) != 1 || caps.CLITools[0].Version != "1.0" ||
		len(caps.ModelCatalog) != 1 || len(caps.CustomPaths) != 1 {
		t.Fatalf("the completed pass did not reach the beat: %+v", caps)
	}
	// The legacy #1064 observations are unchanged beside the new blocks.
	if caps.Intake == nil || caps.Intake.State != p.CapabilityUnknown {
		t.Fatalf("intake drifted: %+v", caps.Intake)
	}
}

// The probe loop publishes its first completed pass promptly and stops on
// cancellation; the published pointer is always a whole pass.
func TestCLIProbeLoopPublishesAndStops(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "claude"), `echo "claude 1.0 loop"`)
	t.Setenv("PATH", dir)
	cfg := probeConfig(t, nil, nil)
	c := NewClient("http://test.invalid", "tok", "", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); cliProbeLoop(ctx, c, cfg) }()
	deadline := time.After(5 * time.Second)
	var res *cliProbeResult
	for res == nil {
		select {
		case <-deadline:
			t.Fatal("the loop never published a first pass")
		default:
		}
		res = c.cliProbe.Load()
		if res == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the loop ignored cancellation")
	}
	validateResult(t, res)
}

// Real Serve startup and periodic heartbeat: with the default
// configuration and custom path declarations, the #1079 blocks ride the
// existing #1064 capabilities heartbeat route within the first beats,
// next to the unchanged legacy observations.
func TestServeHeartbeatCarriesCLIProbeBlocks(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "pi"), `echo "pi 0.1 fixture"`)
	toolDir := t.TempDir()
	scriptFixture(t, filepath.Join(toolDir, "go"), `echo "go1.99 serve"`)
	cliFile := filepath.Join(t.TempDir(), "pi")
	scriptFixture(t, cliFile, `echo "pi serve"`)
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	cfg := probeConfig(t, []string{toolDir}, []string{cliFile})
	cfg.Runtime = t.TempDir()

	var mu sync.Mutex
	var snaps []p.RunnerSnapshot
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/claim/queue", func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); w.WriteHeader(204) })
	for _, path := range []string{"/api/v1/exec/claim", "/api/v1/exec/claim/work"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); w.WriteHeader(204) })
	}
	mux.HandleFunc("/api/v1/exec/heartbeat-capabilities", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		err := json.Unmarshal(readBody(r), &s)
		mu.Lock()
		snaps = append(snaps, s)
		mu.Unlock()
		if err != nil {
			t.Errorf("bad heartbeat body: %v", err)
		}
		w.Write([]byte("{}"))
	})
	srv := httptest.NewTestServer(t, mux)
	previous := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	cfg.Server = srv.URL
	cancel, serveErr := serveNode(t, cfg)
	defer stopServe(t, cancel, serveErr)

	// The first beat may legitimately precede the first completed pass;
	// within the first beats the blocks must arrive, boundedly.
	deadline := time.After(13 * time.Second)
	var found *p.RunnerSnapshot
	for found == nil {
		select {
		case <-deadline:
			t.Fatalf("no capabilities heartbeat carried the CLI probe blocks; beats=%+v", len(snaps))
		default:
		}
		mu.Lock()
		for i := range snaps {
			s := snaps[i]
			if s.Capabilities != nil && len(s.Capabilities.CLITools) > 0 {
				found = &snaps[i]
			}
		}
		mu.Unlock()
		if found == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	caps := found.Capabilities
	if err := caps.Validate(); err != nil {
		t.Fatal(err)
	}
	var pi *p.CLIToolObservation
	for i := range caps.CLITools {
		if caps.CLITools[i].Name == p.CLIToolPi {
			pi = &caps.CLITools[i]
		}
	}
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	if usable && (pi.State != p.ObservationAvailable || pi.Version == "" || pi.Sandbox == nil || pi.Sandbox.State != p.ObservationAvailable) {
		t.Fatalf("pi = %+v, want available with version and sandbox available via the custom cli path", pi)
	}
	if !usable && (pi.State != p.ObservationUnknown || pi.Reason != p.CapabilityReasonProbeFailed) {
		t.Fatalf("pi = %+v, want fail-closed unknown/probe-failed on a host that denies the boundary", pi)
	}
	var toolOK, cliOK bool
	for _, o := range caps.CustomPaths {
		if o.Kind == p.PathKindToolchain && o.Index == 0 && o.State == p.ObservationAvailable && len(o.Tools) == 1 && o.Tools[0].Name == "go" {
			toolOK = true
		}
		if o.Kind == p.PathKindCLI && o.Index == 0 && o.State == p.ObservationAvailable && len(o.Tools) == 1 && o.Tools[0].Name == p.CLIToolPi {
			cliOK = true
		}
	}
	if !toolOK || !cliOK {
		t.Fatalf("custom path observations incomplete: %+v", caps.CustomPaths)
	}
	if caps.Platform == nil || caps.Intake == nil || len(caps.ModelLogins) == 0 {
		t.Fatalf("legacy #1064 observations drifted: %+v", caps)
	}
	if found.ID == "" || found.Version == "" || found.Capacity != 1 {
		t.Fatalf("identity fields drifted: %+v", found)
	}
}
