//go:build darwin

package node

// Issue #1131: on macOS the probe's default PATH is the executable's
// directory, the declared toolchain paths, the standard Homebrew bin
// directories that actually exist as directories, then /usr/bin:/bin —
// deduped, explicit configuration first, no relative (implicit
// current-directory) entry, and a missing or non-directory Homebrew
// candidate contributes nothing. The candidate list is redirected to
// fixture directories, so the assembly is deterministic on any host, with
// or without a real Homebrew install. The probe cases run the real macOS
// isolation boundary when the host permits it: one managed Pi launcher
// reached through a non-Brew symlink whose runtime comes only from the new
// default Homebrew PATH entry succeeds, an unmanaged `#!/usr/bin/env node`
// Pi entry launches the entry inside the boundary but its `node` lookup
// fails under the entry-file-only grant scope (runtime-missing, never
// available), and a missing runtime stays a bounded runtime-missing verdict.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func envPATH(t *testing.T, env []string) string {
	t.Helper()
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "PATH" {
			return v
		}
	}
	t.Fatal("probe env carries no PATH")
	return ""
}

func overrideHomebrewCandidates(t *testing.T, candidates ...string) {
	t.Helper()
	prev := homebrewProbePathCandidates
	homebrewProbePathCandidates = append([]string(nil), candidates...)
	t.Cleanup(func() { homebrewProbePathCandidates = prev })
}

func darwinFixtureRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func TestProbeEnvWithDirsDarwinDefaultOrder(t *testing.T) {
	root := t.TempDir()
	brewArm := filepath.Join(root, "opt", "homebrew", "bin")
	brewIntel := filepath.Join(root, "usr", "local", "bin")
	for _, dir := range []string{brewArm, brewIntel} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	overrideHomebrewCandidates(t, brewArm, brewIntel)

	exe := filepath.Join(root, "run", "bin", "pi")
	toolchain := filepath.Join(root, "jdk-21", "bin")
	if err := os.MkdirAll(toolchain, 0o755); err != nil {
		t.Fatal(err)
	}
	// A duplicate of the executable directory and of a Homebrew directory
	// among the declared toolchain paths must collapse, order kept.
	got := envPATH(t, probeEnvWithDirs(t.TempDir(), exe, []string{toolchain, filepath.Dir(exe), brewArm}))
	want := strings.Join([]string{
		filepath.Dir(exe), toolchain, brewArm, brewIntel,
		"/usr/bin", "/bin",
	}, string(os.PathListSeparator))
	if got != want {
		t.Fatalf("darwin default probe PATH = %q, want %q", got, want)
	}
	for _, entry := range filepath.SplitList(got) {
		if !filepath.IsAbs(entry) {
			t.Fatalf("probe PATH carries a relative entry %q", entry)
		}
	}
}

func TestProbeEnvWithDirsDarwinFiltersAbsentAndNonDirectory(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "opt", "homebrew", "bin")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	notDir := filepath.Join(root, "usr", "local", "bin")
	// The parent directories must exist for the fixture to place a regular
	// file at the candidate path; the file itself stays a non-directory.
	if err := os.MkdirAll(filepath.Dir(notDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	overrideHomebrewCandidates(t, existing, notDir, filepath.Join(root, "absent"))

	exe := filepath.Join(root, "bin", "pi")
	got := envPATH(t, probeEnvWithDirs(t.TempDir(), exe, nil))
	want := strings.Join([]string{
		filepath.Dir(exe), existing,
		"/usr/bin", "/bin",
	}, string(os.PathListSeparator))
	if got != want {
		t.Fatalf("filtered probe PATH = %q, want %q", got, want)
	}
}

func TestProbeEnvWithDirsDarwinDropsImplicitCurrentDirectoryAndDedupesSystemPaths(t *testing.T) {
	root := t.TempDir()
	existing := filepath.Join(root, "opt", "homebrew", "bin")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	overrideHomebrewCandidates(t, existing, existing)

	// Explicit relative and empty toolchain entries are dropped; /usr/bin
	// and /bin are part of the deduped sequence (not appended blindly), and
	// a relative executable contributes no implicit "." entry.
	exe := filepath.Join("/usr", "bin", "pi")
	got := envPATH(t, probeEnvWithDirs(t.TempDir(), exe, []string{"", ".", "relative/bin", "/usr/bin", existing}))
	want := strings.Join([]string{"/usr/bin", existing, "/bin"}, string(os.PathListSeparator))
	if got != want {
		t.Fatalf("deduped probe PATH = %q, want %q", got, want)
	}
	got = envPATH(t, probeEnvWithDirs(t.TempDir(), "pi", nil))
	want = strings.Join([]string{existing, "/usr/bin", "/bin"}, string(os.PathListSeparator))
	if got != want {
		t.Fatalf("relative exe probe PATH = %q, want %q", got, want)
	}
	for _, entry := range filepath.SplitList(got) {
		if entry == "" || entry == "." || !filepath.IsAbs(entry) {
			t.Fatalf("probe PATH carries an implicit/relative entry %q in %q", entry, got)
		}
	}
}

func TestProbeEnvWithDirsDarwinRealStandardPrefixes(t *testing.T) {
	// The production candidate list, against the real host: whatever exists
	// must be exactly what the PATH picks up, in the fixed order.
	dirs := defaultProbePathDirs()
	idx := 0
	for _, prefix := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		info, err := os.Stat(prefix)
		exists := err == nil && info.IsDir()
		if !exists {
			continue
		}
		if idx >= len(dirs) || dirs[idx] != prefix {
			t.Fatalf("defaultProbePathDirs = %v, want existing standard prefix %q at position %d", dirs, prefix, idx)
		}
		idx++
	}
	if idx != len(dirs) {
		t.Fatalf("defaultProbePathDirs = %v, want only the existing standard prefixes", dirs)
	}
	for _, dir := range dirs {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("selected dir %q is not an existing directory", dir)
		}
	}
}

