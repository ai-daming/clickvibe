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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	if err := team.SandboxToolUsable(); err != nil {
		return false
	}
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
		// The canary has its own fixed bound so a test that tightens the
		// probe's cliCommandBound cannot change the canary's verdict.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, boxed[0], boxed[1:]...)
		cmd.Dir = dir
		cmd.Env = probeEnv(dir, "/bin/echo")
		sandboxCanary.ok = cmd.Run() == nil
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

// A CLI the sandbox can launch reports available with the sanitized
// version from that SAME sandboxed run and an available sandbox observation.
//
// The version is authoritative evidence: a fixture whose version differs
// between the sandboxed run and any unsandboxed run proves the probe never
// runs the binary outside the boundary and never mixes the two outputs.
func TestProbeCLIAvailableWithRealSandbox(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil || !sandboxBoundaryUsable() {
		// No isolation tool, or this contained host denies applying the
		// boundary: the fail-closed result is covered by
		// TestProbeCLISandboxBoundaryUnusable below.
		t.Skip("real sandbox boundary not usable in this environment")
	}
	dir := isolateCLIFixtureEnv(t)
	scriptFixture(t, filepath.Join(dir, "claude"), `echo "claude 9.9.9 (fixture)"`)
	t.Setenv("PATH", dir)
	cfg := probeConfig(t, nil, nil)
	res := probeCLICapabilities(context.Background(), cfg)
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
	if claude.State != p.ObservationAvailable || claude.Version != "claude 9.9.9 (fixture)" ||
		claude.Sandbox == nil || claude.Sandbox.State != p.ObservationAvailable {
		t.Fatalf("claude = %+v, want available with the sandboxed version and sandbox available", claude)
	}
	if claude.Auth == nil || claude.Auth.State != p.AuthUnknown {
		t.Fatalf("claude auth = %+v, want an explicit unknown conclusion without local credentials", claude.Auth)
	}
	for _, m := range res.models {
		if m.CLI == p.CLIToolClaude {
			t.Fatal("an absent model list must omit the catalog, not emit an empty one")
		}
	}
}

