//go:build windows

// Package winproc launches external tools on Windows inside a
// KILL_ON_JOB_CLOSE job owned by a short-lived relaunch of the calling
// process, so that cancellation kills the whole tool process tree even
// when the tool spawns children of its own.
package winproc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// launcherArgv0 marks a process as the per-command launcher. It contains
// ':' and can never collide with a real executable file name on Windows.
const launcherArgv0 = ":cv-winproc-launcher:"

// Non-tool exit codes. The launcher never exits 0 except after the tool
// exited 0 itself, and never 1 so Git never reads it as a plain "no".
const (
	exitParentLost  = 75
	exitSetupFailed = 76
)

func init() {
	if len(os.Args) < 2 || os.Args[0] != launcherArgv0 {
		return
	}
	os.Exit(launch(os.Args[1:]))
}

// CommandContext returns a Cmd that runs name through the per-command
// launcher described in the package comment. Path resolution and the
// resulting Err behave exactly like exec.CommandContext. The caller
// fully controls Dir, Env, WaitDelay, stdio and StdinPipe on the
// returned Cmd; Dir and Env reach the tool through process inheritance,
// and stdio reaches it through the launcher's inherited OS handles.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	if cmd.Err != nil {
		return cmd
	}

	toolPath := cmd.Path
	creation, err := processCreationTime(windows.CurrentProcess())
	if err != nil {
		cmd.Err = fmt.Errorf("winproc: query own creation time: %w", err)
		return cmd
	}
	exe, err := os.Executable()
	if err != nil {
		cmd.Err = fmt.Errorf("winproc: resolve own executable: %w", err)
		return cmd
	}

	// The tool arguments are forwarded as plain native strings. This
	// avoids the JSON/base64 envelope overhead but does not guarantee the
	// Windows command line stays below the 32767 UTF-16 unit limit.
	cmd.Path = exe
	cmd.Args = []string{
		launcherArgv0,
		strconv.FormatUint(uint64(os.Getpid()), 10),
		strconv.FormatUint(creation, 10),
		toolPath,
	}
	cmd.Args = append(cmd.Args, args...)
	cmd.Cancel = func() error {
		code := uint32(windows.ERROR_CANCELLED)
		if ctx.Err() == context.DeadlineExceeded {
			code = uint32(windows.ERROR_TIMEOUT)
		}
		var terminateErr error
		handleErr := cmd.Process.WithHandle(func(h uintptr) {
			terminateErr = windows.TerminateProcess(windows.Handle(h), code)
		})
		if handleErr != nil {
			return handleErr
		}
		return terminateErr
	}
	return cmd
}

// processCreationTime returns the creation time of the process behind h
// as a single FILETIME integer. It reports the error instead of
// swallowing it, so a failed query can never pass as time zero.
func processCreationTime(h windows.Handle) (uint64, error) {
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return 0, err
	}
	return uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime), nil
}

// launch runs inside the relaunched process. It pins itself to the exact
// parent instance, joins a private kill-on-close job, and then runs the
// tool with the launcher's own stdio and real exit code.
func launch(argv []string) int {
	if len(argv) < 3 {
		failStage("parse launch arguments", errors.New("not enough arguments"))
		return exitSetupFailed
	}
	parentPID, err := strconv.ParseUint(argv[0], 10, 32)
	if err != nil {
		fmt.Fprintln(os.Stderr, "winproc launcher: parse launch arguments: invalid parent pid")
		return exitSetupFailed
	}
	parentCreation, err := strconv.ParseUint(argv[1], 10, 64)
	if err != nil {
		fmt.Fprintln(os.Stderr, "winproc launcher: parse launch arguments: invalid parent creation time")
		return exitSetupFailed
	}
	toolPath := argv[2]
	toolArgs := argv[3:]

	parent, err := windows.OpenProcess(
		windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(parentPID))
	if err != nil {
		failStage("open parent process", err)
		return exitSetupFailed
	}

	// A recycled PID must never be trusted: verify the creation time
	// recorded by the parent matches this handle.
	got, err := processCreationTime(parent)
	if err != nil {
		failStage("query parent creation time", err)
		return exitSetupFailed
	}
	if got != parentCreation {
		fmt.Fprintln(os.Stderr, "winproc launcher: parent creation time mismatch")
		return exitSetupFailed
	}

	// Confirm the parent is still alive, then watch for its exit for the
	// rest of the launcher's life.
	if state, err := windows.WaitForSingleObject(parent, 0); err != nil || state != uint32(windows.WAIT_TIMEOUT) {
		fmt.Fprintf(os.Stderr, "winproc launcher: parent not alive (state %d): %v\n", state, err)
		return exitSetupFailed
	}
	go func() {
		windows.WaitForSingleObject(parent, windows.INFINITE)
		os.Exit(exitParentLost)
	}()

	// The default job object is private to this launcher. Canceling the
	// command terminates the launcher directly; when it exits, the last
	// job handle closes and kill-on-job-close makes the whole tool
	// process tree exit with it.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		failStage("create job object", err)
		return exitSetupFailed
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		failStage("configure job object", err)
		return exitSetupFailed
	}
	if err := windows.AssignProcessToJobObject(job, windows.CurrentProcess()); err != nil {
		failStage("join job object", err)
		return exitSetupFailed
	}

	tool := exec.Command(toolPath, toolArgs...) //nolint:gosec // resolved and authorized by the parent
	tool.Stdin = os.Stdin
	tool.Stdout = os.Stdout
	tool.Stderr = os.Stderr
	if err := tool.Start(); err != nil {
		failStage("start tool", sanitizeCause(err))
		return exitSetupFailed
	}
	err = tool.Wait()
	if tool.ProcessState != nil {
		return tool.ProcessState.ExitCode()
	}
	failStage("wait for tool", err)
	return exitSetupFailed
}

// failStage prints a diagnostic that names the stage and its cause
// without ever echoing tool arguments or paths from the launch spec.
// An empty cause keeps the message static.
func failStage(stage string, cause error) {
	if cause != nil {
		fmt.Fprintf(os.Stderr, "winproc launcher: %s: %v\n", stage, cause)
		return
	}
	fmt.Fprintf(os.Stderr, "winproc launcher: %s\n", stage)
}

// sanitizeCause strips file names and tool paths from an error and keeps
// only the underlying cause, so launcher diagnostics never leak the
// launch spec contents.
func sanitizeCause(err error) error {
	var execErr *exec.Error
	if errors.As(err, &execErr) {
		return execErr.Err
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	return err
}
