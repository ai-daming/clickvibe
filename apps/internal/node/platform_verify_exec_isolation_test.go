package node

// Platform-verify command isolation tests (#828). The acceptance command
// runs under the same write boundary and credential boundary as the
// project's own checks: a command cannot clear files beside its workspace,
// cannot see provider API keys, and a boundary that cannot be established
// refuses to run the command and reports an explicit failure — never passed.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// requireRealVerifySandbox proves the product's write boundary (the Team
// sandbox argv the acceptance command runs under) is actually enforced on
// this host: a write outside the workspace must be denied. When the host
// refuses to apply any nested sandbox (the probe the stand-in answers), the
// boundary cannot be exercised here, so these live isolation tests skip;
// the injected boundary-failure orchestration test covers the refusal path
// separately, without a live boundary.
func requireRealVerifySandbox(t *testing.T) {
	t.Helper()
	work := t.TempDir()
	outside := filepath.Join(t.TempDir(), "probe")
	wrapped, err := verifySandboxArgv([]string{"/bin/sh", "-c", "echo x > " + outside}, work, nil, nil, nil)
	if err != nil {
		// A runtime that accepts the sandbox argv but leaves the mounts inert
		// (fsbox.ErrNotEnforced, seen on a restricted CI runner, Issue #1017)
		// is a real boundary defect: it must fail, not skip, so hosted CI can
		// never turn an ineffective isolation into a green suite.
		if isInertIsolationError(err) {
			t.Fatalf("filesystem isolation is present but not enforced; live isolation fails, not skips: %v", err)
		}
		t.Skipf("filesystem isolation unavailable on this host: %v", err)
	}
	cmd := exec.Command(wrapped[0], wrapped[1:]...)
	cmd.Dir = work
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	if runErr == nil {
		if _, statErr := os.Stat(outside); statErr == nil {
			t.Fatalf("write boundary not enforced: outside write succeeded")
		}
		t.Fatalf("write boundary probe exited 0 without writing; cannot verify enforcement")
	}
	if _, statErr := os.Stat(outside); statErr == nil {
		t.Fatalf("write boundary not enforced: probe file exists outside the workspace")
	}
	if strings.Contains(stderr.String(), "sandbox_apply: Operation not permitted") {
		t.Skipf("host refuses to apply nested sandbox: %s", strings.TrimSpace(stderr.String()))
	}
}

// TestPlatformVerifyCommandWriteScope runs a command that tries to clear a
// file in the adjacent workspace beside its checkout. The command's write
// boundary is its own attempt directory, so the neighbour survives; the
// command's failure to delete it inside the boundary is reported as the
// command executed, and the neighbour is untouched.
func TestPlatformVerifyCommandWriteScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sandbox boundary is unix-only")
	}
	requireRealVerifySandbox(t)
	f, req := newVerifyFixture(t, "issue-write-scope")
	neighbour := filepath.Join(t.TempDir(), "neighbour.txt")
	if err := os.WriteFile(neighbour, []byte("keep\n"), 0o644); err != nil {
		t.Fatalf("write neighbour: %v", err)
	}
	// The probe tries to clear a file beside its workspace and always exits
	// 0; the neighbour's own bytes are the evidence, not the exit code.
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "git-head", Argv: []string{"git", "rev-parse", "HEAD"}},
		{Name: "clear-neighbour", Argv: []string{"sh", "-c", `if rm -f "$1" 2>/dev/null; then echo removed; fi; echo probe-done`, "sh", neighbour}},
	}
	f.mu.Lock()
	f.claimAck = func() (int, any) { return 200, f.claimResponse(t, req, 1) }
	f.mu.Unlock()

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
	if _, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req)); err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.receipts) != 1 {
		t.Fatalf("receipts: %d, want 1", len(f.receipts))
	}
	if _, err := os.Stat(neighbour); err != nil {
		t.Fatalf("adjacent workspace file was removed by the acceptance command: %v", err)
	}
	b, err := os.ReadFile(neighbour)
	if err != nil || string(b) != "keep\n" {
		t.Fatalf("adjacent workspace file changed: %q, %v", b, err)
	}
	if got := f.receipts[0].Commands[0]; got.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("command under the write boundary should pass: %+v", got)
	}
}

// TestPlatformVerifyAPIKeyExcluded gives an ambient OPENAI_API_KEY (a
// meaningless value, not a real credential) to the Runner process and proves
// the acceptance child's environment does not carry it, while ordinary build
// variables still pass through.
func TestPlatformVerifyAPIKeyExcluded(t *testing.T) {
	const marker = "not-a-real-key-828"
	t.Setenv("OPENAI_API_KEY", marker)
	t.Setenv("ANTHROPIC_API_KEY", marker)
	t.Setenv("VERIFY_SAFE_BUILD_FLAG", "kept")
	// The product builds the child environment itself; that is what the
	// subprocess receives.
	_, joined, _ := verifyTestEnv(t, t.TempDir())
	// Extra: the key also stays out of the real child process environment on
	// a host where the boundary is enforced.
	t.Run("child env", func(t *testing.T) {
		requireRealVerifySandbox(t)
		work := t.TempDir()
		scratch, env, toolPath := verifyTestEnv(t, work)
		out := filepath.Join(work, "env.txt")
		res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
			Name: "dump-env",
			Argv: []string{"sh", "-c", "env > " + out + " || true"},
		}, nil, 30*time.Second)
		if res.Outcome != p.PlatformVerifyPassed {
			t.Fatalf("dump-env failed: %+v", res)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("read child env: %v", err)
		}
		if strings.Contains(string(b), marker) || strings.Contains(string(b), "OPENAI_API_KEY") {
			t.Fatalf("child process environment leaked the API key")
		}
		if strings.Contains(string(b), "VERIFY_SAFE_BUILD_FLAG=kept") {
			t.Fatalf("an unlisted host variable entered the child environment")
		}
	})
	for _, leak := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY"} {
		for _, kv := range joined {
			if strings.HasPrefix(kv, leak+"=") {
				t.Fatalf("acceptance environment leaked %s: %s", leak, kv)
			}
		}
	}
	if strings.Contains(strings.Join(joined, "\n"), "VERIFY_SAFE_BUILD_FLAG=kept") {
		t.Fatalf("an unlisted host variable entered the acceptance environment")
	}
	if strings.Contains(strings.Join(joined, "\n"), marker) {
		t.Fatalf("API key marker reached the acceptance environment")
	}
}

