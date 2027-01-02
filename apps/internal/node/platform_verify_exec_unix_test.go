//go:build unix

package node

// Platform-verify runner-side failure-path tests that exercise real process
// semantics (#828): an interrupted Runner leaves no receipt so the Server
// returns the request to pending and the next attempt runs fresh, and a
// command bound kills the whole process subtree it started.

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestPlatformVerifyInterruptionLeavesNoReceipt kills the attempt's context
// mid-command. The interrupted attempt must not post any receipt — the lease
// expires on the Server and the request returns to pending — and the second
// attempt executes fresh in its own workspace and posts exactly one receipt
// for that attempt.
func TestPlatformVerifyInterruptionLeavesNoReceipt(t *testing.T) {
	t.Helper()
	useTeamSandboxStandin(t)
	f, req := newVerifyFixture(t, "issue-4")
	// The command writes its progress marker inside its own attempt
	// workspace (cfg.Runtime/.../<request>-1/work): the write boundary
	// grants only that workspace, so an out-of-workspace marker would never
	// be written on an enforcing host.
	runtime := filepath.Join(t.TempDir(), "runtime")
	attempt1Work := filepath.Join(runtime, verifyDirName, req.RequestID+"-1", "work")
	runs := filepath.Join(attempt1Work, "runs")
	stalled := []string{"sh", "-c", "printf x >> runs; sleep 30"}
	quick := []string{"sh", "-c", "printf x >> runs"}
	req.Commands = []p.PlatformVerifyCommand{{Name: "count", Argv: stalled}}
	f.mu.Lock()
	f.claimAck = func() (int, any) {
		attempt := f.claims
		if attempt == 1 {
			req.Commands = []p.PlatformVerifyCommand{{Name: "count", Argv: stalled}}
		} else {
			req.Commands = []p.PlatformVerifyCommand{{Name: "count", Argv: quick}}
		}
		return http.StatusOK, f.claimResponse(t, req, attempt)
	}
	f.mu.Unlock()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	watched, stop := make(chan struct{}), make(chan struct{})
	defer close(stop)
	go func() {
		defer close(watched)
		for {
			if b, err := os.ReadFile(runs); err == nil && len(b) >= 1 {
				cancel()
				return
			}
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()

	cfg := Config{Runtime: runtime}
	claim := mustClaim(t, f, req)
	_, err := f.client.runPlatformVerify(ctx, cfg, claim)
	if err == nil {
		t.Fatal("interrupted attempt: want a posting failure, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("interrupted attempt error: %v, want context.Canceled", err)
	}
	<-watched
	f.mu.Lock()
	if len(f.receipts) != 0 {
		f.mu.Unlock()
		t.Fatalf("interrupted attempt posted receipts: %+v", f.receipts)
	}
	f.mu.Unlock()

	// The restarted Runner claims the same request again; the Server hands
	// it a fresh attempt, and the command runs once more in a fresh
	// workspace instead of replaying the interrupted attempt's result.
	claim2 := mustClaim(t, f, req)
	if claim2.Attempt != 2 {
		t.Fatalf("second claim attempt: %d, want 2", claim2.Attempt)
	}
	if _, err := f.client.runPlatformVerify(t.Context(), cfg, claim2); err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.receipts) != 1 || f.receipts[0].Attempt != 2 || f.receipts[0].Outcome != p.PlatformVerifyPassed {
		t.Fatalf("second attempt receipts: %+v", f.receipts)
	}
	// The receipt answers attempt 2 with the fresh attempt's own command
	// (its receipt records the argv): the interrupted attempt's workspace
	// is gone, and no result was replayed from attempt 1.
	got := f.receipts[0].Commands[0]
	if got.Outcome != p.PlatformVerifyPassed || strings.Join(got.Argv, " ") != strings.Join(quick, " ") {
		t.Fatalf("fresh attempt command result: %+v, want the attempt-2 quick command passed", got)
	}
}

// TestPlatformVerifyCommandBoundKillsProcessTree proves the command bound
// ends a wedged command together with the subtree it spawned, and the result
// reports the kill as a failure with a bounded cause — never untested.
func TestPlatformVerifyCommandBoundKillsProcessTree(t *testing.T) {
	t.Helper()
	useTeamSandboxStandin(t)
	// The already prepared execution helper is driven with an explicit
	// deadline: runVerifyPrepared starts the clock at the actual launch, so
	// the measured window is the bound governing the kill, independent of
	// preparation time.
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	argv := []string{"sh", "-c", `sh -c "sleep 30 #828-tree-probe" & wait`}
	exe0, lookupErr := lookupVerifyExecutable(argv[0], work, toolPath)
	if lookupErr != nil {
		t.Fatalf("tool lookup sh: %v", lookupErr)
	}
	argv[0] = exe0
	boxed, err := verifySandboxArgv(t.Context(), argv, work, []string{scratch}, toolPath, nil)
	if err != nil {
		t.Fatalf("filesystem isolation unavailable: %v", err)
	}
	bound := 400 * time.Millisecond
	res := runVerifyPrepared(t.Context(), work, boxed, env, p.PlatformVerifyCommand{
		Name: "stall",
		// The marker in the argv makes the child identifiable from outside
		// any pid namespace the sandbox creates: a namespaced pid written to
		// child.pid cannot be checked against the host namespace, but a
		// unique command line can be polled with pgrep on both Linux and
		// macOS.
		Argv: argv,
	}, time.Now().Add(bound), bound)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("outcome: %s, want failed", res.Outcome)
	}
	if res.ExitCode == nil {
		t.Fatal("killed command has no exit code")
	}
	if !strings.Contains(res.Cause, "killed after the ") {
		t.Fatalf("cause: %q", res.Cause)
	}
	if d := res.EndedAt.Sub(res.StartedAt); d < 300*time.Millisecond {
		t.Fatalf("command window %s: the bound never governed the kill", d)
	}
	if !processGone("828-tree-probe") {
		t.Fatalf("bound left a live process: a 'sleep 30 828-tree-probe' subprocess survived the kill")
	}
}

// processGone waits briefly for every process carrying the marker on its
// command line to disappear; the group kill races with the reaping of
// orphaned children. The marker is unique to this test, so pgrep -f cannot
// match an unrelated process.
func processGone(marker string) bool {
	for i := 0; i < 200; i++ {
		out, err := exec.Command("pgrep", "-f", marker).Output()
		if err != nil || len(bytes.TrimSpace(out)) == 0 {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
