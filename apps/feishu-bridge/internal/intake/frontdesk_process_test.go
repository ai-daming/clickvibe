package intake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const frontDeskTestAction = `{"intent":"approve_merge","reply":"ok"}`

func TestRunFrontDeskStopsWithInheritedPipes(t *testing.T) {
	const budget = 200 * time.Millisecond
	for _, want := range []error{context.DeadlineExceeded, context.Canceled} {
		t.Run(want.Error(), func(t *testing.T) {
			p, childPID := frontDeskWithPipeHolder(t, "wait")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := budget
			if want == context.Canceled {
				timeout = time.Second
				timer := time.AfterFunc(budget, cancel)
				defer timer.Stop()
			}

			start := time.Now()
			// The fake Pi also leaves stdin unread, so a pipe-backed
			// prompt write must be interruptible.
			out, err := p.RunFrontDesk(ctx, strings.Repeat("x", maxPromptBytes), timeout)
			elapsed := time.Since(start)
			assertFrontDeskChildStopped(t, childPID)
			if !errors.Is(err, want) || out != nil {
				t.Fatalf("out = %q, err = %v; want no output and %v", out, err, want)
			}
			if want == context.DeadlineExceeded && !strings.Contains(err.Error(), "timeout after 200ms") {
				t.Fatalf("deadline diagnostic lost the budget: %v", err)
			}
			if strings.Contains(err.Error(), "sk-frontdesk-secret") {
				t.Fatalf("context error leaked subprocess stderr: %v", err)
			}
			if elapsed < 175*time.Millisecond || elapsed > 350*time.Millisecond {
				t.Fatalf("200ms cancellation returned after %v", elapsed)
			}
			t.Logf("200ms budget, returned after %v", elapsed)
		})
	}
}

func TestRunFrontDeskDrainsOutputAfterLeaderExits(t *testing.T) {
	p, childPID := frontDeskWithPipeHolder(t, "exit 0")
	start := time.Now()
	out, err := p.RunFrontDesk(t.Context(), "p", time.Second)
	elapsed := time.Since(start)
	assertFrontDeskChildStopped(t, childPID)
	if err != nil || string(out) != frontDeskTestAction {
		t.Fatalf("out = %q, err = %v; want complete output from the leader", out, err)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("descendant pipe delayed successful exit by %v", elapsed)
	}
}

func TestRunFrontDeskRejectsTruncatedStderr(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "fakepi")
	script := "#!/bin/sh\nprintf '%s' \"$ZAI_API_KEY\" >&2\nhead -c 17000 /dev/zero >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	p := NewPiAgent(PiOptions{PassEnv: FrontDeskPassEnv})
	p.bin = bin
	out, err := p.RunFrontDesk(t.Context(), "p", time.Second)
	if out != nil || err == nil || err.Error() != "pi: stderr exceeded bound" {
		t.Fatalf("out = %q, err = %v; want bounded diagnostic without captured stderr", out, err)
	}
}

func TestRunFrontDeskRedactsStartFailure(t *testing.T) {
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	p := NewPiAgent(PiOptions{PassEnv: FrontDeskPassEnv})
	p.bin = filepath.Join(t.TempDir(), "sk-frontdesk-secret")
	out, err := p.RunFrontDesk(t.Context(), "p", time.Second)
	if out != nil || err == nil || !strings.Contains(err.Error(), "no such file or directory") ||
		strings.Contains(err.Error(), "sk-frontdesk-secret") {
		t.Fatalf("out = %q, err = %v; want redacted process start diagnostic", out, err)
	}
}

func frontDeskWithPipeHolder(t *testing.T, finish string) (*PiAgent, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	pidFile := filepath.Join(dir, "child.pid")
	// The child inherits both output pipes, while the leader already has a
	// valid action available. The sleep has a finite lifetime even if the
	// implementation under test fails to clean it up.
	script := fmt.Sprintf(`#!/bin/sh
sleep 10 &
printf '%%s\n' "$!" > %q
printf '%%s' '%s'
printf '%%s\n' 'sk-frontdesk-secret' >&2
%s
`, pidFile, frontDeskTestAction, finish)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(pidFile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 && frontDeskChildRunning(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	p := NewPiAgent(PiOptions{PassEnv: FrontDeskPassEnv})
	p.bin = bin
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	return p, pidFile
}

func assertFrontDeskChildStopped(t *testing.T, pidFile string) {
	t.Helper()
	pid, err := strconv.Atoi(strings.TrimSpace(string(mustRead(t, pidFile))))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid pipe-holder PID: %d (%v)", pid, err)
	}
	deadline := time.Now().Add(time.Second)
	for frontDeskChildRunning(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("descendant %d still running after FrontDesk returned", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func frontDeskChildRunning(pid int) bool {
	if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
		return false
	}
	// A killed descendant can remain a zombie until its adoptive parent
	// reaps it, but has already released every pipe descriptor.
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err != nil || !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}
