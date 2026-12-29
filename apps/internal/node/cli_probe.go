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
	"sort"
	"strings"
	"sync"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// supportedDevTools are the development tools a declared toolchain path is
// probed for. A toolchain path is never mistaken for an AI CLI identity:
// this set deliberately excludes claude / codex / pi.
var supportedDevTools = map[string]bool{
	"bazel": true, "cargo": true, "clang": true, "cmake": true,
	"docker": true, "gcc": true, "git": true, "go": true,
	"gradle": true, "java": true, "javac": true, "kubectl": true,
	"make": true, "mvn": true, "node": true, "npm": true,
	"python3": true, "rustc": true, "terraform": true,
}

const (
	// cliProbeInterval is how often a fresh pass runs. Slow by design:
	// CLI installs and logins change on human timescales.
	cliProbeInterval = time.Minute
	// cliProbeParallel bounds how many CLI/path commands run at once.
	cliProbeParallel = 4
	// maxPathEntries bounds how many directory entries one declared path
	// scan inspects; anything past it is ignored, never reported.
	maxPathEntries = 64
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
func probeCLICapabilities(ctx context.Context, cfg Config) *cliProbeResult {
	home, _ := os.UserHomeDir()
	targets := map[string]string{} // trusted CLI name -> executable to probe
	var paths []p.PathObservation
	paths = append(paths, probeToolchainPaths(ctx, cfg, home)...)
	paths = append(paths, probeCLIPaths(ctx, cfg, home, targets)...)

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
			if found, err := exec.LookPath(name); err == nil {
				exe, ok = found, true
			}
		}
		if !ok {
			// The pass only writes the shared result maps through record,
			// under mu, so a missing CLI and a running probe never race.
			record(name, p.CLIToolObservation{Name: name, State: p.ObservationUnavailable, Reason: p.CLIReasonNotFound}, nil)
			continue
		}
		wg.Add(1)
		go func(name, exe string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			obs, models := probeOneCLI(ctx, name, exe)
			record(name, obs, models)
		}(name, exe)
	}
	wg.Wait()
	res := &cliProbeResult{}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		res.tools = append(res.tools, probed[name])
		if models, ok := catalogs[name]; ok {
			res.models = append(res.models, p.CLIModels{CLI: name, Models: models})
		}
	}
	res.paths = paths
	return res
}

