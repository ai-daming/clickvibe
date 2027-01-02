package node

// Failure-path tests for the runner-owned launch acknowledgement pipe
// (#1131): the trusted script closes fd 3 before exec so the candidate and
// its descendants never inherit the pipe writer, and the ack collection is
// bounded — it finishes once the marker is read or the launch is resolved,
// never waiting indefinitely for a surviving writer. Unknown collection is
// treated conservatively and never becomes a replayable no-start.

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sandboxAckLauncherStub installs a launcher stub that emulates a
// sandbox-exec wrapper which execs the acknowledged inner launch through
// outer — a shell fragment that runs first while still holding fd 3.
func sandboxAckLauncherStub(t *testing.T, outer string) {
	t.Helper()
	origSandbox := verifySandboxArgv
	origLauncher := verifyCommandLauncher
	verifySandboxArgv = func(argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
		return append([]string{"/usr/bin/sandbox-exec", "-p", "(version 1)", "--"}, argv...), nil
	}
	verifyCommandLauncher = func(ctx context.Context, argv ...string) *exec.Cmd {
		// The launch after "--" already carries the acknowledgement script;
		// run it under the outer fragment, which inherits fd 3 and may
		// spawn writers that outlive the launch itself.
		sep := 0
		for i, a := range argv {
			if a == "--" {
				sep = i
				break
			}
		}
		inner := argv[sep+1:]
		args := append([]string{"-c", outer, "sh"}, inner...)
		return exec.CommandContext(ctx, "/bin/sh", args...)
	}
	t.Cleanup(func() {
		verifySandboxArgv = origSandbox
		verifyCommandLauncher = origLauncher
	})
}

// TestPlatformVerifyAckClosesFd3AndCompletesDespiteRetainedWriter proves
// the trusted script closes fd 3 before exec'ing the original argv: the
// candidate itself never sees the acknowledgement pipe, and a descendant
// spawned before the exec that retains the writer cannot stall the runner —
// the collection finishes as soon as the marker is read, so the launch
// keeps its real outcome in bounded time.
func TestPlatformVerifyAckClosesFd3AndCompletesDespiteRetainedWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fd 3 acknowledgement is unix-only")
	}
	sandboxAckLauncherStub(t, `sleep 30 >&3 2>&1 & exec "$@"`)
	work := t.TempDir()
	_, env, _ := verifyTestEnv(t, work)
	// The candidate proves fd 3 was closed before it started: if the pipe
	// writer were still inherited it would fail with exit 9 instead of the
	// real outcome.
	cmd := p.PlatformVerifyCommand{
		Name: "no-fd3",
		Argv: []string{"sh", "-c", "if [ -e /dev/fd/3 ]; then exit 9; fi; exit 0"},
	}
	started := time.Now()
	res := runVerifyPrepared(t.Context(), work,
		[]string{"/usr/bin/sandbox-exec", "-p", "(version 1)", "--", "/bin/sh", "-c", "exit 0"},
		env, cmd, time.Now().Add(30*time.Second), 30*time.Second)
	elapsed := time.Since(started)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("candidate must keep its real outcome despite the retained writer: %+v", res)
	}
	if res.Cause != "" {
		t.Fatalf("passed result carries a cause: %+v", res)
	}
	if elapsed >= verifyAckWriterGrace {
		t.Fatalf("ack collection waited for the retained writer (%v >= %v)", elapsed, verifyAckWriterGrace)
	}
}

// TestPlatformVerifyRetainedWriterWithoutMarkerIsNotReplayable proves the
// conservative unknown path: a launch that exits non-zero without a marker
// while a descendant still holds the inherited writer leaves the
// acknowledgement undetermined. The outcome stays the command's own
// executed, non-replayable failure with its real exit — never a proven
// no-start, never a sandbox-apply refusal without evidence.
func TestPlatformVerifyRetainedWriterWithoutMarkerIsNotReplayable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fd 3 acknowledgement is unix-only")
	}
	origGrace := verifyAckWriterGrace
	verifyAckWriterGrace = 150 * time.Millisecond
	t.Cleanup(func() { verifyAckWriterGrace = origGrace })
	sandboxAckLauncherStub(t, `sleep 30 >&3 2>&1 & exit 5`)
	work := t.TempDir()
	_, env, _ := verifyTestEnv(t, work)
	cmd := p.PlatformVerifyCommand{Name: "held-writer", Argv: []string{"sh", "-c", "exit 0"}}
	started := time.Now()
	res := runVerifyPrepared(t.Context(), work,
		[]string{"/usr/bin/sandbox-exec", "-p", "(version 1)", "--", "/bin/sh", "-c", "exit 0"},
		env, cmd, time.Now().Add(30*time.Second), 30*time.Second)
	elapsed := time.Since(started)
	if res.Outcome != p.PlatformVerifyFailed || res.ExitCode == nil || *res.ExitCode != 5 {
		t.Fatalf("unknown acknowledgement must stay the executed failure with the real exit: %+v", res)
	}
	if res.StartedAt.IsZero() || res.EndedAt.IsZero() {
		t.Fatalf("executed failure lost its window: %+v", res)
	}
	if !strings.Contains(res.Cause, "acknowledgement stayed undetermined") ||
		strings.Contains(res.Cause, "refused to apply") || strings.Contains(res.Cause, "never started") {
		t.Fatalf("undetermined cause must not claim a refusal or a no-start: %q", res.Cause)
	}
	if elapsed >= 5*time.Second {
		t.Fatalf("ack collection exceeded its bounded grace: %v", elapsed)
	}
}

