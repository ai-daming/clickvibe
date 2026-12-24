//go:build windows

package intake

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/ai-daming/clickvibe/apps/internal/winbatch"
	"golang.org/x/sys/windows"
)

// startModel launches the model CLI on Windows, handing the marker lock to
// the child through one duplicated inheritable handle: the duplicate is the
// only handle passed via AdditionalInheritedHandles, so every other parent
// handle stays uninherited, and the parent's copy of the duplicate is
// released as soon as Start returns, whether it succeeded or failed. No
// detachment, process group or other process attribute is changed.
func startModel(cmd *exec.Cmd, lock *os.File) error {
	// A failed command (a poisoned Path or LookPath result) is reported
	// before any handle is duplicated.
	if err := cmd.Err; err != nil {
		return fmt.Errorf("start model: command already failed: %w", err)
	}
	// Resolve the script path without touching the caller's arguments or
	// working directory: a relative path resolves against cmd.Dir first, an
	// extension-less path gains its suffix through LookPath, and only a
	// resolved .cmd/.bat script (case-insensitive) runs through the
	// interpreter via winbatch.Configure. Every other entry keeps its
	// original launch shape. A failed resolution fails the launch here,
	// never on the ordinary execution path.
	script := cmd.Path
	if !filepath.IsAbs(script) {
		if cmd.Dir != "" {
			script = filepath.Join(cmd.Dir, script)
		}
		abs, err := filepath.Abs(script)
		if err != nil {
			return fmt.Errorf("start model: resolve the script path: %w", err)
		}
		script = abs
	}
	if filepath.Ext(script) == "" {
		resolved, err := exec.LookPath(script)
		if err != nil {
			return fmt.Errorf("start model: resolve the script path: %w", err)
		}
		script = resolved
	}
	switch strings.ToLower(filepath.Ext(script)) {
	case ".cmd", ".bat":
		if err := winbatch.Configure(cmd, script); err != nil {
			return fmt.Errorf("start model: %v", err)
		}
	}
	// A nil lock, windows.InvalidHandle (the current-process pseudo-handle),
	// or 0 would duplicate "successfully"; reject all before DuplicateHandle
	// ever runs.
	if lock == nil {
		return errors.New("start model: marker lock handle missing")
	}
	src := windows.Handle(lock.Fd())
	if src == windows.InvalidHandle || src == 0 {
		return errors.New("start model: marker lock handle already closed")
	}
	var dup windows.Handle
	// bInheritHandle=true makes the duplicate inheritable; no second
	// SetHandleInformation call is needed.
	if err := windows.DuplicateHandle(windows.CurrentProcess(), src,
		windows.CurrentProcess(), &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return fmt.Errorf("start model: duplicate marker lock handle: %w", err)
	}
	defer windows.CloseHandle(dup)
	// The marker duplicate is the only inherited handle. An existing
	// SysProcAttr keeps its settings (a configured CmdLine is never
	// cleared); the struct itself is created only when absent.
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.AdditionalInheritedHandles = []syscall.Handle{syscall.Handle(dup)}
	if err := cmd.Start(); err != nil {
		return err
	}
	// Keep the explicit lock alive until Start finishes copying the
	// duplicate into the child.
	runtime.KeepAlive(lock)
	return nil
}
