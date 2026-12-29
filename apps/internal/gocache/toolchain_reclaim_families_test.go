package gocache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestTrimToolchainsRecognizesNewFamilies verifies that the #1030 Tool
// enum values flow through the existing #1019 reclaim path unchanged:
// expired JDK, Python and pnpm releases are recognized and reclaimed as
// whole releases without new reclaim code.
func TestTrimToolchainsRecognizesNewFamilies(t *testing.T) {
	base := t.TempDir()
	tools := ToolsLayout(filepath.Join(base, "go-build"))
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	dirs := []string{
		publishRelease(t, tools.Path, toolenv.JDK, "21.0.5+11", "linux", "amd64",
			map[string]int64{"bin/java": 100, "bin/javac": 100}, 0o644, old),
		publishRelease(t, tools.Path, toolenv.Python, "3.12.7", "linux", "amd64",
			map[string]int64{"bin/python3": 100}, 0o644, old),
		publishRelease(t, tools.Path, toolenv.Pnpm, "10.34.10", "linux", "amd64",
			map[string]int64{"bin/pnpm": 100}, 0o644, old),
	}
	var notes []string
	reclaimed, failed, lastErr := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed || lastErr != nil {
		t.Fatalf("unexpected reclaim failure: %v (notes=%v)", lastErr, notes)
	}
	if reclaimed == 0 {
		t.Fatalf("expected expired releases to be reclaimed (notes=%v)", notes)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("expired release %s must be reclaimed: %v", dir, err)
		}
	}
}
