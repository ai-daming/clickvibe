//go:build windows

package winproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// treeHelperEnv marks the test binary when it runs as the tree-scenario
// helper under its own -test.run invocation. It is separate from
// helperEnv so each test file drives its own helpers only.
const treeHelperEnv = "GO_WINPROC_TREE_HELPER"

// Every helper must self-terminate on a bounded lifetime, even if every
// kill path in the tests fails, so the run never leaves processes behind.
const (
	treeToolLifetime  = 30 * time.Second
	treeIdleLifetime  = 90 * time.Second
	treeOwnerLifetime = 20 * time.Second
	treePIDWait       = 5 * time.Second
	treeExitWait      = 10 * time.Second
	treeCancelTimeout = 3 * time.Second
)

// TestTreeHelperProcess implements the helper modes used by the tree
// tests: tool (spawns a leaf), leaf, idle (unrelated control command)
// and owner (holds a CommandContext tool command).
func TestTreeHelperProcess(t *testing.T) {
	if os.Getenv(treeHelperEnv) != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	if len(args) == 0 {
		os.Exit(77)
	}
	switch args[0] {
	case "tool":
		if len(args) != 2 {
			os.Exit(77)
		}
		treeRunTool(args[1])
		os.Exit(0)
	case "leaf":
		time.Sleep(treeToolLifetime)
		os.Exit(0)
	case "idle":
		// Independent control command: unrelated to every launcher job
		// and must still be alive after each scenario terminates.
		time.Sleep(treeIdleLifetime)
		os.Exit(0)
	case "owner":
		if len(args) != 2 {
			os.Exit(77)
		}
		treeRunOwner(args[1])
		os.Exit(0)
	}
	os.Exit(77)
}

// treeRunTool starts a leaf descendant, then publishes the launcher,
// tool and leaf pids in one atomic record file.
func treeRunTool(pidFile string) {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(76)
	}
	leaf := exec.Command(exe, "-test.run=^TestTreeHelperProcess$", "--", "leaf") //nolint:gosec // test helper
	leaf.Env = os.Environ()
	if err := leaf.Start(); err != nil {
		os.Exit(76)
	}
	record := fmt.Sprintf("%d %d %d\n", os.Getppid(), os.Getpid(), leaf.Process.Pid)
	tmp := pidFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(record), 0o600); err != nil {
		leaf.Process.Kill()
		leaf.Wait()
		os.Exit(76)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		leaf.Process.Kill()
		leaf.Wait()
		os.Exit(76)
	}
	time.Sleep(treeToolLifetime)
	leaf.Process.Kill()
	leaf.Wait()
}

// treeRunOwner holds a real CommandContext tool command and waits for
// it, exactly like an ordinary caller of this package.
func treeRunOwner(pidFile string) {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(76)
	}
	ctx, stop := context.WithTimeout(context.Background(), treeOwnerLifetime)
	defer stop()
	cmd := CommandContext(ctx, exe, "-test.run=^TestTreeHelperProcess$", "--", "tool", pidFile)
	if cmd.Err != nil {
		os.Exit(76)
	}
	if err := cmd.Start(); err != nil {
		os.Exit(76)
	}
	// Publish the real launcher pid so the parent test can bind its own
	// independent handle to exactly the process this owner started.
	fmt.Fprintln(os.Stdout, cmd.Process.Pid)
	if err := cmd.Wait(); err != nil {
		os.Exit(79)
	}
	os.Exit(cmd.ProcessState.ExitCode())
}

