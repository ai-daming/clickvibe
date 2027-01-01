package node

// Issue #1079: the Runner's AI CLI probe and the two custom path classes,
// riding the #1064 capability heartbeat. Everything here is bounded,
// read-only and side-effect-free: no model request, no login, no credential
// read, no file written outside a probe-local scratch directory. The probe
// runs on its own goroutine at a slow cadence and publishes only its latest
// completed result through an atomic pointer, so a slow CLI, a stuck
// filesystem or a hung child can never delay the heartbeat loop or the
// claim loop — a beat reads whatever the last completed pass found, and a
// pass still running is simply absent from that beat.
//
// Observations follow the protocol's #1079 vocabulary: every AI CLI
// (claude / codex / pi) reports availability, a sanitized version, an auth
// sub-observation and a sandbox launchability sub-observation; each
// declared custom path reports existence and the logical tools it resolved
// to, correlated by kind plus zero-based configuration order. No host path,
// credential, account identifier or free-form diagnostic ever leaves the
// Runner: versions and tool names pass through sanitizers that refuse
// paths, control characters and oversized text.
//
// The sandbox self-check is the real platform isolation (macOS
// sandbox-exec, Linux bwrap) through the Team's shared boundary helpers;
// the probe never substitutes a host-side direct run for the sandboxed
// launchability check. The probe environment is minimal — a probe-local
// HOME/TMPDIR and the CLI's own directory plus the system paths — so no
// ambient credential ever reaches a probed CLI, and no toolchain path is
// ever mistaken for an AI CLI identity: toolchain directories are probed
// only for the supported development tools, never for claude/codex/pi.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// devToolSpec is one supported development tool a declared toolchain path
// is probed for: the concrete executable name inside the declared directory
// and the argv its own version output uses. A toolchain path is never
// mistaken for an AI CLI identity: this table deliberately excludes
// claude / codex / pi.
type devToolSpec struct {
	name string
	args []string
}

// supportedDevTools is the fixed, ordered list of development tools a
// declared toolchain directory is probed for. Order is the report order.
// Each entry is matched against the concrete `<dir>/<name>` path (os.Stat
// follows a symlink such as a JDK's `java` link), never against an arbitrary
// directory listing, and the tool's own version argv is used: `go version`,
// `java -version` (stderr), `javac -version`, `kubectl version --client`,
// and `--version` for the rest.
var supportedDevTools = []devToolSpec{
	{name: "bazel", args: []string{"--version"}},
	{name: "cargo", args: []string{"--version"}},
	{name: "clang", args: []string{"--version"}},
	{name: "cmake", args: []string{"--version"}},
	{name: "docker", args: []string{"--version"}},
	{name: "gcc", args: []string{"--version"}},
	{name: "git", args: []string{"--version"}},
	{name: "go", args: []string{"version"}},
	{name: "gradle", args: []string{"--version"}},
	{name: "java", args: []string{"-version"}},
	{name: "javac", args: []string{"-version"}},
	{name: "kubectl", args: []string{"version", "--client"}},
	{name: "make", args: []string{"--version"}},
	{name: "mvn", args: []string{"--version"}},
	{name: "node", args: []string{"--version"}},
	{name: "npm", args: []string{"--version"}},
	{name: "python3", args: []string{"--version"}},
	{name: "rustc", args: []string{"--version"}},
	{name: "terraform", args: []string{"--version"}},
}

const (
	// cliProbeInterval is how often a fresh pass runs. Slow by design:
	// CLI installs and logins change on human timescales.
	cliProbeInterval = time.Minute
	// cliProbeParallel bounds how many CLI/path commands run at once.
	cliProbeParallel = 4
	// maxModelsPerCLI bounds one CLI's reported model list.
	maxModelsPerCLI = 32
	// versionMaxBytes mirrors the protocol's version token limit.
	versionMaxBytes = 64
)

// cliCommandBound bounds one probe command end to end, process start
// included, and cliProbeTotalBound bounds one whole pass (a pass that
// exceeds it is abandoned and the previous result stays published). Both
// are variables only so the timeout tests can tighten them without waiting
// on the production bound; production never writes them.
var (
	cliCommandBound    = 2 * time.Second
	cliProbeTotalBound = 6 * time.Second
)

