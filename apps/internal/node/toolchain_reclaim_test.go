package node

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestTrimToolCacheFactsReclaimsToolchainReleases verifies the real sweep
// entry reclaims published toolchain releases together with the regular
// tool cache under the same in-use gate.
func TestTrimToolCacheFactsReclaimsToolchainReleases(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := gocache.ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	dir := toolenv.Dir(tools.Path, toolenv.Spec{Tool: toolenv.Node, Version: "20.11.1"}, "linux", "amd64")
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "node"), make([]byte, 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.Node, Version: "20.11.1", OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatal(err)
	}

	var notes []string
	c := Config{GoBuildCache: goCache}
	rec, failed, lastFail := trimToolCacheFacts(c, gocache.Options{}, now, func() bool { return false },
		func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("unexpected failure: %s (notes=%v)", lastFail, notes)
	}
	if !rec.Happened || rec.Bytes == 0 {
		t.Fatalf("toolchain reclaim must surface through the round reclaim: %+v (notes=%v)", rec, notes)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expired toolchain release must be reclaimed through the sweep entry: %v", err)
	}

	// An active claim keeps the whole round off the cache, releases included.
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "node"), make([]byte, 1234), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.Node, Version: "20.11.1", OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, old, old)
	l, err := tools.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	rec, failed, _ = trimToolCacheFacts(c, gocache.Options{}, now, func() bool { return false },
		func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("lease contention is a protective skip: %v", notes)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("in-use release must be protected: %v", err)
	}
}