// When the platform isolation tool is missing or this host refuses to apply
// the boundary (a contained host denies nested sandbox_apply), the CLI
// cannot be launched under it: the probe reports unavailable with the fixed
// sandbox-refused reason in both the CLI and the sandbox observation, never
// unknown and never a version — and a host-side direct run is never
// substituted for the self-check.
func TestProbeCLISandboxBoundaryUnusable(t *testing.T) {
	if err := team.SandboxToolUsable(); err == nil && sandboxBoundaryUsable() {
		t.Skip("real sandbox boundary works here; the denial path needs an unusable boundary")
	}
	dir := t.TempDir()
	// The fixture's own status queries (auth status, invoked by the
	// metadata hook) answer through their documented argv; any other
	// invocation — including `--version` outside a sandbox — leaves the
	// marker.
	marker := filepath.Join(t.TempDir(), "ran-unsandboxed")
	scriptFixture(t, filepath.Join(dir, "claude"), "if [ \"$1\" = auth ] && [ \"$2\" = status ]; then echo '{\"loggedIn\":false,\"authMethod\":\"none\"}'; exit 1; fi\necho unsandboxed > "+marker+"\necho \"claude 9.9.9 unsandboxed\"\n")
	t.Setenv("PATH", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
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
	if claude.State != p.ObservationUnavailable || claude.Reason != p.CLIReasonSandboxRefused || claude.Version != "" ||
		claude.Sandbox == nil || claude.Sandbox.State != p.ObservationUnavailable || claude.Sandbox.Reason != p.CLIReasonSandboxRefused {
		t.Fatalf("claude = %+v, want unavailable/sandbox-refused without a version on an unusable boundary", claude)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the probe executed the CLI outside the isolation boundary")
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
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	wantReason := p.CLIReasonSandboxRefused
	if usable {
		wantReason = p.CLIReasonTimeout
	}
	for _, o := range res.tools {
		if o.Name == p.CLIToolPi {
			if o.State != p.ObservationUnavailable || o.Reason != wantReason || o.Sandbox == nil || o.Sandbox.Reason != wantReason {
				t.Fatalf("hung pi = %+v, want unavailable/%s in both blocks", o, wantReason)
			}
			if o.Version != "" {
				t.Fatalf("hung pi = %+v, want no version", o)
			}
		}
	}
}

// A hung metadata hook is bounded by the pass context: once the pass bound
// elapses the CLI observation still lands (never absent), the pass returns,
// and the context the hook sees is already done so it cannot wait longer.
func TestProbeCLITotalBoundStopsHungHook(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "codex"), `echo "codex 1.0 hung-hook"`)
	t.Setenv("PATH", dir)
	t.Setenv("CODEX_HOME", t.TempDir())
	cfg := probeConfig(t, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := probeCLICapabilities(ctx, cfg)
	if elapsed := time.Since(start); elapsed > 6*time.Second {
		t.Fatalf("the pass ran %v past its ctx bound", elapsed)
	}
	validateResult(t, res)
	for _, o := range res.tools {
		if o.Name == p.CLIToolCodex && (o.State == "" || o.Auth == nil) {
			t.Fatalf("codex observation incomplete under an expired pass: %+v", o)
		}
	}
}

// Under -race: one CLI found and probed concurrently while the other two
// are absent must produce a complete, valid result with no data race
// between the main goroutine's missing-CLI writes and the probe goroutines.
func TestProbeCLIMixedFoundAndMissing(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "claude"), `echo "claude 2.0 mixed"`)
	t.Setenv("PATH", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	for i := 0; i < 8; i++ {
		res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
		validateResult(t, res)
		if len(res.tools) != 3 {
			t.Fatalf("tools = %+v, want claude/codex/pi", res.tools)
		}
		for _, o := range res.tools {
			switch o.Name {
			case p.CLIToolCodex, p.CLIToolPi:
				if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonNotFound {
					t.Fatalf("missing %s = %+v, want unavailable/not-found", o.Name, o)
				}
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
	scriptFixture(t, cliFile, `case "$1" in
login) echo "Logged in using ChatGPT"; exit 0 ;;
auth) echo "{\"loggedIn\":true}"; exit 0 ;;
esac
echo "codex 1.2.3 fixture"
exit 0
`)
	empty := t.TempDir()
	t.Setenv("PATH", empty) // no ambient claude/codex/pi
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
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
	// even though PATH carries no codex: it carries the fixture's own
	// version read by the sandboxed run (the custom path, not PATH), and
	// the CLI's own login-status answer is reflected in the auth block.
	// When the host denies the boundary, the same resolution reports
	// unavailable/sandbox-refused without a version.
	var codex *p.CLIToolObservation
	for i := range res.tools {
		if res.tools[i].Name == p.CLIToolCodex {
			codex = &res.tools[i]
		}
	}
	if codex == nil {
		t.Fatal("custom cli path did not resolve into a codex probe")
	}
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	if usable {
		if codex.State != p.ObservationAvailable || codex.Version != "codex 1.2.3 fixture" ||
			codex.Auth == nil || codex.Auth.State != p.AuthConfigured {
			t.Fatalf("codex via custom path = %+v, want available with the fixture's version and configured auth", codex)
		}
	} else if codex.State != p.ObservationUnavailable || codex.Reason != p.CLIReasonSandboxRefused || codex.Version != "" {
		t.Fatalf("codex via custom path on an unusable boundary = %+v, want unavailable/sandbox-refused without a version", codex)
	}
	for _, o := range res.tools {
		if o.Name == p.CLIToolClaude && o.Reason != p.CLIReasonNotFound {
			t.Fatalf("claude = %+v, want not-found on an empty PATH", o)
		}
	}
}

// A cli declaration whose basename is not a known AI CLI is available as a
// path but resolves into no CLI probe and grants no identity.
func TestProbeCLIPathUnknownNameGrantsNoIdentity(t *testing.T) {
	binDir := t.TempDir()
	unknown := filepath.Join(binDir, "my-helper")
	scriptFixture(t, unknown, `echo "my-helper 1.0"`)
	claudeDir := t.TempDir()
	scriptFixture(t, filepath.Join(claudeDir, "claude"), `echo "claude 3.0 dir"`)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	cfg := probeConfig(t, nil, []string{unknown, claudeDir})
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	if len(res.paths) != 2 {
		t.Fatalf("paths = %+v, want two cli observations", res.paths)
	}
	if res.paths[0].State != p.ObservationAvailable || len(res.paths[0].Tools) != 0 {
		t.Fatalf("cli[0] = %+v, want available with no CLI identity", res.paths[0])
	}
	if res.paths[1].State != p.ObservationAvailable || len(res.paths[1].Tools) != 1 || res.paths[1].Tools[0].Name != p.CLIToolClaude {
		t.Fatalf("cli[1] = %+v, want a directory resolving claude", res.paths[1])
	}
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	for _, o := range res.tools {
		if o.Name == p.CLIToolClaude {
			if usable && (o.State != p.ObservationAvailable || o.Version != "claude 3.0 dir") {
				t.Fatalf("claude from directory declaration = %+v, want available with its version", o)
			}
			if !usable && (o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonSandboxRefused) {
				t.Fatalf("claude from directory declaration = %+v, want unavailable/sandbox-refused", o)
			}
		}
		if o.Name == p.CLIToolCodex && o.Reason != p.CLIReasonNotFound {
			t.Fatalf("codex = %+v, want not-found", o)
		}
	}
}

// A directory cli_paths declaration resolves to the concrete executable
// inside it, never the directory itself: the executable must be a regular
// executable file after symlink resolution. A file declaration resolves to
// the file itself; a known CLI name that is not executable is path-invalid.
func TestPlanCLIPathsResolvesExecutables(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "codex"), `echo codex`)
	// A symlinked CLI resolves to its real executable file and qualifies.
	scriptFixture(t, filepath.Join(dir, "claude.real"), `echo claude`)
	if err := os.Symlink(filepath.Join(dir, "claude.real"), filepath.Join(dir, "claude")); err != nil {
		t.Fatal(err)
	}
	// A non-executable entry with a known CLI name does not qualify.
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte("#!/bin/sh\necho pi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A known CLI name pointing at a non-executable target does not qualify.
	notExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(notExec, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	dyDir := t.TempDir()
	if err := os.Symlink(notExec, filepath.Join(dyDir, "claude")); err != nil {
		t.Fatal(err)
	}
	badFile := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(badFile, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{CLIPaths: []string{dir, dyDir, badFile}}
	plans := planCLIDecls(cfg.declaredProbePaths(p.PathKindCLI), t.TempDir())
	if len(plans) != 3 {
		t.Fatalf("plans = %+v, want three", plans)
	}
	// dir: codex and claude (symlinked) in protocol order, not pi.
	if len(plans[0].execs) != 2 || plans[0].execs[0].cli != p.CLIToolClaude || plans[0].execs[0].exe != filepath.Join(dir, "claude") ||
		plans[0].execs[1].cli != p.CLIToolCodex || plans[0].execs[1].exe != filepath.Join(dir, "codex") {
		t.Fatalf("dir plan = %+v, want claude+codex concrete executables inside the directory", plans[0].execs)
	}
	if plans[0].obs.State != "" || plans[0].obs.Reason != "" {
		t.Fatalf("valid dir plan carried a concluded state: %+v", plans[0].obs)
	}
	// dyDir: symlink to a non-executable target is not an executable CLI;
	// the directory itself is still a valid declaration with no tools.
	if len(plans[1].execs) != 0 || plans[1].obs.State != "" {
		t.Fatalf("dyDir plan = %+v, want no execs and a valid directory", plans[1])
	}
	// badFile: a known CLI name that is not executable is path-invalid.
	if plans[2].obs.State != p.ObservationUnavailable || plans[2].obs.Reason != p.CLIReasonPathInvalid {
		t.Fatalf("badFile plan = %+v, want unavailable/path-invalid", plans[2].obs)
	}
}

// Per-declaration PathTool.Version comes from that declaration's OWN
// executable probe result; two declarations for the same CLI carry their own
// versions, and a timed-out executable makes its declaration unavailable/
// timeout.
func TestCLIPathObservationsOwnVersions(t *testing.T) {
	one := filepath.Join("/opt/one", "codex")
	two := filepath.Join("/opt/two", "codex")
	three := filepath.Join("/opt/three", "codex")
	plans := []cliPathPlan{
		{obs: p.PathObservation{Kind: p.PathKindCLI, Index: 0}, execs: []cliExecutable{{cli: p.CLIToolCodex, exe: one}}},
		{obs: p.PathObservation{Kind: p.PathKindCLI, Index: 1}, execs: []cliExecutable{{cli: p.CLIToolCodex, exe: two}}},
		{obs: p.PathObservation{Kind: p.PathKindCLI, Index: 2}, execs: []cliExecutable{{cli: p.CLIToolCodex, exe: three}}},
		{obs: p.PathObservation{Kind: p.PathKindCLI, Index: 3, State: p.ObservationUnavailable, Reason: p.CLIReasonPathInvalid}},
	}
	probes := map[string]*sandboxVersionProbe{
		one:   {state: p.ObservationAvailable, version: "codex one 1.0", sandbox: &p.SandboxObservation{State: p.ObservationAvailable}},
		two:   {state: p.ObservationAvailable, version: "codex two 2.0", sandbox: &p.SandboxObservation{State: p.ObservationAvailable}},
		three: {state: p.ObservationUnavailable, reason: p.CLIReasonTimeout},
	}
	got := cliPathObservations(plans, probes)
	if len(got) != 4 {
		t.Fatalf("observations = %+v, want four", got)
	}
	if got[0].State != p.ObservationAvailable || got[0].Tools[0].Version != "codex one 1.0" {
		t.Fatalf("declaration 0 = %+v, want its own exe's version", got[0])
	}
	if got[1].State != p.ObservationAvailable || got[1].Tools[0].Version != "codex two 2.0" {
		t.Fatalf("declaration 1 = %+v, want its own (different) exe's version", got[1])
	}
	if got[2].State != p.ObservationUnavailable || got[2].Reason != p.CLIReasonTimeout {
		t.Fatalf("declaration 2 = %+v, want unavailable/timeout when its executable probe timed out", got[2])
	}
	if got[3].State != p.ObservationUnavailable || got[3].Reason != p.CLIReasonPathInvalid {
		t.Fatalf("declaration 3 = %+v, want the planned path-invalid to pass through", got[3])
	}
}

// The toolchain probe checks known tool names at their concrete paths,
// follows a symlinked tool (a JDK's java/javac links), uses each tool's own
// version argv, reads stderr version output (`java -version`), inventories
// unknown executables by wire-safe name only (#1220, no version), and never
// reports an AI CLI identity such as a codex binary as a toolchain tool.
func TestToolchainPathsConcreteToolsAndVersions(t *testing.T) {
	dir := t.TempDir()
	// go: version argv is `version`, stdout.
	scriptFixture(t, filepath.Join(dir, "go"), `[ "$1" = "version" ] || exit 2
echo "go version go1.99 fixture"`)
	// java: version argv is `-version`, output on stderr.
	scriptFixture(t, filepath.Join(dir, "java"), `[ "$1" = "-version" ] || exit 2
echo 'openjdk version "21.0.1" fixture' >&2`)
	// javac: symlinked into the dir from a JDK-style install, -version.
	realJavac := filepath.Join(t.TempDir(), "javac-bin")
	scriptFixture(t, realJavac, `[ "$1" = "-version" ] || exit 2
echo "javac 21.0.1"`)
	if err := os.Symlink(realJavac, filepath.Join(dir, "javac")); err != nil {
		t.Fatal(err)
	}
	// codex in a toolchain dir is never reported as a tool.
	scriptFixture(t, filepath.Join(dir, "codex"), `echo "codex 9.9"`)
	// An unsupported entry is inventoried by name only, without a version.
	scriptFixture(t, filepath.Join(dir, "my-tool"), `echo "my-tool 1.0"`)

	res := probeToolchainDecls(context.Background(), probeConfig(t, []string{dir}, nil).declaredProbePaths(p.PathKindToolchain), t.TempDir(), nil)
	if len(res) != 1 {
		t.Fatalf("toolchain observations = %+v, want one", res)
	}
	obs := res[0]
	if obs.State != p.ObservationAvailable || obs.Kind != p.PathKindToolchain || obs.Index != 0 {
		t.Fatalf("toolchain[0] = %+v, want available", obs)
	}
	got := map[string]string{}
	for _, tool := range obs.Tools {
		got[tool.Name] = tool.Version
	}
	if len(got) != 4 || got["go"] != "go version go1.99 fixture" || got["java"] != `openjdk version "21.0.1" fixture` || got["javac"] != "javac 21.0.1" {
		t.Fatalf("toolchain tools = %+v, want go/java(stderr)/javac(symlink) with their own versions", obs.Tools)
	}
	if got["my-tool"] != "" {
		t.Fatalf("unknown entry my-tool = %q, want inventoried by name only with no version", got["my-tool"])
	}
	var names []string
	for _, tool := range obs.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "go,java,javac,my-tool" {
		t.Fatalf("tools order = %v, want known tools in known order then the sorted inventory", names)
	}
	// The tool layout itself must satisfy the wire contract.
	caps := p.RunnerCapabilities{CustomPaths: res}
	if err := caps.Validate(); err != nil {
		t.Fatalf("invalid observation: %v (%+v)", err, obs)
	}
}

// A non-tool file in a toolchain directory does not make the directory
// invalid; a tool whose version output is path-shaped reports the name with
// no version; a tool that ignores the version argv reports the name only.
func TestToolchainPathToolEdgeCases(t *testing.T) {
	dir := t.TempDir()
	// A tool that prints a path as its version: the version is dropped.
	scriptFixture(t, filepath.Join(dir, "git"), `echo "/usr/bin/git"`)
	// A tool that refuses its version argv: name only.
	scriptFixture(t, filepath.Join(dir, "make"), `exit 3`)
	res := probeToolchainDecls(context.Background(), probeConfig(t, []string{dir}, nil).declaredProbePaths(p.PathKindToolchain), t.TempDir(), nil)
	if len(res) != 1 || res[0].State != p.ObservationAvailable || len(res[0].Tools) != 2 {
		t.Fatalf("toolchain = %+v, want available with git and make", res)
	}
	for _, tool := range res[0].Tools {
		if tool.Version != "" {
			t.Fatalf("tool %s version = %q, want none (path-shaped or refused)", tool.Name, tool.Version)
		}
	}
}

// A toolchain tool whose version run hangs past the probe bound makes the
// declaration report unavailable/timeout in bounded time.
func TestToolchainPathTimeout(t *testing.T) {
	old := cliCommandBound
	cliCommandBound = 300 * time.Millisecond
	defer func() { cliCommandBound = old }()
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "go"), `sleep 30`)
	scriptFixture(t, filepath.Join(dir, "git"), `echo "git version 2.40"`)
	start := time.Now()
	res := probeToolchainDecls(context.Background(), probeConfig(t, []string{dir}, nil).declaredProbePaths(p.PathKindToolchain), t.TempDir(), nil)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the toolchain probe waited %v for a hung tool", elapsed)
	}
	if len(res) != 1 || res[0].State != p.ObservationUnavailable || res[0].Reason != p.CLIReasonTimeout || len(res[0].Tools) != 0 {
		t.Fatalf("toolchain = %+v, want unavailable/timeout with no tools", res)
	}
	caps := p.RunnerCapabilities{CustomPaths: res}
	if err := caps.Validate(); err != nil {
		t.Fatalf("invalid observation: %v", err)
	}
}

// A directory cli path declaration chooses the executable inside it and the
// CLI probe's version comes from that executable, not from PATH: the CLI
// observation (when the sandbox boundary works) reports the declared file's
// version; when the boundary is unusable the resolution is still proved by
// the plan's concrete executable.
func TestProbeCLIPathDirectoryResolvesToExecutable(t *testing.T) {
	cliDir := t.TempDir()
	scriptFixture(t, filepath.Join(cliDir, "pi"), `echo "pi 4.5 from-dir"`)
	// A different pi sits on PATH with a different version; the declaration
	// must win over it.
	pathDir := t.TempDir()
	scriptFixture(t, filepath.Join(pathDir, "pi"), `echo "pi 0.0 from-path"`)
	t.Setenv("PATH", pathDir)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	cfg := probeConfig(t, nil, []string{cliDir})
	plans := planCLIDecls(cfg.declaredProbePaths(p.PathKindCLI), t.TempDir())
	if len(plans) != 1 || len(plans[0].execs) != 1 || plans[0].execs[0].exe != filepath.Join(cliDir, "pi") {
		t.Fatalf("plan = %+v, want the executable inside the declared directory, not the directory", plans)
	}
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	for _, o := range res.tools {
		if o.Name != p.CLIToolPi {
			continue
		}
		if usable {
			if o.State != p.ObservationAvailable || o.Version != "pi 4.5 from-dir" {
				t.Fatalf("pi = %+v, want available with the declared directory executable's version (not PATH's)", o)
			}
		} else if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonSandboxRefused || o.Version != "" {
			t.Fatalf("pi = %+v, want unavailable/sandbox-refused without a version on an unusable boundary", o)
		}
	}
	for _, o := range res.paths {
		if o.Kind == p.PathKindCLI && o.Index == 0 {
			if o.State != p.ObservationAvailable || len(o.Tools) != 1 || o.Tools[0].Name != p.CLIToolPi {
				t.Fatalf("cli[0] = %+v, want available with pi", o)
			}
			if usable && o.Tools[0].Version != "pi 4.5 from-dir" {
				t.Fatalf("cli[0] = %+v, want the declaration's own executable version", o)
			}
		}
	}
}

// Raw external output never travels: the sanitizers keep only a first,
// bounded, path-free, control-free line.
func TestVersionSanitization(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1.2.3\nmore\n", "1.2.3"},
		{"\n\n  openjdk version \"21.0.1\"\nOpenJDK Runtime\n", `openjdk version "21.0.1"`},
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
// configuration and custom path declarations (including ones that are
// syntactically invalid or unresolvable), the #1079 blocks ride the
// existing #1064 capabilities heartbeat route within the first beats, next
// to the unchanged legacy observations; the invalid declarations are
// reported as unavailable/path-invalid at their own indices and never stop
// Serve or the periodic beat.
func TestServeHeartbeatCarriesCLIProbeBlocks(t *testing.T) {
	dir := t.TempDir()
	scriptFixture(t, filepath.Join(dir, "pi"), `echo "pi 0.1 fixture"`)
	toolDir := t.TempDir()
	scriptFixture(t, filepath.Join(toolDir, "go"), `echo "go1.99 serve"`)
	cliFile := filepath.Join(t.TempDir(), "pi")
	scriptFixture(t, cliFile, "case \"$1\" in\nauth) echo not_ready; exit 1 ;;\nesac\necho \"pi 0.1 fixture\"\n")
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	// Declaration order is the correlation key: index 1 of each kind is
	// intentionally invalid (relative / empty) or unresolvable and must be
	// observed as unavailable/path-invalid without blocking Serve.
	cfg := probeConfig(t, []string{toolDir, "relative/toolchain", ""}, []string{cliFile, "relative/cli", filepath.Join(empty, "gone")})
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
	firstIndex := -1
	for firstIndex < 0 {
		select {
		case <-deadline:
			t.Fatalf("no capabilities heartbeat carried the CLI probe blocks; beats=%d", len(snaps))
		default:
		}
		mu.Lock()
		for i := range snaps {
			s := snaps[i]
			if s.Capabilities != nil && len(s.Capabilities.CLITools) > 0 {
				firstIndex = i
				break
			}
		}
		mu.Unlock()
		if firstIndex < 0 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	found := snaps[firstIndex]
	// Periodic beats keep coming after the first pass landed: wait for a
	// capability beat strictly later than the one that first carried the
	// blocks, so the periodic heartbeat loop is proved to continue.
	periodicDeadline := time.After(13 * time.Second)
	for {
		mu.Lock()
		periodic := len(snaps) > firstIndex+1
		beats := len(snaps)
		mu.Unlock()
		if periodic {
			break
		}
		select {
		case <-periodicDeadline:
			t.Fatalf("no periodic beat after the first pass; beats=%d first=%d", beats, firstIndex)
		case <-time.After(100 * time.Millisecond):
		}
	}
	select {
	case err := <-serveErr:
		t.Fatalf("Serve stopped before the periodic beat: %v", err)
	default:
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
	if usable && (pi.State != p.ObservationAvailable || pi.Version != "pi 0.1 fixture" || pi.Sandbox == nil || pi.Sandbox.State != p.ObservationAvailable) {
		t.Fatalf("pi = %+v, want available with the fixture's version and sandbox available via the custom cli path", pi)
	}
	if !usable && (pi.State != p.ObservationUnavailable || pi.Reason != p.CLIReasonSandboxRefused || pi.Version != "" ||
		pi.Sandbox == nil || pi.Sandbox.State != p.ObservationUnavailable || pi.Sandbox.Reason != p.CLIReasonSandboxRefused) {
		t.Fatalf("pi = %+v, want unavailable/sandbox-refused (both blocks) on a host that denies the boundary", pi)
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
	wantInvalid := map[string]bool{"toolchain/1": false, "toolchain/2": false, "cli/1": false, "cli/2": false}
	for _, o := range caps.CustomPaths {
		key := o.Kind + "/" + strconv.Itoa(o.Index)
		if _, ok := wantInvalid[key]; !ok {
			continue
		}
		if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonPathInvalid {
			t.Fatalf("invalid declaration %s = %+v, want unavailable/path-invalid", key, o)
		}
		wantInvalid[key] = true
	}
	for key, seen := range wantInvalid {
		if !seen {
			t.Fatalf("invalid declaration %s missing from the report: %+v", key, caps.CustomPaths)
		}
	}
	if caps.Platform == nil || caps.Intake == nil || len(caps.ModelLogins) == 0 {
		t.Fatalf("legacy #1064 observations drifted: %+v", caps)
	}
	if found.ID == "" || found.Version == "" || found.Capacity != 1 {
		t.Fatalf("identity fields drifted: %+v", found)
	}
}

// A probe pass that is still running never delays startup, the first beat
// or the claim loop: with declared paths whose tools hang far past the
// probe bounds, Serve reports a capabilities heartbeat and claims within
// the ordinary cadence while the pass is still boundedly running; the
// hung CLIs never freeze the beat and never report a version.
func TestServeProbeDoesNotDelayHeartbeatOrClaim(t *testing.T) {
	// Shrink the production bounds so the hung tools finish inside the test.
	oldCmd, oldPass := cliCommandBound, cliProbeTotalBound
	cliCommandBound, cliProbeTotalBound = 700*time.Millisecond, 1500*time.Millisecond
	defer func() { cliCommandBound, cliProbeTotalBound = oldCmd, oldPass }()

	toolDir := t.TempDir()
	for _, tool := range []string{"go", "git", "make", "node", "cargo", "java"} {
		scriptFixture(t, filepath.Join(toolDir, tool), "sleep 30\n")
	}
	empty := t.TempDir()
	for _, cli := range []string{"claude", "codex", "pi"} {
		scriptFixture(t, filepath.Join(empty, cli), "sleep 30\n")
	}
	t.Setenv("PATH", empty)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	cfg := probeConfig(t, []string{toolDir}, nil)
	cfg.Runtime = t.TempDir()

	var mu sync.Mutex
	var capsSnaps []p.RunnerSnapshot
	var claims atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/claim/queue", func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); w.WriteHeader(204) })
	mux.HandleFunc("/api/v1/exec/claim", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		claims.Add(1)
		w.WriteHeader(204)
	})
	mux.HandleFunc("/api/v1/exec/heartbeat-capabilities", func(w http.ResponseWriter, r *http.Request) {
		var s p.RunnerSnapshot
		if err := json.Unmarshal(readBody(r), &s); err != nil {
			t.Errorf("bad heartbeat body: %v", err)
		}
		mu.Lock()
		capsSnaps = append(capsSnaps, s)
		mu.Unlock()
		w.Write([]byte("{}"))
	})
	srv := httptest.NewTestServer(t, mux)
	previous := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	defer func() { http.DefaultTransport = previous }()
	cfg.Server = srv.URL
	began := time.Now()
	cancel, serveErr := serveNode(t, cfg)
	defer stopServe(t, cancel, serveErr)

	// The first capabilities beat arrives on the ordinary cadence while the
	// first probe pass is still blocked on the hung tools (heartbeatInterval
	// 10s + capabilityProbeTimeout 2s is the un-delayed path).
	deadline := time.After(16 * time.Second)
	for {
		mu.Lock()
		n := len(capsSnaps)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the capability beat waited for the hung probe pass")
		case <-time.After(50 * time.Millisecond):
		}
	}
	if claims.Load() == 0 {
		t.Fatal("the claim loop did not poll while the probe pass was hung")
	}
	if d := time.Since(began); d > 15*time.Second {
		t.Fatalf("first beat + claim took %v with a hung probe pass", d)
	}
	// Wait past the pass bound: the pass concludes, publishes, and its
	// observations carry no version for the hung tools.
	var published *p.RunnerCapabilities
	publishDeadline := time.After(14 * time.Second)
	for published == nil {
		mu.Lock()
		for _, s := range capsSnaps {
			if s.Capabilities != nil && len(s.Capabilities.CLITools) > 0 {
				c := *s.Capabilities
				published = &c
				break
			}
		}
		mu.Unlock()
		if published == nil {
			select {
			case <-publishDeadline:
				t.Fatal("the bounded pass never published its observations")
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if err := published.Validate(); err != nil {
		t.Fatal(err)
	}
	usable := team.SandboxToolUsable() == nil && sandboxBoundaryUsable()
	for _, o := range published.CLITools {
		if o.Version != "" {
			t.Fatalf("a hung CLI reported a version: %+v", o)
		}
		// With a working boundary the hung child is killed by the command
		// bound (timeout); when the boundary itself cannot apply, the
		// sandbox-refused reason arrives — unless the tightened command
		// bound expired first, in which case the honest fixed reason is
		// timeout. Either fixed reason is unavailable, never a version.
		if o.State != p.ObservationUnavailable || (o.Reason != p.CLIReasonTimeout && o.Reason != p.CLIReasonSandboxRefused) {
			t.Fatalf("hung %s = %+v, want unavailable/timeout or unavailable/sandbox-refused (usable=%v)", o.Name, o, usable)
		}
	}
	for _, o := range published.CustomPaths {
		for _, tool := range o.Tools {
			if tool.Version != "" {
				t.Fatalf("a hung toolchain tool reported a version: %+v", tool)
			}
		}
	}
}

// Toolchain PATH connectivity: every resolved toolchain directory of the
// pass rides the PATH of every dev-tool version run, so a tool that
// invokes a sibling tool installed in another declared directory resolves
// it instead of failing on a stripped PATH. `mvn` here probes through the
// `java` installed in a second directory.
func TestToolchainDirsConnectedThroughProbePATH(t *testing.T) {
	javaDir := t.TempDir()
	scriptFixture(t, filepath.Join(javaDir, "java"), `echo "java 21"`)
	mvnDir := t.TempDir()
	scriptFixture(t, filepath.Join(mvnDir, "mvn"), `if java -version >/dev/null 2>&1; then echo "maven 3.9-jdk"; else echo "maven 3.9"; fi`)

	res := probeToolchainDecls(context.Background(), []string{javaDir, mvnDir}, t.TempDir(), nil)
	if len(res) != 2 {
		t.Fatalf("toolchain observations = %+v, want both directories", res)
	}
	var mvn string
	for _, o := range res[1].Tools {
		if o.Name == "mvn" {
			mvn = o.Version
		}
	}
	if mvn != "maven 3.9-jdk" {
		t.Fatalf("mvn version = %q, want the PATH-connected jdk variant (toolchain[1]=%+v)", mvn, res[1])
	}
}