// cliProbeResult is one completed probe pass, published atomically and
// merged into every heartbeat capability block until the next pass lands.
type cliProbeResult struct {
	tools  []p.CLIToolObservation
	models []p.CLIModels
	paths  []p.PathObservation
}

// cliProbeLoop refreshes the AI CLI and custom path observations at the
// slow cadence. The first pass runs immediately; the heartbeat omits the
// blocks until the first pass completes, which keeps a slow or missing
// environment from ever delaying the first beat.
func cliProbeLoop(ctx context.Context, c *Client, cfg Config) {
	probe := func() {
		attempt, cancel := context.WithTimeout(ctx, cliProbeTotalBound)
		defer cancel()
		if r := probeCLICapabilities(attempt, cfg); r != nil {
			c.cliProbe.Store(r)
		}
	}
	probe()
	ticker := time.NewTicker(cliProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			probe()
		}
	}
}

// probeCLICapabilities runs one bounded pass: every known AI CLI's
// availability, version, auth and sandbox launchability, plus every
// declared custom path. It never returns nil; individual observations
// degrade to their fixed reasons instead of failing the pass.
//
// Order of work: resolve the declared custom paths into concrete
// executables without running anything, probe each distinct CLI executable
// once inside the real sandbox (the single `--version` self-check), build
// both the per-declaration path observations and the per-CLI tool
// observations from those same results, then run the metadata hook.
func probeCLICapabilities(ctx context.Context, cfg Config) *cliProbeResult {
	home, _ := os.UserHomeDir()
	tcDecls := cfg.declaredProbePaths(p.PathKindToolchain)
	toolchainObs := probeToolchainDecls(ctx, tcDecls, home, nil)
	plans := planCLIDecls(cfg.declaredProbePaths(p.PathKindCLI), home)

	// Distinct executable paths to self-check: every declaration's resolved
	// CLI executable plus, for a CLI with no custom declaration, the PATH
	// lookup. One sandboxed `--version` per distinct executable feeds both
	// the declaration's PathTool.Version and the CLI tool observation, so a
	// declaration's version is always its own executable's, never another
	// binary's.
	execs := map[string]bool{}
	for _, pl := range plans {
		for _, c := range pl.execs {
			execs[c.exe] = true
		}
	}
	// targets is the executable each trusted CLI name is probed through:
	// the first declaration naming it wins (declaration order is the
	// correlation key), else the PATH lookup below. A directory declaration
	// contributes the concrete executable inside it, never the directory
	// itself.
	targets := map[string]string{}
	for _, pl := range plans {
		for _, c := range pl.execs {
			if _, set := targets[c.cli]; !set {
				targets[c.cli] = c.exe
			}
		}
	}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		if _, ok := targets[name]; ok {
			continue
		}
		// The managed install: runner.json (the normal clickvibe-init
		// output) carries absolute model launch argvs that may not be in
		// the Runner PATH. For a CLI with no custom declaration, the first
		// configured role command/fallback whose entry identity is that
		// CLI and whose argv[0] is an absolute existing executable file is
		// probed ahead of the PATH lookup.
		if exe, ok := managedCLIArgvTarget(cfg, name); ok {
			targets[name] = exe
			execs[exe] = true
			continue
		}
		if found, err := exec.LookPath(name); err == nil {
			targets[name] = found
			execs[found] = true
		}
	}

	// Every resolved local toolchain directory rides the probe PATH, so a
	// probed CLI and every dev-tool version run keep working when they
	// reach for a tool installed in another declared toolchain directory.
	versionProbes := probeExecutables(ctx, execs, resolvedToolchainDirs(tcDecls, home))

	// Per-declaration path observations, correlated by kind and index.
	paths := make([]p.PathObservation, 0, len(toolchainObs)+len(plans))
	paths = append(paths, toolchainObs...)
	paths = append(paths, cliPathObservations(plans, versionProbes)...)

	// Per-CLI tool observations and metadata, one goroutine per CLI.
	sem := make(chan struct{}, cliProbeParallel)
	var wg sync.WaitGroup
	var mu sync.Mutex
	probed := map[string]p.CLIToolObservation{}
	catalogs := map[string][]string{}
	record := func(name string, obs p.CLIToolObservation, models []string) {
		mu.Lock()
		defer mu.Unlock()
		probed[name] = obs
		if models != nil {
			catalogs[name] = models
		}
	}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		exe, ok := targets[name]
		if !ok {
			// The pass only writes the shared result maps through record,
			// under mu, so a missing CLI and a running probe never race.
			record(name, p.CLIToolObservation{Name: name, State: p.ObservationUnavailable, Reason: p.CLIReasonNotFound}, nil)
			continue
		}
		vp := versionProbes[exe]
		wg.Add(1)
		go func(name, exe string, vp *sandboxVersionProbe) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			obs := p.CLIToolObservation{Name: name}
			if vp == nil {
				obs.State, obs.Reason = p.ObservationUnknown, p.CapabilityReasonProbeFailed
			} else {
				obs.State, obs.Reason, obs.Version, obs.Sandbox = vp.state, vp.reason, vp.version, vp.sandbox
			}
			// The metadata hook gets its own derived bound inside the pass
			// budget, so a slow CLI's auth/model discovery cannot consume
			// the whole pass or starve another CLI's probe.
			metaCtx, cancelMeta := context.WithTimeout(ctx, cliMetadataBound)
			provider, model := configuredModelSelector(cfg, name, exe)
			auth, models := probeCLIModelMetadataWithSelector(metaCtx, name, exe, provider, model)
			cancelMeta()
			obs.Auth = auth
			record(name, obs, sanitizeModelNames(models))
		}(name, exe, vp)
	}
	wg.Wait()
	res := &cliProbeResult{paths: paths}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		res.tools = append(res.tools, probed[name])
		if models, ok := catalogs[name]; ok {
			res.models = append(res.models, p.CLIModels{CLI: name, Models: models})
		}
	}
	return res
}

