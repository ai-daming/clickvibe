//go:build linux || darwin

package sysproc

import (
	"errors"
	"fmt"
	"syscall"
)

// ProcessGroup returns the process group id of pid. A definitely
// absent target is reported as an error wrapping ErrProcessAbsent.
func ProcessGroup(pid int) (int, error) {
	if pid <= 0 {
		return 0, fmt.Errorf("sysproc: invalid pid %d", pid)
	}
	group, err := syscall.Getpgid(pid)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return 0, fmt.Errorf("sysproc: process group of pid %d: %w", pid, ErrProcessAbsent)
		}
		return 0, fmt.Errorf("sysproc: process group of pid %d: %w", pid, err)
	}
	return group, nil
}

// Signal sends signal to a single process. A definitely absent target
// is reported as an error wrapping ErrProcessAbsent.
func Signal(pid int, signal syscall.Signal) error {
	if pid <= 0 {
		return fmt.Errorf("sysproc: invalid pid %d", pid)
	}
	if err := syscall.Kill(pid, signal); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("sysproc: signal pid %d: %w", pid, ErrProcessAbsent)
		}
		return fmt.Errorf("sysproc: signal pid %d: %w", pid, err)
	}
	return nil
}

// SignalGroup sends signal to every process in the group identified by
// the positive group id pgid (kill(-pgid)). pgid must be positive; a
// definitely absent group is reported as an error wrapping
// ErrProcessAbsent.
func SignalGroup(pgid int, signal syscall.Signal) error {
	if pgid <= 0 {
		return fmt.Errorf("sysproc: invalid process group %d", pgid)
	}
	if err := syscall.Kill(-pgid, signal); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("sysproc: signal process group -%d: %w", pgid, ErrProcessAbsent)
		}
		return fmt.Errorf("sysproc: signal process group -%d: %w", pgid, err)
	}
	return nil
}
