//go:build windows

package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestWindowsRunnerVolumeRoot verifies that a runner runtime configured
// as the current drive's volume root contributes no inventory roots — the
// collector must never scan a whole volume — while an ordinary runtime
// path under a temporary directory still yields the managed roots.
func TestWindowsRunnerVolumeRoot(t *testing.T) {
	base := t.TempDir()
	etc := filepath.Join(base, "etc")
	if err := os.MkdirAll(etc, 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(etc, "runner.json")
	writeRuntime := func(runtime string) {
		t.Helper()
		b, err := json.Marshal(map[string]string{"runtime": runtime})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(config, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeRuntime("relative\\runtime")
	if roots := (&inventoryMeter{}).localRunnerRoots(base); len(roots) != 0 {
		t.Errorf("relative runtime returned %d roots, want none", len(roots))
	}

	volume := filepath.VolumeName(base) + string(os.PathSeparator)
	writeRuntime(volume)
	if roots := (&inventoryMeter{}).localRunnerRoots(base); len(roots) != 0 {
		t.Errorf("volume root runtime %q returned %d roots; the inventory must never scan a volume root", volume, len(roots))
	}

	writeRuntime(filepath.Join(base, "runtime"))
	roots := (&inventoryMeter{}).localRunnerRoots(base)
	if len(roots) == 0 {
		t.Fatal("ordinary runtime path returned no roots")
	}
	for _, r := range roots {
		if !filepath.IsAbs(r.path) {
			t.Errorf("root %q is not absolute", r.path)
		}
	}
}
