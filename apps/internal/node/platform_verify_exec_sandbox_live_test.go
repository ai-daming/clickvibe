//go:build linux

package node

// Live Linux entry evidence for the fsbox platform-verify boundary (#1017):
// on a host where the isolation probe really applies, the sandboxed
// acceptance command runs the controlled tool, reaches its authorized
// grants, and is denied everything else — the worktree sibling, the ambient
// home tree and the host credentials. The refused-launch path is exercised
// with an unauthorized absolute executable, which must fail closed before
// any process starts.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func requireFsboxVerifyHost(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("bwrap"); err != nil {
		t.Skip("bubblewrap not installed; live fsbox entry not verifiable on this host")
	}
	requireRealVerifySandbox(t)
}

func TestFsboxVerifyLiveProjectHomeOverlay(t *testing.T) {
	requireFsboxVerifyHost(t)
	cache, work, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	seed, err := gocache.PrepareHomeOverlay(cache, "verify", filepath.Join(t.TempDir(), "upper"), work, scratch)
	if err != nil {
		t.Fatal(err)
	}
	lower, upper, _ := seed.Paths()
	if err := os.Mkdir(filepath.Join(upper, ".cache"), 0o700); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upper, ".cache", "asset"), []byte("baseline"), 0o600); err != nil {
		seed.Close()
		t.Fatal(err)
	}
	err = seed.Promote()
	seed.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, closeHome, overlayErr := prepareVerifyProjectHome(t.Context(), cache, "verify", work, scratch)
	script := `test "$(cat "$HOME/.cache/asset")" = baseline; printf private > "$HOME/.cache/asset"`
	if overlayErr == nil {
		defer closeHome()
		t.Log("verification is using a native HOME overlay")
	} else {
		if !strings.HasPrefix(overlayErr.Error(), "project HOME overlay probe:") || strings.Contains(overlayErr.Error(), scratch) {
			t.Fatalf("overlay fallback diagnostic: %v", overlayErr)
		}
		t.Logf("verification is using a private HOME: %v", overlayErr)
		script = `test ! -e "$HOME/.cache/asset"; mkdir -p "$HOME/.cache"; printf private > "$HOME/.cache/asset"`
	}
	env, path, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatal(err)
	}
	res := runVerifyCommand(ctx, work, scratch, env, path, p.PlatformVerifyCommand{
		Name: "project-home",
		Argv: []string{"sh", "-ec", script},
	}, nil, 10*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("verification HOME: %+v", res)
	}
	if data, err := os.ReadFile(filepath.Join(lower, ".cache", "asset")); err != nil || string(data) != "baseline" {
		t.Fatalf("verification wrote into the baseline: %q, %v", data, err)
	}
}

// TestFsboxVerifyLiveEntryGrantedAndDenied runs a real shell as an
// acceptance command inside the fsbox boundary and records what it can and
// cannot reach: the worktree and scratch are usable, the ambient home and
// sibling workspaces are invisible, and the host credential files are
// unreadable.
func TestFsboxVerifyLiveEntryGrantedAndDenied(t *testing.T) {
	requireFsboxVerifyHost(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "candidate.txt"), []byte("candidate\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(t.TempDir(), "sibling.txt")
	if err := os.WriteFile(sibling, []byte("sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	script := "cat " + sibling + " 2>/dev/null && echo SIBLING-READ; " +
		"cat $HOME/../shadow-probe 2>/dev/null && echo SCRATCH-ESCAPE; " +
		"cat /etc/shadow 2>/dev/null && echo SHADOW-READ; " +
		"ls /root >/dev/null 2>&1 && echo ROOT-LISTED; " +
		"cat candidate.txt && echo WORK-READ; " +
		"echo attempt-note > $TMPDIR/note.txt && echo TMP-WRITE; " +
		"git --version"
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "live-boundary",
		Argv: []string{"sh", "-c", script},
	}, nil, 60*time.Second)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("live entry failed: %+v", res)
	}
	// The same command, captured directly, proves each grant and refusal.
	boxed, err := verifySandboxArgv(t.Context(), []string{"/bin/sh", "-c", script}, work, []string{scratch}, toolPath, nil)
	if err != nil {
		t.Fatalf("verify sandbox argv: %v", err)
	}
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Dir = work
	cmd.Env = env
	var full strings.Builder
	cmd.Stdout, cmd.Stderr = &full, &full
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandboxed probe: %v\noutput: %s", err, full.String())
	}
	got := full.String()
	for _, denied := range []string{"SIBLING-READ", "SCRATCH-ESCAPE", "SHADOW-READ", "ROOT-LISTED"} {
		if strings.Contains(got, denied) {
			t.Fatalf("sandbox leaked: %s in output %q", denied, got)
		}
	}
	for _, granted := range []string{"WORK-READ", "TMP-WRITE"} {
		if !strings.Contains(got, granted) {
			t.Fatalf("authorized grant missing (%s) in output %q", granted, got)
		}
	}
	if _, v, ok := strings.Cut(got, "git version"); !ok || strings.TrimSpace(v) == "" {
		t.Fatalf("controlled tool did not run inside the boundary: %q", got)
	}
}

