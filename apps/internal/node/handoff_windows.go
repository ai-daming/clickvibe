//go:build windows

package node

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"syscall"

	"golang.org/x/sys/windows"
)

// teamLockHandleEnv names the inherited slot-lock handle in the team
// child's environment; it is Windows' replacement for Unix descriptor 3.
const teamLockHandleEnv = "CV_TEAM_LOCK_HANDLE"

// startTeamProcess hands the slot lock to the team child through one
// duplicated inheritable handle: the duplicate is the only handle passed
// via AdditionalInheritedHandles, so runner.lock and every other parent
// handle stay uninherited, and the parent's copy of the duplicate is
// released as soon as Start returns, whether it succeeded or failed.
func startTeamProcess(cmd *exec.Cmd, lock *os.File) error {
	// A nil lock, windows.InvalidHandle (^uintptr(0), the current-process
	// pseudo-handle), or 0 would duplicate "successfully"; reject all
	// before DuplicateHandle ever runs.
	if lock == nil {
		return errors.New("start team process: slot lock handle missing")
	}
	src := windows.Handle(lock.Fd())
	if src == windows.InvalidHandle || src == 0 {
		return errors.New("start team process: slot lock handle already closed")
	}
	var dup windows.Handle
	// bInheritHandle=true makes the duplicate inheritable; no second
	// SetHandleInformation call is needed.
	if err := windows.DuplicateHandle(windows.CurrentProcess(), src,
		windows.CurrentProcess(), &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return fmt.Errorf("start team process: duplicate slot lock handle: %w", err)
	}
	defer windows.CloseHandle(dup)
	cmd.Env = append(cmd.Environ(), teamLockHandleEnv+"="+strconv.FormatUint(uint64(dup), 10))
	cmd.SysProcAttr = &syscall.SysProcAttr{
		AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(dup)},
		CreationFlags:              windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Keep the explicit lock alive until Start finishes copying the
	// duplicate into the child.
	runtime.KeepAlive(lock)
	return nil
}

// inheritedTeamLock takes the handle named in the environment, clears the
// variable at once, strips the inherit flag so descendant processes never
// receive it again, and releases the raw handle on any failure before
// os.NewFile takes ownership. A missing or malformed value is rejected
// without echoing the raw environment content.
func inheritedTeamLock() (*os.File, error) {
	raw := os.Getenv(teamLockHandleEnv)
	os.Unsetenv(teamLockHandleEnv)
	if raw == "" {
		return nil, errors.New("team lock handle missing from environment")
	}
	n, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || n == 0 {
		return nil, errors.New("team lock handle is not a valid handle value")
	}
	h := windows.Handle(n)
	if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, 0); err != nil {
		windows.CloseHandle(h)
		return nil, fmt.Errorf("team lock handle: %w", err)
	}
	return os.NewFile(uintptr(h), "team"), nil
}