// cliPathObservations turns the planned cli_paths declarations and the
// per-executable sandbox version probes into the path observations: each
// declaration reports the tools it resolved to, and every PathTool.Version
// comes from that declaration's OWN executable's probe result — never a
// different declaration's or the PATH binary's version. A declaration whose
// executable probe timed out reports unavailable/timeout.
func cliPathObservations(plans []cliPathPlan, versionProbes map[string]*sandboxVersionProbe) []p.PathObservation {
	out := make([]p.PathObservation, 0, len(plans))
	for _, pl := range plans {
		if pl.obs.State != "" {
			// Already concluded invalid at plan time (path-invalid).
			out = append(out, pl.obs)
			continue
		}
		obs := pl.obs
		obs.State = p.ObservationAvailable
		timedOut := false
		for _, c := range pl.execs {
			tool := p.PathTool{Name: c.cli}
			if vp := versionProbes[c.exe]; vp != nil {
				if vp.state == p.ObservationUnavailable && vp.reason == p.CLIReasonTimeout {
					timedOut = true
				}
				if vp.state == p.ObservationAvailable {
					tool.Version = vp.version
				}
			}
			obs.Tools = append(obs.Tools, tool)
		}
		if timedOut {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonTimeout
			obs.Tools = nil
		}
		out = append(out, obs)
	}
	return out
}

// sandboxVersionProbe is the outcome of one CLI executable's sandboxed
// `--version` self-check: the CLI availability verdict, the version from
// that same sandboxed run, and the sandbox sub-observation. It is the only
// probe of an AI CLI executable: never a host-side direct run.
type sandboxVersionProbe struct {
	state, reason string
	version       string
	sandbox       *p.SandboxObservation
}

// probeExecutables runs the sandboxed `--version` self-check once per
// distinct executable path, concurrently and bounded by the pass context.
func probeExecutables(ctx context.Context, execs map[string]bool, pathDirs []string) map[string]*sandboxVersionProbe {
	out := make(map[string]*sandboxVersionProbe, len(execs))
	var mu sync.Mutex
	sem := make(chan struct{}, cliProbeParallel)
	var wg sync.WaitGroup
	for exe := range execs {
		wg.Add(1)
		go func(exe string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			vp := probeSandboxVersion(ctx, exe, pathDirs)
			mu.Lock()
			out[exe] = vp
			mu.Unlock()
		}(exe)
	}
	wg.Wait()
	return out
}