// treePIDs reads the launcher, tool and leaf pids from the record file.
func treePIDs(t *testing.T, path string) (launcher, tool, leaf int) {
	t.Helper()
	deadline := time.Now().Add(treePIDWait)
	var err error
	for {
		var data []byte
		data, err = os.ReadFile(path)
		if err == nil {
			if _, err := fmt.Sscanf(string(data), "%d %d %d", &launcher, &tool, &leaf); err != nil {
				t.Fatalf("parse pid record %q: %v", data, err)
			}
			return launcher, tool, leaf
		}
		if time.Now().After(deadline) {
			t.Fatalf("pid file %s never appeared: %v", filepath.Base(path), err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// treeOpen opens an independent synchronization handle for pid and fails
// if the process is already gone.
func treeOpen(t *testing.T, pid int) windows.Handle {
	t.Helper()
	h, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		t.Fatalf("open process %d: %v", pid, err)
	}
	return h
}

func treeRequireAlive(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("%s was not live before termination (state %d): %v", what, state, err)
	}
}

// treeAwaitExit blocks until h is signaled or the bounded wait elapses.
func treeAwaitExit(t *testing.T, h windows.Handle, what string) {
	t.Helper()
	state, err := windows.WaitForSingleObject(h, uint32(treeExitWait.Milliseconds()))
	if err != nil || state != uint32(windows.WAIT_OBJECT_0) {
		t.Fatalf("%s did not exit within %s (state %d): %v", what, treeExitWait, state, err)
	}
}

func treeExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// treeStartOwner starts the owner helper holding a real CommandContext
// tool command. The owner reports the launcher pid it actually started
// over its stdout pipe so the test can open an independent handle on
// exactly that process instead of guessing.
func treeStartOwner(t *testing.T, pidFile string) (*exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command(treeExe(t),
		"-test.run=^TestTreeHelperProcess$", "--", "owner", pidFile) //nolint:gosec // test helper
	cmd.Env = append(os.Environ(), treeHelperEnv+"=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("owner stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start owner helper: %v", err)
	}
	t.Cleanup(func() {
		stdout.Close()
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
		}
		cmd.Wait()
	})
	var launcherPID int
	if _, err := fmt.Fscan(stdout, &launcherPID); err != nil {
		t.Fatalf("read launcher pid from owner: %v", err)
	}
	return cmd, launcherPID
}

// treeStartControl starts an unrelated control command through its own
// launcher job and returns an independent handle on its pid. The control
// must never be killed by any other scenario's job.
func treeStartControl(t *testing.T) windows.Handle {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), treeIdleLifetime)
	cmd := CommandContext(ctx, treeExe(t), "-test.run=^TestTreeHelperProcess$", "--", "idle")
	if cmd.Err != nil {
		stop()
		t.Fatalf("control command: %v", cmd.Err)
	}
	cmd.Env = append(os.Environ(), treeHelperEnv+"=1")
	if err := cmd.Start(); err != nil {
		stop()
		t.Fatalf("start control: %v", err)
	}
	h := treeOpen(t, cmd.Process.Pid)
	treeRequireAlive(t, h, "control command")
	t.Cleanup(func() {
		stop()
		cmd.Wait()
		windows.CloseHandle(h)
	})
	return h
}

// treeOpenTree opens independent handles for the launcher, tool and leaf
// pids and verifies each is alive before the scenario terminates.
func treeOpenTree(t *testing.T, pidFile string, launcherPID int) (launcher, tool, leaf windows.Handle) {
	t.Helper()
	gotLauncher, gotTool, gotLeaf := treePIDs(t, pidFile)
	if gotLauncher != launcherPID {
		t.Fatalf("launcher pid %d, want %d", gotLauncher, launcherPID)
	}
	launcher = treeOpen(t, gotLauncher)
	tool = treeOpen(t, gotTool)
	leaf = treeOpen(t, gotLeaf)
	treeRequireAlive(t, launcher, "launcher")
	treeRequireAlive(t, tool, "tool")
	treeRequireAlive(t, leaf, "leaf")
	return launcher, tool, leaf
}

func treeCloseHandles(handles ...windows.Handle) {
	for _, h := range handles {
		windows.CloseHandle(h)
	}
}