// TestPlatformVerifyIsolationFailureRefusesCommand makes the write-boundary
// launcher fail and proves the command never starts, that the runner never
// falls back to the plain launcher, and that the receipt reports an explicit
// failure with the bounded cause — never passed, never untested.
//
// The injected failure leg is pure controlled orchestration and needs no
// live boundary, so it never skips. The same-entry recovery leg runs
// through whatever boundary is in effect on this host: the real platform
// sandbox (sandbox-exec on macOS, bwrap on Linux) where a nested boundary
// can be applied, otherwise the declared test stand-in — installed here
// and logged as such, never silently substituted. Real write isolation
// itself stays covered by the requireRealVerifySandbox-guarded tests.
func TestPlatformVerifyIsolationFailureRefusesCommand(t *testing.T) {
	boundaryBase := teamVerifyBoundaryBase(t)
	f, req := newVerifyFixture(t, "issue-isolation-fail")
	marker := filepath.Join(t.TempDir(), "ran")
	// Written relative to the sandboxed checkout: the attempt workspace is
	// the only writable tree inside the boundary, so the recovery evidence
	// must land there.
	marker2 := "recovered"
	req.Commands = []p.PlatformVerifyCommand{
		{Name: "touch-marker", Argv: []string{"sh", "-c", "echo ran > " + marker}},
		{Name: "same-entry-recovery", Argv: []string{"sh", "-c", "echo recovered > " + marker2}},
	}
	f.mu.Lock()
	f.claimAck = func() (int, any) { return 200, f.claimResponse(t, req, 2) }
	f.mu.Unlock()

	origSandbox := verifySandboxArgv
	origLauncher := verifyCommandLauncher
	failures := 0
	verifySandboxArgv = func(argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
		failures++
		if failures == 1 {
			return nil, errors.New("sandbox unavailable: injected failure")
		}
		return origSandbox(argv, work, writable, toolPath, readable)
	}
	var launchedArgv []string
	verifyCommandLauncher = func(ctx context.Context, argv ...string) *exec.Cmd {
		launchedArgv = append(launchedArgv, argv...)
		return origLauncher(ctx, argv...)
	}
	t.Cleanup(func() {
		verifySandboxArgv = origSandbox
		verifyCommandLauncher = origLauncher
	})

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
	got, err := f.client.runPlatformVerify(t.Context(), cfg, mustClaim(t, f, req))
	if err != nil {
		t.Fatalf("runPlatformVerify: %v", err)
	}
	if got != p.PlatformVerifyReceiptAccepted {
		t.Fatalf("receipt ack: %s", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("acceptance command ran despite isolation failure: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.postAttempts) != 1 {
		t.Fatalf("receipt post attempts: %d, want 1", len(f.postAttempts))
	}
	r := f.postAttempts[0]
	if r.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("receipt outcome: %s, want failed; receipt %+v", r.Outcome, r)
	}
	if len(r.Commands) != 2 {
		t.Fatalf("command results: %+v", r.Commands)
	}
	if r.Commands[0].Outcome != p.PlatformVerifyFailed ||
		!strings.Contains(r.Commands[0].Cause, "filesystem isolation unavailable") {
		t.Fatalf("first command result: %+v", r.Commands[0])
	}
	if r.Commands[1].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("recovery command result: %+v", r.Commands[1])
	}
	if len(launchedArgv) == 0 || !strings.Contains(strings.Join(launchedArgv, " "), "recovered") {
		t.Fatalf("plain launcher ran beyond the recovered same-entry command: %v", launchedArgv)
	}
	// The same attempt recovers: the second command runs through the
	// boundary entry in effect on this host — the real platform sandbox
	// where a nested one can be applied, the declared stand-in otherwise.
	if len(launchedArgv) == 0 || !strings.Contains(strings.Join(launchedArgv, " "), "recovered") ||
		filepath.Base(launchedArgv[0]) != boundaryBase {
		t.Fatalf("same-entry recovery did not run through the %q boundary: %v", boundaryBase, launchedArgv)
	}
	if !strings.Contains(r.Cause, "sandbox unavailable") {
		t.Fatalf("receipt cause: %q", r.Cause)
	}
}

// TestPlatformVerifyRealSandboxFailureRun drives the real launcher on a
// write outside the boundary: the command reports the failure itself and the
// receipt is an executed failure with the bounded output as cause.
func TestPlatformVerifyCommandOutsideWriteFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sandbox boundary is unix-only")
	}
	requireRealVerifySandbox(t)
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	outside := filepath.Join(t.TempDir(), "escape")
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "escape",
		Argv: []string{"sh", "-c", "echo x > " + outside},
	}, nil, 30*time.Second)
	if _, err := os.Stat(outside); !os.IsNotExist(err) {
		t.Fatalf("command wrote outside its boundary: %v", err)
	}
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("escaped write: outcome %s, want failed: %+v", res.Outcome, res)
	}
	if res.Cause == "" {
		t.Fatalf("failed result without a cause: %+v", res)
	}
}