// probeSandboxVersion probes one resolved CLI executable: one bounded
// `--version` run inside the Runner's real platform sandbox (#1024) for
// launchability and the version. The sandbox is the only judge of
// availability: an available CLI is one the sandbox actually launched, the
// version comes from that same sandboxed run, and a host-side direct run
// never substitutes for the sandbox self-check (it would both contradict the
// sandbox verdict and execute the binary unconfined).
func probeSandboxVersion(ctx context.Context, exe string, pathDirs []string) *sandboxVersionProbe {
	unknown := &sandboxVersionProbe{state: p.ObservationUnknown, reason: p.CapabilityReasonProbeFailed}
	scratch, err := os.MkdirTemp("", "cvcliprobe-")
	if err != nil {
		return unknown
	}
	defer os.RemoveAll(scratch)
	env := probeEnvWithDirs(scratch, exe, pathDirs)

	// The same verified native launch grants the real model launch carries
	// for this argv (#1016, #1023): the exact executable file, its verified
	// managed npm payload, and the Pi runtime/sibling helper reads derived
	// from the same sanitized probe environment. No widened grant: identity
	// configuration grants cannot apply because the probe passes no private
	// CLI state. The granted exact file is what execs, exactly like the
	// real launch.
	boxed, boxErr := team.SandboxArgvReadLaunch([]string{exe, "--version"}, scratch, []string{scratch}, env)
	if boxErr != nil {
		// The boundary itself refused construction, or the platform tool is
		// unusable: the probe cannot conclude either way, and a host-side
		// direct run never substitutes for the sandbox self-check.
		return unknown
	}
	sandboxOut, sandboxErrOut, outOverflow, errOverflow, sandboxErr := boundedCommandStreams(ctx, boxed, scratch, env)
	switch {
	case sandboxErr == nil:
		// The version is reported only for a CLI the sandbox actually
		// launched, and only from that sandboxed run's own output.
		return &sandboxVersionProbe{
			state:   p.ObservationAvailable,
			version: sanitizeVersion(sandboxOut),
			sandbox: &p.SandboxObservation{State: p.ObservationAvailable},
		}
	case isDeadline(sandboxErr):
		return &sandboxVersionProbe{
			state: p.ObservationUnavailable, reason: p.CLIReasonTimeout,
			sandbox: &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonTimeout},
		}
	default:
		// Exec-start failure, a nonzero exit inside the working boundary, or
		// the platform denying the isolation boundary itself (e.g. a nested
		// sandbox_apply denial): on this Runner the CLI cannot be launched
		// under the boundary, which is exactly the #1024 conclusion —
		// unavailable with the fixed sandbox reason, never a host-side
		// direct run standing in for the self-check.
		//
		// #1132 narrows one case out of that conclusion: when the sandbox
		// demonstrably launched the CLI and the run failed only because an
		// interpreter/runtime (e.g. `node` behind a shebang `env`) is missing
		// from the probe PATH, the reason is the runtime-missing enum — the
		// sandbox is not to blame, the runtime dependency is. The
		// classification is controlled (fixed enums, exit status 127 plus the
		// concrete env/shell wording on a complete capture) and conservative:
		// timeouts, real refusals, unknown non-zero exits, signal deaths and
		// truncated output all keep the sandbox-side verdict. A failure never
		// carries a version or any stderr text.
		reason := classifySandboxLaunchFailure(sandboxOut, sandboxErrOut, outOverflow, errOverflow, sandboxErr)
		if reason == p.CLIReasonRuntimeMissing {
			// The launcher ran inside the boundary, so the sandbox itself is
			// launchable: the sub-observation stays a plain available with no
			// reason, exactly like the success case, and the runtime failure
			// lives only in the CLI observation's controlled reason.
			return &sandboxVersionProbe{
				state: p.ObservationUnavailable, reason: p.CLIReasonRuntimeMissing,
				sandbox: &p.SandboxObservation{State: p.ObservationAvailable},
			}
		}
		return &sandboxVersionProbe{
			state: p.ObservationUnavailable, reason: p.CLIReasonSandboxRefused,
			sandbox: &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused},
		}
	}
}