// TestPlatformVerifyCleanNoMarkerWithoutSandboxApplyIsProvenNoStart proves
// the precise refusal wording: a launch that exits non-zero with a clean
// no-marker EOF and no sandbox_apply diagnostic is still a proven no-start
// (the candidate cannot have started without the acknowledgement), but the
// cause names the proven fact instead of asserting a wrapper refusal the
// output never showed.
func TestPlatformVerifyCleanNoMarkerWithoutSandboxApplyIsProvenNoStart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fd 3 acknowledgement is unix-only")
	}
	sandboxAckLauncherStub(t, `exit 71`)
	work := t.TempDir()
	_, env, _ := verifyTestEnv(t, work)
	cmd := p.PlatformVerifyCommand{Name: "quiet-death", Argv: []string{"sh", "-c", "exit 0"}}
	res := runVerifyPrepared(t.Context(), work,
		[]string{"/usr/bin/sandbox-exec", "-p", "(version 1)", "--", "/bin/sh", "-c", "exit 0"},
		env, cmd, time.Now().Add(30*time.Second), 30*time.Second)
	if res.Outcome != p.PlatformVerifyUntested || res.ExitCode != nil ||
		!res.StartedAt.IsZero() || !res.EndedAt.IsZero() {
		t.Fatalf("clean no-marker no-start must stay untested with no window: %+v", res)
	}
	if !strings.Contains(res.Cause, "exited before the runner-owned isolation acknowledgement") ||
		strings.Contains(res.Cause, "refused to apply the filesystem isolation") {
		t.Fatalf("proven no-start cause must be precise: %q", res.Cause)
	}
}

// TestVerifyAckCollectorClassifiesReadFailure unit-tests the classification:
// a pipe read failure is recorded as uncertain, never as clean no-start
// evidence, and a writer that never closes only costs the bounded grace.
func TestVerifyAckCollectorClassifiesReadFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pipe writer dup is unix-only")
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() { _ = pw.Close() })
	ack := &verifyLaunchAcknowledger{write: pw, read: pr, done: make(chan struct{})}
	if err := pr.Close(); err != nil {
		t.Fatalf("close read end: %v", err)
	}
	ack.collect()
	if got := ack.settled(); got != verifyAckUncertain {
		t.Fatalf("read failure classified as %d, want uncertain", got)
	}

	// A writer that never closes: the collection settles as uncertain
	// within the bounded grace instead of hanging, and the drain goroutine
	// still finishes once the last writer — here a dup standing in for a
	// surviving descendant — is released.
	pr2, pw2, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = pw2.Close()
		_ = pr2.Close()
	})
	ack2 := &verifyLaunchAcknowledger{write: pw2, read: pr2, done: make(chan struct{})}
	go ack2.collect()
	origGrace := verifyAckWriterGrace
	verifyAckWriterGrace = 100 * time.Millisecond
	t.Cleanup(func() { verifyAckWriterGrace = origGrace })
	dupFd, err := syscall.Dup(int(pw2.Fd()))
	if err != nil {
		t.Fatalf("dup writer: %v", err)
	}
	dup := os.NewFile(uintptr(dupFd), "retained-writer")
	t.Cleanup(func() { _ = dup.Close() })
	started := time.Now()
	if got := ack2.settled(); got != verifyAckUncertain {
		t.Fatalf("retained writer classified as %d, want uncertain", got)
	}
	if time.Since(started) > 5*time.Second {
		t.Fatalf("grace wait exceeded its bound: %v", time.Since(started))
	}
	_ = dup.Close()
	select {
	case <-ack2.done:
	case <-time.After(5 * time.Second):
		t.Fatal("drain goroutine never finished after the writer was released")
	}
}
