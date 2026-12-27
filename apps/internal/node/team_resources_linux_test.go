package node

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTeamPool(t *testing.T) {
	c := Config{Runtime: t.TempDir(), MemoryPoolMiB: 36864, Capacity: 6}
	pool := c.teamPool()
	if pool.high != 32<<30 || pool.max != 36<<30 || pool.low != 6<<30 {
		t.Fatal(pool)
	}
	c.Capacity = 8
	if c.teamPool().low != 4608<<20 || c.teamPool().unit != pool.unit {
		t.Fatal(c.teamPool())
	}
	c.Runtime = t.TempDir()
	if c.teamPool().unit == pool.unit {
		t.Fatal("shared across runners")
	}
}
func TestTeamScopeFailure(t *testing.T) {
	c := Config{Runtime: t.TempDir(), MemoryPoolMiB: 36864, Capacity: 6}
	t.Setenv("PATH", t.TempDir())
	if e := c.prepareTeamPool(context.Background()); e == nil || !strings.Contains(e.Error(), "team pool") {
		t.Fatalf("expected pool error, got %v", e)
	}
	if e := c.enterTeamScope(context.Background()); e == nil || !strings.Contains(e.Error(), "team scope") {
		t.Fatalf("expected scope error, got %v", e)
	}
}

func TestTeamDefaultCPU(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	args := filepath.Join(dir, "args")
	t.Setenv("SCOPE_ARGS", args)
	if err := os.WriteFile(filepath.Join(dir, "busctl"), []byte(`#!/bin/sh
echo "$@" > "$SCOPE_ARGS"
exit 1
`), 0700); err != nil {
		t.Fatal(err)
	}
	units := make(map[string]bool)
	for _, raw := range []string{`{}`, `{"memory_pool_mib":0}`, `{"memory_pool_mib":36864}`} {
		t.Run(raw, func(t *testing.T) {
			c := Config{Capacity: 6, Runtime: t.TempDir()}
			if err := json.Unmarshal([]byte(raw), &c); err != nil {
				t.Fatal(err)
			}
			if err := c.enterTeamScope(t.Context()); err == nil {
				t.Fatal("missing bus failure")
			}
			b, err := os.ReadFile(args)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(args); err != nil {
				t.Fatal(err)
			}
			got := string(b)
			var unit string
			for _, field := range strings.Fields(got) {
				if strings.HasSuffix(field, ".scope") {
					unit = field
					break
				}
			}
			if unit == "" || units[unit] {
				t.Fatalf("missing or reused scope %q for another job in this process", unit)
			}
			units[unit] = true
			if !strings.Contains(got, "CPUWeight t 100") || strings.Contains(got, "CPUQuota") {
				t.Fatal(got)
			}
			if c.MemoryPoolMiB == 0 {
				if !strings.Contains(got, "Slice s app.slice") || strings.Contains(got, "Memory") {
					t.Fatal(got)
				}
			} else if !strings.Contains(got, "MemoryLow t 6442450944") || !strings.Contains(got, c.teamPool().unit) {
				t.Fatal(got)
			}
		})
	}
}
