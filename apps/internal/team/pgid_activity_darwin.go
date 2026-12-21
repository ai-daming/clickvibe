//go:build darwin

package team

import (
	"context"
	"os/exec"
	"time"
)

func sampleProcessTree(rootPID int) (map[int]time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ax", "-o", "pid=,ppid=,pgid=,time=").Output()
	if err != nil {
		return nil, err
	}
	return selectProcessTree(parsePSOutput(out), rootPID), nil
}