// cliMetadataBound bounds one CLI's auth/model metadata call (the hook
// carries its own, tighter, internal bound too).
const cliMetadataBound = 2500 * time.Millisecond

// configuredModelSelector derives the Runner's own configured launch
// selector (`--provider` / `--model`) for the CLI executable being probed,
// from cfg.Models: every role's command and fallbacks whose argv resolves
// to that same executable and whose entry identity is that CLI. The
// selector is passed to the metadata probe only when every matching argv
// agrees and carries at least one selector value (a provider, a model, or
// both); no matching argv, no value or any disagreement yields no selector
// (never a guess, and the per-CLI probe falls back to its own documented
// local defaults).
func configuredModelSelector(cfg Config, cli, exe string) (string, string) {
	var provider, model string
	found := false
	for _, role := range []string{"lead", "worker", "reviewer"} {
		argvs := append([][]string{cfg.Models.Command(role)}, cfg.Models.Fallbacks(role)...)
		for _, argv := range argvs {
			if len(argv) == 0 || !sameExecutable(argv[0], exe) || !sameCLIIdentity(argv, cli) {
				continue
			}
			p, m := argvSelector(argv[1:])
			if !found {
				provider, model, found = p, m, true
				continue
			}
			if p != provider || m != model {
				return "", ""
			}
		}
	}
	if !found || (provider == "" && model == "") {
		return "", ""
	}
	return provider, model
}

// managedCLIArgvTarget picks the managed install of one trusted CLI from
// the Runner configuration's model launch argvs (the runner.json written by
// clickvibe-init): the first role's command or fallback, in lead/worker/
// reviewer order, whose entry identity is that CLI and whose argv[0] is an
// absolute regular executable file. Bare names and relative entries are
// ignored here — the PATH lookup covers them. Selection only: it never
// changes the role-selector derivation, which keeps requiring agreement
// across every matching argv.
func managedCLIArgvTarget(cfg Config, cli string) (string, bool) {
	for _, role := range []string{"lead", "worker", "reviewer"} {
		argvs := append([][]string{cfg.Models.Command(role)}, cfg.Models.Fallbacks(role)...)
		for _, argv := range argvs {
			if len(argv) == 0 || !filepath.IsAbs(argv[0]) || !sameCLIIdentity(argv, cli) {
				continue
			}
			fi, err := os.Stat(argv[0])
			if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
				continue
			}
			return argv[0], true
		}
	}
	return "", false
}

// sameExecutable reports whether a configured argv[0] names the same
// executable as exe: the cleaned absolute path, the same file after
// symlink resolution when both exist, or a bare/relative name that
// resolves through the process PATH to exe.
func sameExecutable(arg0, exe string) bool {
	if arg0 == "" || exe == "" {
		return false
	}
	want := filepath.Clean(exe)
	if filepath.IsAbs(arg0) {
		return samePath(filepath.Clean(arg0), want)
	}
	found, err := exec.LookPath(arg0)
	return err == nil && samePath(filepath.Clean(found), want)
}

// samePath reports whether two cleaned paths name the same file: equal as
// cleaned paths (macOS `/var` is a symlink to `/private/var`), or the same
// file after symlink resolution when both exist.
func samePath(a, b string) bool {
	if a == b {
		return true
	}
	if resolvedA, err := filepath.EvalSymlinks(a); err == nil {
		if resolvedB, err := filepath.EvalSymlinks(b); err == nil {
			return resolvedA == resolvedB
		}
	}
	return false
}

// sameCLIIdentity reports whether a configured argv's entry identity is
// the probed CLI (protocol.CommandName: the basename, with the Windows
// executable suffixes ignored there).
func sameCLIIdentity(argv []string, cli string) bool {
	return strings.EqualFold(p.CommandName(argv), cli)
}

