//go:build unix

package node

// Platform-verify runner-side failure-path tests that exercise real process
// semantics (#828): an interrupted Runner leaves no receipt so the Server
// returns the request to pending and the next attempt runs fresh, and a
// command bound kills the whole process subtree it started.

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	runs := filepath.Join(t.TempDir(), "runs")
	stalled := []string{"sh", "-c", "printf x >> " + runs + "; sleep 30"}
	quick := []string{"sh", "-c", "printf x >> " + runs}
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

	cfg := Config{Runtime: filepath.Join(t.TempDir(), "runtime")}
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
	ran, err := os.ReadFile(runs)
	if err != nil {
		t.Fatalf("read run marker: %v", err)
	}
	// One run from the interrupted attempt, one fresh run: the marker proves
	// the command genuinely executed twice, once per attempt.
	if len(ran) != 2 {
		t.Fatalf("command executions: %q, want exactly one per attempt", ran)
	}
}

// TestPlatformVerifyCommandBoundKillsProcessTree proves the command bound
// ends a wedged command together with the subtree it spawned, and the result
// reports the kill as a failure with a bounded cause — never untested.
func TestPlatformVerifyCommandBoundKillsProcessTree(t *testing.T) {
	t.Helper()
	useTeamSandboxStandin(t)
	work := t.TempDir()
	res := runVerifyCommand(t.Context(), work, p.PlatformVerifyCommand{
		Name: "stall",
		Argv: []string{"sh", "-c", "echo $$ > leader.pid; sleep 30 & echo $! > child.pid; wait"},
	}, 400*time.Millisecond)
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
	leader, err := strconv.Atoi(strings.TrimSpace(mustRead(t, filepath.Join(work, "leader.pid"))))
	if err != nil {
		t.Fatalf("leader pid: %v", err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(mustRead(t, filepath.Join(work, "child.pid"))))
	if err != nil {
		t.Fatalf("child pid: %v", err)
	}
	if !processGone(leader) || !processGone(child) {
		t.Fatalf("bound left a live process: leader %d gone=%v, child %d gone=%v",
			leader, processGone(leader), child, processGone(child))
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// processGone waits briefly for a killed process to disappear; the group
// kill races with the reaping of orphaned children.
func processGone(pid int) bool {
	for i := 0; i < 200; i++ {
		if err := syscall.Kill(pid, 0); err != nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
