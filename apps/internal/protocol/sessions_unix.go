//go:build !windows

package protocol

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ProcessStart renders the one start marker both sides compare: the ps
// lstart string, stable for a process's whole life on macOS and Linux and
// rendered identically by the same host. An error means the process is
// gone or unreadable; the caller then leaves the group alone.
func ProcessStart(pid int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