// TestFsboxVerifyLiveUnauthorizedAbsoluteExecutableRejected: an absolute
// platform executable outside the trusted directories, the worktree and the
// system runtime is refused before any process starts — explicitly failed,
// never passed and never silently rewritten.
func TestFsboxVerifyLiveUnauthorizedAbsoluteExecutableRejected(t *testing.T) {
	requireFsboxVerifyHost(t)
	base := t.TempDir()
	private := filepath.Join(base, "private-tool")
	if err := os.WriteFile(private, []byte("#!/bin/sh\necho pwned\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "unauthorized-absolute",
		Argv: []string{private, "--version"},
	}, nil, 60*time.Second)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("unauthorized absolute executable outcome = %v, want failed", res.Outcome)
	}
	if res.ExitCode != nil {
		t.Fatalf("refused start must not carry an exit code: %+v", res)
	}
	if !strings.Contains(res.Cause, "outside the trusted tool directories") {
		t.Fatalf("refusal cause does not name the trust boundary: %q", res.Cause)
	}
	if _, err := os.Stat(filepath.Join(base, "launched")); err == nil {
		t.Fatalf("refused executable still ran")
	}
}

// TestFsboxVerifyLivePathEntryExactGrantOnly proves the narrowed resolver
// at the live boundary: a user-owned PATH directory grants exactly the
// authorized executable — a sibling private file in the same directory
// stays unreadable inside the sandbox.
func TestFsboxVerifyLivePathEntryExactGrantOnly(t *testing.T) {
	requireFsboxVerifyHost(t)
	base := t.TempDir()
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	localBin := filepath.Join(base, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(localBin, "hellotool")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\necho tool-ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(localBin, "secret.txt")
	if err := os.WriteFile(secret, []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	scratch := t.TempDir()
	env, _, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	selected, err := procenv.ExecutableLookup("hellotool", []string{localBin})
	if err != nil {
		t.Fatal(err)
	}
	boxed, err := verifySandboxArgv(t.Context(), []string{selected, "--flag"}, work, []string{scratch}, []string{localBin}, nil)
	if err != nil {
		t.Fatalf("verify sandbox argv: %v", err)
	}
	if boxed[0] != "/usr/bin/bwrap" {
		t.Fatalf("boundary launcher = %s", boxed[0])
	}
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Dir = work
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandboxed tool: %v\nstdout: %s stderr: %s", err, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "tool-ran") {
		t.Fatalf("authorized tool did not run: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "private") || strings.Contains(stderr.String(), "private") {
		t.Fatalf("PATH directory sibling leaked into the sandbox: %q %q", stdout.String(), stderr.String())
	}
}

// TestFsboxVerifyLiveSymlinkedLauncherKeepsPackageContext is the live
// regression for the production launcher defect: pi (and every other
// symlinked PATH launcher) resolves through a chain of host symlinks into a
// Node package bundle. A flat alias bind of the bundle entry file lost the
// launcher's real path, so Node failed with MODULE_NOT_FOUND; the resolver
// now grants the canonical file plus a sandbox-visible symlink at the alias
// spelling. The real pi launcher must report its version inside the fsbox
// boundary, and an ambient home file outside every grant stays unreadable.
func TestFsboxVerifyLiveSymlinkedLauncherKeepsPackageContext(t *testing.T) {
	requireFsboxVerifyHost(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory on this host: %v", err)
	}
	piPath := filepath.Join(home, ".local", "bin", "pi")
	if fi, err := os.Lstat(piPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Skip("real pi symlink launcher not installed on this host")
	}
	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "pi-version",
		Argv: []string{"pi", "--version"},
	}, nil, 120*time.Second)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("real pi launcher failed inside the boundary: %+v", res)
	}

	// Harmless adjacent denial: the ambient home file next to the granted
	// tool trees (never a grant) must stay unreadable through the launcher
	// entry, and the alias spelling must resolve to the canonical file.
	ambient := filepath.Join(home, ".profile")
	if _, err := os.Stat(ambient); err == nil {
		boxed, err := verifySandboxArgv(t.Context(), []string{"/bin/sh", "-c",
			"cat " + ambient + " 2>/dev/null && echo AMBIENT-READ; " +
				"test -L " + piPath + " && echo LINK-RESOLVES; " +
				"readlink -f " + piPath + " | grep -q cli.js && echo REALPATH-KEPT"},
			work, []string{scratch}, toolPath, nil)
		if err != nil {
			t.Fatalf("verify sandbox argv: %v", err)
		}
		cmd := exec.Command(boxed[0], boxed[1:]...)
		cmd.Dir = work
		cmd.Env = env
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("sandboxed probe: %v\noutput: %s", err, out.String())
		}
		if strings.Contains(out.String(), "AMBIENT-READ") {
			t.Fatalf("ambient home file leaked into the sandbox: %q", out.String())
		}
		if !strings.Contains(out.String(), "LINK-RESOLVES") || !strings.Contains(out.String(), "REALPATH-KEPT") {
			t.Fatalf("alias spelling lost its symlink semantics: %q", out.String())
		}
	}
}