// writeDarwinBrewNodeFixture creates a minimal Homebrew Cellar layout whose
// bin/node symlink resolves to an executable Node fixture, with a receipt
// and keg lib directory so the real piRuntimeReads Homebrew-library grant
// derivation is exercised.
func writeDarwinBrewNodeFixture(t *testing.T, root, nodeScript string) (brewBin string) {
	t.Helper()
	brewRoot := filepath.Join(root, "brew")
	brewBin = filepath.Join(brewRoot, "bin")
	keg := filepath.Join(brewRoot, "Cellar", "node", "26")
	nodeTarget := filepath.Join(keg, "bin", "node")
	for _, dir := range []string{filepath.Dir(nodeTarget), filepath.Join(keg, "lib"), brewBin} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(nodeTarget, []byte(nodeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(keg, "INSTALL_RECEIPT.json"), []byte(`{"runtime_dependencies":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nodeTarget, filepath.Join(brewBin, "node")); err != nil {
		t.Fatal(err)
	}
	return brewBin
}

// writeDarwinManagedPiFixture lays out the managed Pi runtime pointer and
// release under <root>/piruntime/install and returns the non-Brew launcher
// symlink at <root>/home/.local/bin/pi pointing to <root>/piruntime/bin/pi.
func writeDarwinManagedPiFixture(t *testing.T, root, launcherScript string) (launcher string) {
	t.Helper()
	piRoot := filepath.Join(root, "piruntime")
	managed := filepath.Join(piRoot, "bin", "pi")
	install := filepath.Join(piRoot, "install")
	release := filepath.Join(install, "releases", "1.2.3")
	for _, dir := range []string{filepath.Dir(managed), release} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(managed, []byte(launcherScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(install, "current-version"), []byte("1.2.3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	launcherDir := filepath.Join(root, "home", ".local", "bin")
	if err := os.MkdirAll(launcherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher = filepath.Join(launcherDir, "pi")
	if err := os.Symlink(managed, launcher); err != nil {
		t.Fatal(err)
	}
	return launcher
}

func requireDarwinSandbox(t *testing.T) {
	t.Helper()
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary; real probe cases need a working sandbox")
	}
}

// boundedHostOutput is a test-only control helper: it runs one fixture
// launcher directly on the host with the given PATH under the probe's
// command bound, to prove a fixture launches outside the boundary. It is
// never a product verdict — the probe itself never runs host-side.
func boundedHostOutput(exe, path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), cliCommandBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--version")
	cmd.Env = []string{"PATH=" + path}
	out, err := cmd.Output()
	return string(out), err
}

// Real Darwin probe success with empty toolchain_paths: the managed Pi
// launcher lives behind a non-Brew ~/.local/bin/pi symlink and its only
// `node` is the fixture Homebrew default path entry, so the default PATH
// reaches node and piRuntimeReads grants exactly that node and its libs.
func TestProbeSandboxVersionDarwinManagedPiUsesDefaultHomebrewPath(t *testing.T) {
	requireDarwinSandbox(t)
	root := darwinFixtureRoot(t)
	brewBin := writeDarwinBrewNodeFixture(t, root, "#!/bin/sh\necho pi 9.9.9-brew\n")
	launcher := writeDarwinManagedPiFixture(t, root, "#!/usr/bin/env node\n")
	overrideHomebrewCandidates(t, brewBin)

	vp := probeSandboxVersion(context.Background(), launcher, nil)
	if vp.state != p.ObservationAvailable || vp.version != "pi 9.9.9-brew" ||
		vp.sandbox == nil || vp.sandbox.State != p.ObservationAvailable {
		t.Fatalf("managed Pi via default Homebrew PATH = %+v, want available with the fixture node's version", vp)
	}
}

// Real Darwin probe of an unmanaged `#!/usr/bin/env node` Pi entry (a
// regular file in ~/.local/bin, no managed pointer/release layout): the
// unchanged grant scope for a Pi without the managed layout covers only
// the entry file itself (piRuntimeReads grants nothing), so inside the
// boundary `env` cannot see the Homebrew `node` even though the probe PATH
// lists its directory — a host PATH entry is not a sandbox-visible file.
// The launch then fails exactly like a missing runtime (exit 127, env
// wording), which the #1132 contract classifies as runtime-missing with a
// plain available sandbox; it is never reported available.
func TestProbeSandboxVersionDarwinUnmanagedPiRuntimeMissingWithDefaultHomebrewPath(t *testing.T) {
	requireDarwinSandbox(t)
	root := darwinFixtureRoot(t)
	brewBin := writeDarwinBrewNodeFixture(t, root, "#!/bin/sh\necho pi 9.9.9-brew\n")
	launcherDir := filepath.Join(root, "unmanaged", ".local", "bin")
	if err := os.MkdirAll(launcherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	launcher := filepath.Join(launcherDir, "pi")
	if err := os.WriteFile(launcher, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	overrideHomebrewCandidates(t, brewBin)

	// Bounded host-side control with the same entry file and the same
	// probe-constructed PATH: outside the boundary the launch succeeds, so
	// the sandboxed failure below is the boundary's file visibility, not a
	// broken fixture. The probe itself never runs host-side; this control
	// exists only to keep this test from passing on a dead fixture.
	controlOut, err := boundedHostOutput(launcher, probeEnvPath(launcher, nil))
	if err != nil || strings.TrimSpace(controlOut) != "pi 9.9.9-brew" {
		t.Fatalf("host-side control with the same PATH = %q, %v; want the fixture version — the fixture must be proven working", controlOut, err)
	}

	start := time.Now()
	vp := probeSandboxVersion(context.Background(), launcher, nil)
	if elapsed := time.Since(start); elapsed > cliCommandBound+2*time.Second {
		t.Fatalf("unmanaged Pi probe took %v, want a bounded failure", elapsed)
	}
	if vp.state != p.ObservationUnavailable || vp.reason != p.CLIReasonRuntimeMissing || vp.version != "" {
		t.Fatalf("unmanaged Pi = %+v, want unavailable/runtime-missing with no version (the boundary cannot read node behind the entry-only grant)", vp)
	}
	if vp.sandbox == nil || vp.sandbox.State != p.ObservationAvailable || vp.sandbox.Reason != "" {
		t.Fatalf("unmanaged Pi sandbox = %+v, want plain available (the entry launched inside the boundary; the failure is the runtime lookup)", vp.sandbox)
	}
}

// Failure Path: with no Homebrew default directory present and no runtime
// on the probe PATH, the managed Pi launcher's sandboxed self-check stays a
// deterministic, bounded runtime-missing failure. The launcher shebang
// names a fixture-unique runtime so a host /usr/bin entry can never mask
// the missing-runtime fixture.
func TestProbeSandboxVersionDarwinMissingRuntimeBounded(t *testing.T) {
	requireDarwinSandbox(t)
	root := darwinFixtureRoot(t)
	launcher := writeDarwinManagedPiFixture(t, root, "#!/usr/bin/env cvprobe-absent-node-1131\n")
	overrideHomebrewCandidates(t,
		filepath.Join(root, "absent-opt-homebrew-bin"),
		filepath.Join(root, "absent-usr-local-bin"),
	)

	start := time.Now()
	vp := probeSandboxVersion(context.Background(), launcher, nil)
	if elapsed := time.Since(start); elapsed > cliCommandBound+2*time.Second {
		t.Fatalf("missing-runtime probe took %v, want a bounded failure", elapsed)
	}
	if vp.state != p.ObservationUnavailable || vp.reason != p.CLIReasonRuntimeMissing || vp.version != "" {
		t.Fatalf("missing-runtime Pi = %+v, want unavailable/runtime-missing with no version", vp)
	}
	if vp.sandbox == nil || vp.sandbox.State != p.ObservationAvailable || vp.sandbox.Reason != "" {
		t.Fatalf("missing-runtime sandbox = %+v, want plain available", vp.sandbox)
	}
}