// argvSelector reads the explicit `--provider X` / `--provider=X` and
// `--model Y` / `--model=Y` flags from a configured launch argv. The last
// occurrence of each wins, as CLI flag parsing does. Only these two flags
// are read; everything else in the argv is ignored.
func argvSelector(args []string) (string, string) {
	var provider, model string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--provider":
			if i+1 < len(args) {
				provider, i = args[i+1], i+1
			}
		case strings.HasPrefix(a, "--provider="):
			provider = strings.TrimPrefix(a, "--provider=")
		case a == "--model":
			if i+1 < len(args) {
				model, i = args[i+1], i+1
			}
		case strings.HasPrefix(a, "--model="):
			model = strings.TrimPrefix(a, "--model=")
		}
	}
	return validSelectorValue(provider), validSelectorValue(model)
}

// validSelectorValue trims a selector value and refuses anything that is
// not a plain logical token (empty, control characters, path or URL shape,
// oversized): a selector is only evidence when it is exactly one identifier.
func validSelectorValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 128 || strings.HasPrefix(v, "-") || strings.ContainsAny(v, "/\\=\n\r\t") {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	return v
}

// cliExecutable is one known AI CLI a cli path declaration resolved to.
type cliExecutable struct {
	cli string // trusted protocol CLI identifier
	exe string // the concrete executable the declaration names
}

// cliPathPlan is one declared cli_paths entry resolved locally before any
// command runs: the declaration's state when it cannot name a CLI (invalid,
// missing, unusable) or the concrete executables it names.
type cliPathPlan struct {
	obs   p.PathObservation
	execs []cliExecutable
}

// planCLIPaths walks the declared cli_paths in configuration order without
// running anything: each declaration resolves through ResolveDeclaredPath,
// an existing executable file or a directory holding known CLI executables
// resolves into the concrete executable path(s) it names, and every plan
// reports by kind and zero-based index. The declared path itself never
// travels.
func planCLIDecls(decls []string, home string) []cliPathPlan {
	var out []cliPathPlan
	for i, decl := range decls {
		pl := cliPathPlan{obs: p.PathObservation{Kind: p.PathKindCLI, Index: i}}
		invalid := func() cliPathPlan {
			pl.obs.State, pl.obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			return pl
		}
		resolved, err := ResolveDeclaredPath(decl, home)
		if err != nil {
			out = append(out, invalid())
			continue
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil {
			out = append(out, invalid())
			continue
		}
		switch {
		case info.IsDir():
			pl.execs = cliExecutablesInDir(resolved)
		case info.Mode().IsRegular():
			if name, ok := knownCLIBasename(filepath.Base(resolved)); ok {
				if isExecutableFile(resolved) {
					pl.execs = []cliExecutable{{cli: name, exe: resolved}}
				} else {
					out = append(out, invalid())
					continue
				}
			}
		default:
			out = append(out, invalid())
			continue
		}
		out = append(out, pl)
	}
	return out
}

// knownCLIBasename maps a file basename to a trusted AI CLI identifier.
func knownCLIBasename(base string) (string, bool) {
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		if strings.EqualFold(base, name) {
			return name, true
		}
	}
	return "", false
}

// isExecutableFile reports whether path is a regular executable file after
// following symlinks (os.Stat): a symlinked install resolves to its real
// target and the target must be an executable regular file.
func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// cliExecutablesInDir reports the trusted CLI executables directly inside a
// declared directory: each `<dir>/<name>` (case-insensitive match on the
// entry name, so a case-sensitive filesystem still finds `Codex`) must be an
// executable regular file after symlink resolution. Order is the protocol's
// fixed CLI order.
func cliExecutablesInDir(dir string) []cliExecutable {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []cliExecutable
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		for _, ent := range entries {
			if !strings.EqualFold(ent.Name(), name) {
				continue
			}
			exe := filepath.Join(dir, ent.Name())
			if isExecutableFile(exe) {
				out = append(out, cliExecutable{cli: name, exe: exe})
			}
			break
		}
	}
	return out
}

