//go:build darwin

package runner

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// processIdentity uses `ps -o lstart= -o stat= -p <pid>`, which prints one
// line: the lstart timestamp followed by the process state code.
func processIdentity(ctx context.Context, pid int) (procIdentity, error) {
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return procIdentity{}, err
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		return procIdentity{}, fmt.Errorf("runner: no such pid %d", pid)
	}
	i := strings.LastIndexByte(line, ' ')
	if i < 0 {
		return procIdentity{}, fmt.Errorf("runner: unexpected ps output for pid %d", pid)
	}
	lstart := strings.TrimSpace(line[:i])
	stat := strings.TrimSpace(line[i+1:])
	return procIdentity{
		alive:  true,
		zombie: strings.Contains(stat, "Z"),
		marker: "darwin/" + lstart,
	}, nil
}