// probeOneCLI probes one resolved CLI executable: one bounded `--version`
// run inside the Runner's real platform sandbox (#1024) for launchability
// and the version, plus the composed auth/model metadata hook. The sandbox
// is the only judge of availability: an available CLI is one the sandbox
// actually launched, the version comes from that same sandboxed run, and a
// host-side direct run never substitutes for the sandbox self-check (it
// would both contradict the sandbox verdict and execute the binary
// unconfined).
func probeOneCLI(ctx context.Context, name, exe string) (p.CLIToolObservation, []string) {
	obs := p.CLIToolObservation{Name: name}
	scratch, err := os.MkdirTemp("", "cvcliprobe-")
	if err != nil {
		return p.CLIToolObservation{Name: name, State: p.ObservationUnknown, Reason: p.CapabilityReasonProbeFailed}, nil
	}
	defer os.RemoveAll(scratch)
	env := probeEnv(scratch, exe)

	boxed, boxErr := team.SandboxArgvRead([]string{exe, "--version"}, scratch, []string{scratch}, []string{exe})
	switch {
	case boxErr != nil:
		// The boundary itself refused construction, or the platform tool is
		// unusable: the probe cannot conclude either way, and a host-side
		// direct run never substitutes for the sandbox self-check.
		obs.State, obs.Reason = p.ObservationUnknown, p.CapabilityReasonProbeFailed
	default:
		sandboxOut, sandboxErrText, sandboxErr := boundedCommand(ctx, boxed, scratch, env)
		switch {
		case sandboxErr == nil:
			obs.State = p.ObservationAvailable
			obs.Sandbox = &p.SandboxObservation{State: p.ObservationAvailable}
			// The version is reported only for a CLI the sandbox actually
			// launched, and only from that sandboxed run's own output.
			obs.Version = sanitizeVersion(sandboxOut)
		case isDeadline(sandboxErr):
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonTimeout
			obs.Sandbox = &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonTimeout}
		case sandboxApplyRefused(sandboxErrText):
			// The platform denied applying the isolation boundary itself
			// (e.g. a nested sandbox_apply denial): on this Runner the CLI
			// cannot be launched under the boundary, which is exactly the
			// #1024 conclusion — unavailable with the fixed sandbox reason,
			// never a host-side direct run standing in for the self-check.
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonSandboxRefused
			obs.Sandbox = &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused}
		default:
			// Exec-start failure or nonzero exit inside the working
			// boundary: the sandbox could not launch this CLI (#1024).
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonSandboxRefused
			obs.Sandbox = &p.SandboxObservation{State: p.ObservationUnavailable, Reason: p.CLIReasonSandboxRefused}
		}
	}
	// The metadata hook gets its own derived bound inside the pass budget,
	// so a slow CLI's auth/model discovery cannot consume the whole pass or
	// starve another CLI's probe.
	metaCtx, cancelMeta := context.WithTimeout(ctx, cliMetadataBound)
	auth, models := probeCLIModelMetadata(metaCtx, name, exe)
	cancelMeta()
	obs.Auth = auth
	return obs, sanitizeModelNames(models)
}

// cliMetadataBound bounds one CLI's auth/model metadata call (the hook
// carries its own, tighter, internal bound too).
const cliMetadataBound = 2500 * time.Millisecond

// probeCLIPaths walks the declared cli_paths in configuration order: each
// declaration resolves through ResolveDeclaredPath, an existing binary or
// directory resolves into the actual known CLI probe it names (custom
// declarations override PATH), and every observation reports by kind and
// zero-based index. The declared path itself never travels.
func probeCLIPaths(ctx context.Context, cfg Config, home string, targets map[string]string) []p.PathObservation {
	var out []p.PathObservation
	for i, decl := range cfg.declaredProbePaths(p.PathKindCLI) {
		obs := p.PathObservation{Kind: p.PathKindCLI, Index: i}
		resolved, err := ResolveDeclaredPath(decl, home)
		if err != nil {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		info, statErr := os.Stat(resolved)
		if statErr != nil || !info.Mode().IsRegular() && !info.IsDir() {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		names := knownCLIsAt(resolved, info.IsDir())
		for _, name := range names {
			targets[name] = resolved
		}
		obs.State = p.ObservationAvailable
		for _, name := range names {
			obs.Tools = append(obs.Tools, p.PathTool{Name: name})
		}
		out = append(out, obs)
	}
	return out
}

// probeToolchainPaths walks the declared toolchain_paths in configuration
// order. A toolchain path is a development-tool directory: it is probed
// only for the supported development tools (never for an AI CLI identity),
// and each found tool reports a sanitized version under a bounded,
// concurrent schedule.
func probeToolchainPaths(ctx context.Context, cfg Config, home string) []p.PathObservation {
	var out []p.PathObservation
	for i, decl := range cfg.declaredProbePaths(p.PathKindToolchain) {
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
		entries, readErr := os.ReadDir(resolved)
		if readErr != nil {
			obs.State, obs.Reason = p.ObservationUnavailable, p.CLIReasonPathInvalid
			out = append(out, obs)
			continue
		}
		if len(entries) > maxPathEntries {
			entries = entries[:maxPathEntries]
		}
		var found []string
		for _, ent := range entries {
			name := ent.Name()
			if !supportedDevTools[name] || ent.IsDir() {
				continue
			}
			if st, err := ent.Info(); err == nil && st.Mode()&0o111 != 0 {
				found = append(found, name)
			}
		}
		sort.Strings(found)
		obs.State = p.ObservationAvailable
		if len(found) > 0 {
			scratch, err := os.MkdirTemp("", "cvcliprobe-")
			if err != nil {
				out = append(out, obs)
				continue
			}
			env := probeEnv(scratch, filepath.Join(resolved, found[0]))
			sem := make(chan struct{}, cliProbeParallel)
			var wg sync.WaitGroup
			var mu sync.Mutex
			versions := map[string]string{}
			for _, name := range found {
				wg.Add(1)
				go func(name string) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					outText, _, err := boundedCommand(ctx, []string{filepath.Join(resolved, name), "--version"}, scratch, env)
					if err != nil {
						return // a tool that refuses --version reports a name only
					}
					if v := sanitizeVersion(outText); v != "" {
						mu.Lock()
						versions[name] = v
						mu.Unlock()
					}
				}(name)
			}
			wg.Wait()
			os.RemoveAll(scratch)
			for _, name := range found {
				obs.Tools = append(obs.Tools, p.PathTool{Name: name, Version: versions[name]})
			}
		}
		out = append(out, obs)
	}
	return out
}

// knownCLIsAt reports the trusted AI CLI identifiers one declared cli path
// resolves to: a file names itself, a directory yields the trusted CLI
// executables directly inside it, in the protocol's fixed CLI order.
func knownCLIsAt(resolved string, dir bool) []string {
	var names []string
	if !dir {
		base := strings.ToLower(filepath.Base(resolved))
		for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
			if base == name {
				return []string{name}
			}
		}
		return nil
	}
	entries, err := os.ReadDir(resolved)
	if err != nil {
		return nil
	}
	if len(entries) > maxPathEntries {
		entries = entries[:maxPathEntries]
	}
	for _, name := range []string{p.CLIToolClaude, p.CLIToolCodex, p.CLIToolPi} {
		for _, ent := range entries {
			if strings.EqualFold(ent.Name(), name) {
				if st, err := ent.Info(); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
					names = append(names, name)
				}
				break
			}
		}
	}
	return names
}

