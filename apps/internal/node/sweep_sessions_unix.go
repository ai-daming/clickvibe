//go:build !windows

package node

import (
	"errors"
	"syscall"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func probeSession(pgid int, start func(int) (string, error)) (string, bool, error) {
	err := syscall.Kill(-pgid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return "", false, nil
	}
	if start == nil {
		start = p.ProcessStart
	}
	marker, err := start(pgid)
	return marker, true, err
}

// The failure-path tests inject a failed termination.
var killGroup = func(pgid int) error {
	return syscall.Kill(-pgid, syscall.SIGKILL)
}
