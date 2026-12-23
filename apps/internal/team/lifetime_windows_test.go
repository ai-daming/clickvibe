//go:build windows

package team

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestTimeoutCancelsModelProcessAndDescendants re-invokes the test binary
// itself as the tool process; the tool starts a leaf grandchild, reports both
// PIDs on stdout, and waits for the leaf. No model or shell is involved. The
// leaf exits on its own after 15s; the tool is bounded by a 15s context so a
// runaway leaf cannot keep either helper layer alive. A 3s command context must
// cancel the tool and its descendant: after Wait returns with the deadline
// exceeded, both SYNCHRONIZE handles must become signalled within 3s.
func TestTimeoutCancelsModelProcessAndDescendants(t *testing.T) {
	if os.Getenv("CV_LT_MODE") == "leaf" {
		time.Sleep(15 * time.Second)
		return
	}
	if os.Getenv("CV_LT_MODE") == "tool" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		// scrubEnv drops the tool's own CV_* markers, so the leaf cannot
		// inherit CV_LT_MODE=tool and recurse; CV_LT_MODE=leaf alone is added
		// back. The 15s context kills the leaf even if it hangs.
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		leaf := exec.CommandContext(ctx, exe, "-test.run=^TestTimeoutCancelsModelProcessAndDescendants$")
		leaf.Env = append(scrubEnv(), "CV_LT_MODE=leaf")
		leaf.Stdout = os.Stdout
		leaf.Stderr = os.Stderr
		if err := leaf.Start(); err != nil {
			cancel()
			t.Fatalf("start leaf: %v", err)
		}
		defer func() {
			if leaf.ProcessState == nil {
				cancel()
				_ = leaf.Wait()
			}
		}()
		fmt.Fprintf(os.Stdout, "%d %d\n", os.Getpid(), leaf.Process.Pid)
		_ = leaf.Wait() // the leaf exits on its own within 15s
		return
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := newCommand(ctx, []string{exe, "-test.run=^TestTimeoutCancelsModelProcessAndDescendants$"}, t.TempDir(), []string{"CV_LT_MODE=tool"})
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("cmd.StdoutPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	}()

	var line string
	scan := bufio.NewScanner(out)
	for scan.Scan() {
		if scan.Text() != "" {
			line = scan.Text()
			break
		}
	}
	if line == "" {
		t.Fatalf("tool never reported its PIDs")
	}
	var toolPID, leafPID int
	if _, err := fmt.Sscanf(line, "%d %d", &toolPID, &leafPID); err != nil {
		t.Fatalf("malformed PID line %q: %v", line, err)
	}

	toolHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(toolPID))
	if err != nil {
		t.Fatalf("open tool process %d: %v", toolPID, err)
	}
	defer windows.CloseHandle(toolHandle)
	leafHandle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(leafPID))
	if err != nil {
		t.Fatalf("open leaf process %d: %v", leafPID, err)
	}
	defer windows.CloseHandle(leafHandle)
	type procHandle struct {
		name string
		h    windows.Handle
	}
	handles := []procHandle{{"tool", toolHandle}, {"leaf", leafHandle}}
	for _, p := range handles {
		if event, err := windows.WaitForSingleObject(p.h, 0); err != nil || event != uint32(windows.WAIT_TIMEOUT) {
			t.Fatalf("%s process must still be running after report: event=%d err=%v", p.name, event, err)
		}
	}

	waitErr := cmd.Wait()
	if waitErr == nil {
		t.Fatal("cmd.Wait succeeded despite the 3s deadline; cancellation did not run")
	}
	if ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("ctx.Err() = %v, want context.DeadlineExceeded", ctx.Err())
	}
	for _, p := range handles {
		event, err := windows.WaitForSingleObject(p.h, 3000)
		if err != nil || event != uint32(windows.WAIT_OBJECT_0) {
			t.Fatalf("%s process was not terminated after cancellation: event=%d err=%v", p.name, event, err)
		}
	}
}