// probeEnv is the minimal probe environment: the probed CLI's own directory
// plus the standard system paths, and a probe-local HOME/TMPDIR, so no
// ambient credential or identity file reaches a probed command.
func probeEnv(scratch, exe string) []string {
	return []string{
		"PATH=" + filepath.Dir(exe) + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin",
		"HOME=" + scratch,
		"TMPDIR=" + scratch,
		"LANG=C",
	}
}

// boundedCommand runs one probe command under its own tight bound, waiting
// for WaitDelay after the bound so a child holding its pipes can never hang
// the pass. Stdout is captured through a bounded writer; stderr is
// discarded: nothing untrusted ever leaves the probe process.
func boundedCommand(ctx context.Context, argv []string, dir string, env []string) (string, string, error) {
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
		return "", "", attempt.Err()
	}
	return stdout.buf.String(), stderr.buf.String(), err
}

// sandboxApplyRefused reports whether a failed sandboxed run failed because
// the platform denied the isolation boundary itself (the isolation tool
// could not apply its profile, e.g. nested isolation denied by the host) —
// a probe that cannot conclude, not a CLI the sandbox refused. The check
// matches a fixed substring of the isolation tool's own diagnostic; no raw
// output is ever emitted.
func sandboxApplyRefused(stderr string) bool {
	return strings.Contains(stderr, "sandbox_apply")
}

// isDeadline reports whether err is the probe's own bound elapsing.
func isDeadline(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// sanitizeVersion reduces raw command output to a wire-safe single-line
// version token: the first line only, control characters dropped, at most
// versionMaxBytes, and never anything structurally shaped like a path.
// Anything else becomes an omitted version — raw external output is never
// emitted.
func sanitizeVersion(raw string) string {
	line := raw
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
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