// TestFsboxVerifyLiveChildToolDiscovery runs the authorized child tools the
// way the acceptance command reaches them — through /bin/sh and the
// controlled PATH — and requires each present tool to run under the shared
// boundary with its verified companion roots.
func TestFsboxVerifyLiveChildToolDiscovery(t *testing.T) {
	requireFsboxVerifyHost(t)
	var probes []string
	for _, probe := range []struct{ name, argv string }{
		{"go", "go version"},
		{"npm", "npm --version"},
		{"node", "node --version"},
		{"pi", "pi --version"},
		{"claude", "claude --version"},
		{"codex", "codex --version"},
	} {
		if _, err := exec.LookPath(probe.name); err != nil {
			continue // not installed on this host: nothing to verify
		}
		probes = append(probes, probe.argv+" >/dev/null 2>&1 && echo "+probe.name+"-OK; ")
	}
	if len(probes) == 0 {
		t.Skip("no authorized child tools installed on this host")
	}
	work := t.TempDir()
	scratch := t.TempDir()
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	script := strings.Join(probes, "")
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "child-tools",
		Argv: []string{"/bin/sh", "-c", script},
	}, nil, 180*time.Second)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("child tool discovery failed under the boundary: %+v", res)
	}
	// Capture the per-tool markers directly.
	boxed, err := verifySandboxArgv(t.Context(), []string{"/bin/sh", "-c", script}, work, []string{scratch}, toolPath, nil)
	if err != nil {
		t.Fatalf("verify sandbox argv: %v", err)
	}
	cmd := exec.Command(boxed[0], boxed[1:]...)
	cmd.Dir = work
	cmd.Env = env
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandboxed child tools: %v\noutput: %s", err, out.String())
	}
	for _, probe := range []struct{ name, argv string }{
		{"go", "go version"},
		{"npm", "npm --version"},
		{"node", "node --version"},
		{"pi", "pi --version"},
		{"claude", "claude --version"},
		{"codex", "codex --version"},
	} {
		if _, err := exec.LookPath(probe.name); err != nil {
			continue
		}
		if !strings.Contains(out.String(), probe.name+"-OK") {
			t.Fatalf("authorized child tool %q did not run under the boundary: %q", probe.name, out.String())
		}
	}
}