// probeToolchainPaths walks the declared toolchain_paths in configuration
// order. A toolchain path is a development-tool directory: only the fixed
// supported development tools are probed, at their concrete `<dir>/<name>`
// paths (os.Stat follows a symlink such as a JDK's `java` link; the
// directory is never listed or truncated), never as an AI CLI identity. Each
// found tool reports its sanitized version from its own version argv, look
// at stdout first and stderr otherwise (`java -version` writes to stderr).
//
// The tool version runs are unconfined by design: these are development
// tools outside the AI CLI sandbox self-check, and a JDK cannot run inside
// the macOS boundary without granting its whole installation. They run with
// the same minimal probe environment (a probe-local HOME/TMPDIR and the
// tool's own directory), so no ambient credential reaches them.
//
// A tool version run that hits the probe bound makes the declaration report
// unavailable/timeout: the path cannot be concluded within the bound.
func probeToolchainDecls(ctx context.Context, decls []string, home string, extraPathDirs []string) []p.PathObservation {
	var out []p.PathObservation
	// The pass's own toolchain directories plus any caller-supplied ones
	// ride the PATH of every dev-tool version run, so a tool that reaches
	// for a sibling tool in another declared directory still works.
	toolPathDirs := dedupePaths(append(resolvedToolchainDirs(decls, home), extraPathDirs...))
	for i, decl := range decls {
		obs := p.PathObservation{Kind: p.PathKindToolchain, Index: i}
		resolved, err := ResolveDeclaredPath(decl, home)
		if err != nil {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil || !info.IsDir() {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}

		var found []devToolSpec
		for _, spec := range supportedDevTools {
			if isExecutableFile(filepath.Join(resolved, spec.name)) {
				found = append(found, spec)
			}
		}
		obs.State = p.ObservationAvailable
		if len(found) == 0 {
			out = append(out, obs)
			continue
		}

		scratch, err := os.MkdirTemp("", "cvcliprobe-")
		if err != nil {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		env := probeEnvWithDirs(scratch, filepath.Join(resolved, found[0].name), toolPathDirs)
		sem := make(chan struct{}, cliProbeParallel)
		var wg sync.WaitGroup
		var mu sync.Mutex
		versions := map[string]string{}
		timedOut := false
		for _, spec := range found {
			wg.Add(1)
			go func(spec devToolSpec) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				exe := filepath.Join(resolved, spec.name)
				stdout, stderr, err := boundedCommand(ctx, append([]string{exe}, spec.args...), scratch, env)
				if err != nil {
					if isDeadline(err) {
						mu.Lock()
						timedOut = true
						mu.Unlock()
					}
					return // a tool that refuses its version argv reports a name only
				}
				if v := versionFromOutput(stdout, stderr); v != "" {
					mu.Lock()
					versions[spec.name] = v
					mu.Unlock()
				}
			}(spec)
		}
		wg.Wait()
		os.RemoveAll(scratch)
		if timedOut {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonTimeout
			out = append(out, obs)
			continue
		}
		for _, spec := range found {
			obs.Tools = append(obs.Tools, p.PathTool{Name: spec.name, Version: versions[spec.name]})
		}
		out = append(out, obs)
	}
	return out
}

// versionFromOutput picks the logical version line from a command's output:
// the first non-empty line of stdout, else the first non-empty line of
// stderr (`java -version` writes there), sanitized.
func versionFromOutput(stdout, stderr string) string {
	if v := sanitizeVersion(stdout); v != "" {
		return v
	}
	return sanitizeVersion(stderr)
}

// probeEnv is the minimal probe environment: the probed CLI's own directory
// plus the standard system paths, and a probe-local HOME/TMPDIR, so no
// ambient credential or identity file reaches a probed command.
func probeEnv(scratch, exe string) []string {
	return probeEnvWithDirs(scratch, exe, nil)
}

// probeEnvWithDirs is probeEnv with extra toolchain directories appended to
// the PATH (after the probed executable's own directory, before the system
// paths), so the declared toolchain paths stay connected as probe input: a
// version run that invokes a sibling tool from another declared directory
// resolves it instead of failing on a stripped PATH.
//
// Issue #1131: the platform-specific PATH assembly lives in
// cli_probe_path_darwin.go (macOS appends the existing standard Homebrew
// bin directories between the declared toolchain paths and /usr/bin:/bin)
// and cli_probe_path_other.go (non-darwin keeps the literal pre-#1131
// expression). The rest of the probe environment stays isolated: only the
// probe-local HOME/TMPDIR and the minimal non-credential variables below.
func probeEnvWithDirs(scratch, exe string, pathDirs []string) []string {
	return []string{
		"PATH=" + probeEnvPath(exe, pathDirs),
		"HOME=" + scratch,
		"TMPDIR=" + scratch,
		"LANG=C",
	}
}

// resolvedToolchainDirs resolves the declared toolchain paths that name an
// existing directory, in declaration order. These are the directories the
// probe PATH carries as its connectivity input; invalid or missing
// declarations contribute nothing (their own observation reports why).
func resolvedToolchainDirs(decls []string, home string) []string {
	var out []string
	for _, decl := range decls {
		resolved, err := ResolveDeclaredPath(decl, home)
		if err != nil {
			continue
		}
		if info, statErr := os.Stat(resolved); statErr == nil && info.IsDir() {
			out = append(out, resolved)
		}
	}
	return out
}

// dedupePaths drops duplicate directories while keeping the order.
func dedupePaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, len(paths))
	seen := map[string]bool{}
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// boundedCommand runs one probe command under its own tight bound, waiting
// for WaitDelay after the bound so a child holding its pipes can never hang
// the pass. Both streams are captured through bounded writers — the version
// output of a tool may be on stdout or stderr — and nothing untrusted ever
// leaves the probe process: the captured text is only ever reduced to a
// sanitized version token.
func boundedCommand(ctx context.Context, argv []string, dir string, env []string) (string, string, error) {
	stdout, stderr, _, _, err := boundedCommandStreams(ctx, argv, dir, env)
	return stdout, stderr, err
}

