package node

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type memoryPool struct {
	unit           string
	high, max, low uint64
}

func (c Config) teamPool() memoryPool {
	size := uint64(c.MemoryPoolMiB) << 20
	// Round to kernel pages so reading the cgroup files verifies exact values.
	page := uint64(os.Getpagesize())
	return memoryPool{
		unit: "app-clickvibe" + RunnerID(c.Runtime) + ".slice",
		max:  size,
		high: (size - size/9) / page * page,
		low:  size / uint64(c.Capacity) / page * page,
	}
}

// The poller owns runner.lock here. A replacement reuses the same slice,
// including any scopes still working across the upgrade.
func (c Config) prepareTeamPool(parent context.Context) error {
	if c.MemoryPoolMiB == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	pool := c.teamPool()
	for _, args := range [][]string{
		{"--user", "start", pool.unit},
		{"--user", "set-property", "--runtime", pool.unit, "MemoryHigh=" + strconv.FormatUint(pool.high, 10), "MemoryMax=" + strconv.FormatUint(pool.max, 10)},
	} {
		if err := exec.CommandContext(ctx, "systemctl", args...).Run(); err != nil {
			return fmt.Errorf("team pool %s: %w", args[1], err)
		}
	}
	return nil
}

// enterTeamScopeFn is the seam tests replace so Serve/Execute stay
// deterministic: production always uses the real enterTeamScope.
var enterTeamScopeFn = Config.enterTeamScope

// Move only this team's process, before starting git, agents or checks.
// A transient scope outlives a poller restart and disappears with its last
// descendant. CPUWeight is relative to siblings, never a CPU quota.
func (c Config) enterTeamScope(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	pid := strconv.Itoa(os.Getpid())
	// An earlier scope can still exist when the same process serves another
	// job or a PID is recycled. Only this attempt can confirm a lost reply.
	unit := "clickvibe-team-" + pid + "-" + rand.Text() + ".scope"
	// Keep CPU-only teams out of any memory slice left by an earlier run.
	slice := "app.slice"
	want := map[string]string{"cpu.weight": "100"}
	props := []string{"PIDs", "au", "1", pid, "CPUWeight", "t", "100"}
	count := 3 // PIDs, CPUWeight, Slice
	if c.MemoryPoolMiB > 0 {
		pool := c.teamPool()
		slice = pool.unit
		want["memory.low"] = strconv.FormatUint(pool.low, 10)
		want["memory.max"] = "max"
		want["../memory.high"] = strconv.FormatUint(pool.high, 10)
		want["../memory.max"] = strconv.FormatUint(pool.max, 10)
		props = append(props, "MemoryLow", "t", want["memory.low"])
		count++
	}
	props = append(props, "Slice", "s", slice)
	args := []string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))", unit, "fail", strconv.Itoa(count)}
	args = append(args, props...)
	cmd := exec.CommandContext(ctx, "busctl", append(args, "0")...)
	// StartTransientUnit queues a job. Check actual membership and settings
	// even if the bus reply was lost, without repeating the operation.
	err := cmd.Run()
	for {
		data, e := os.ReadFile("/proc/self/cgroup")
		if e != nil {
			return fmt.Errorf("read team scope: %w", e)
		}
		for _, line := range strings.Split(string(data), "\n") {
			path, ok := strings.CutPrefix(line, "0::/")
			if !ok || filepath.Base(path) != unit {
				continue
			}
			if filepath.Base(filepath.Dir(path)) != slice {
				return fmt.Errorf("team scope outside expected slice")
			}
			for file, value := range want {
				got, e := os.ReadFile(filepath.Join("/sys/fs/cgroup", path, file))
				if e != nil {
					return fmt.Errorf("verify team scope: %w", e)
				}
				if strings.TrimSpace(string(got)) != value {
					return fmt.Errorf("team scope %s mismatch", file)
				}
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("start team scope via user systemd: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for team scope: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
}
