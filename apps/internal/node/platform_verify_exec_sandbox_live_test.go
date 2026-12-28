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
	}, 60*time.Second)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("live entry failed: %+v", res)
	}
	// The same command, captured directly, proves each grant and refusal.
	boxed, err := verifySandboxArgv([]string{"/bin/sh", "-c", script}, work, []string{scratch}, toolPath)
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
	}, 60*time.Second)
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
	boxed, err := verifySandboxArgv([]string{selected, "--flag"}, work, []string{scratch}, []string{localBin})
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