// boundedCommandStreams is boundedCommand with the streams' truncation
// reported: a stream that overflowed its bounded writer is flagged so a
// failure classifier can refuse to draw conclusions from partial evidence.
func boundedCommandStreams(ctx context.Context, argv []string, dir string, env []string) (string, string, bool, bool, error) {
	attempt, cancel := context.WithTimeout(ctx, cliCommandBound)
	defer cancel()
	cmd := exec.CommandContext(attempt, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	cmd.Env = env
	stdout, stderr := &boundedWriter{max: 4 << 10}, &boundedWriter{max: 1 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err := cmd.Run()
	if err != nil && attempt.Err() != nil {
		return "", "", stdout.overflow, stderr.overflow, attempt.Err()
	}
	return stdout.buf.String(), stderr.buf.String(), stdout.overflow, stderr.overflow, err
}

// isDeadline reports whether err is the probe's own bound elapsing.
func isDeadline(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// sanitizeVersion reduces raw command output to a wire-safe single-line
// version token: the first non-empty line only (leading blank lines are
// skipped), control characters dropped, at most versionMaxBytes, and never
// anything structurally shaped like a path. Anything else becomes an
// omitted version — raw external output is never emitted.
func sanitizeVersion(raw string) string {
	line := raw
	for {
		if i := strings.IndexByte(line, '\n'); i >= 0 {
			if strings.TrimSpace(line[:i]) == "" {
				line = line[i+1:]
				continue
			}
			line = line[:i]
		}
		break
	}
	line = strings.TrimPrefix(line, "\r")
	line = strings.TrimSpace(line)
	var b []byte
	for i := 0; i < len(line) && len(b) < versionMaxBytes; i++ {
		c := line[i]
		if c < 0x20 || c == 0x7f {
			continue
		}
		b = append(b, c)
	}
	if len(b) == 0 || strings.ContainsAny(string(b), `/\`) || strings.HasPrefix(string(b), "~") {
		return ""
	}
	return string(b)
}

// sanitizeModelNames filters a hook's model list down to wire-safe logical
// model names — the same structural rules the protocol enforces — deduped
// and bounded. Anything questionable is dropped, never rewritten.
func sanitizeModelNames(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range in {
		if len(out) >= maxModelsPerCLI {
			break
		}
		if !validWireModelName(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// validWireModelName mirrors protocol.validModelName: one or more
// '/'-separated logical segments, no path shape, no control characters.
func validWireModelName(s string) bool {
	if s == "" || len(s) > 128 || strings.HasPrefix(s, "~") || strings.ContainsAny(s, "\\") {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f {
				return false
			}
		}
	}
	return true
}