// TestTreeTermination covers the cancel and timeout paths: the test
// process owns a CommandContext tool command whose tree is launcher ->
// tool -> leaf, and cancellation must tear down the whole tree while an
// unrelated control command in another job survives.
func TestTreeTermination(t *testing.T) {
	control := treeStartControl(t)

	for _, scenario := range []string{"cancel", "timeout"} {
		t.Run(scenario, func(t *testing.T) {
			var ctx context.Context
			var stop context.CancelFunc
			if scenario == "cancel" {
				ctx, stop = context.WithCancel(context.Background())
			} else {
				ctx, stop = context.WithTimeout(context.Background(), treeCancelTimeout)
			}
			defer stop()

			pidFile := filepath.Join(t.TempDir(), "pids")
			cmd := CommandContext(ctx, treeExe(t),
				"-test.run=^TestTreeHelperProcess$", "--", "tool", pidFile)
			if cmd.Err != nil {
				t.Fatalf("command: %v", cmd.Err)
			}
			cmd.Env = append(os.Environ(), treeHelperEnv+"=1")
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}

			launcher, tool, leaf := treeOpenTree(t, pidFile, cmd.Process.Pid)
			t.Cleanup(func() {
				treeCloseHandles(launcher, tool, leaf)
				cmd.Wait()
			})

			if scenario == "cancel" {
				stop()
			}
			// timeout: really wait for the 3s deadline to fire.

			waitErr := cmd.Wait()
			if waitErr == nil {
				t.Fatalf("Wait returned nil after %s", scenario)
			}
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("Wait error %v, want *exec.ExitError", waitErr)
			}
			wantCtxErr := context.Canceled
			wantCode := int(windows.ERROR_CANCELLED)
			if scenario == "timeout" {
				wantCtxErr = context.DeadlineExceeded
				wantCode = int(windows.ERROR_TIMEOUT)
			}
			if !errors.Is(ctx.Err(), wantCtxErr) {
				t.Fatalf("ctx.Err() = %v, want %v", ctx.Err(), wantCtxErr)
			}
			if code := exitErr.ExitCode(); code != wantCode {
				t.Fatalf("exit code %d, want %d", code, wantCode)
			}

			// The whole tree must really be gone, proven on independent
			// OS handles, while the unrelated control command survives.
			treeAwaitExit(t, launcher, "launcher after "+scenario)
			treeAwaitExit(t, tool, "tool after "+scenario)
			treeAwaitExit(t, leaf, "leaf after "+scenario)
			treeRequireAlive(t, control, "unrelated control command")
		})
	}
}

// TestTreeParentKill covers the owner death path: a separate owner
// process holds the CommandContext command; only the owner is killed and
// the launcher must exit with exitParentLost, taking the tree with it.
func TestTreeParentKill(t *testing.T) {
	control := treeStartControl(t)

	pidFile := filepath.Join(t.TempDir(), "pids")
	owner, launcherPID := treeStartOwner(t, pidFile)

	launcher, tool, leaf := treeOpenTree(t, pidFile, launcherPID)
	t.Cleanup(func() { treeCloseHandles(launcher, tool, leaf) })

	// Kill only the owner holding the command, never the launcher.
	if err := owner.Process.Kill(); err != nil {
		t.Fatalf("owner Process.Kill: %v", err)
	}
	if err := owner.Wait(); err == nil {
		t.Fatal("owner Wait returned nil after owner was killed")
	}

	treeAwaitExit(t, launcher, "launcher after parent-kill")
	treeAwaitExit(t, tool, "tool after parent-kill")
	treeAwaitExit(t, leaf, "leaf after parent-kill")
	var code uint32
	if err := windows.GetExitCodeProcess(launcher, &code); err != nil {
		t.Fatalf("launcher GetExitCodeProcess: %v", err)
	}
	if code != exitParentLost {
		t.Fatalf("launcher exit code %d, want exitParentLost (%d)", code, exitParentLost)
	}
	treeRequireAlive(t, control, "unrelated control command")
}

// TestTreeLaunchFakeParent verifies that a launcher started with a parent
// creation time that does not match the recorded parent refuses to run
// the tool: the setup stage fails and no tool process is ever launched.
func TestTreeLaunchFakeParent(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pids")
	ctx, stop := context.WithTimeout(context.Background(), treeOwnerLifetime)
	defer stop()
	cmd := CommandContext(ctx, treeExe(t),
		"-test.run=^TestTreeHelperProcess$", "--", "tool", pidFile)
	if cmd.Err != nil {
		t.Fatalf("command: %v", cmd.Err)
	}
	cmd.Env = append(os.Environ(), treeHelperEnv+"=1")
	// Forge the recorded parent creation time; the real pid stays.
	cmd.Args[2] = "1"
	stderr := &bytes.Buffer{}
	cmd.Stderr = stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Run error: %v, want *exec.ExitError", err)
	}
	if code := exitErr.ExitCode(); code != exitSetupFailed {
		t.Fatalf("exit code %d, want exitSetupFailed (%d)", code, exitSetupFailed)
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Fatalf("tool was launched despite a forged parent creation time: %v", err)
	}
	if out := stderr.String(); len(out) == 0 {
		t.Fatal("launcher printed no setup-failure diagnostic")
	}
}
