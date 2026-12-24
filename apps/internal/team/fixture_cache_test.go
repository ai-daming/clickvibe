package team

import (
	"os"
	"path/filepath"
	"testing"
)

// The fake-model fixture must stay inside the cache root the run team
// resolves: the member sandbox grants writes only to the member env's
// writable dirs, so a fixture bin under another team's cache is read-only
// inside the run — on Linux the first fake model dies on its counter write
// against the read-only bubblewrap root (hosted CI run 51659189815).
// TestMain pins a missing GOCACHE to one process-private root, so the
// fixture team and the run team resolve that same inherited root wherever
// the test passes its own run directory to Run.
func TestFixtureBinInsideRunCacheRoot(t *testing.T) {
	t.Parallel()
	bin, _ := newFixtureDir(t)
	runRoot, err := (&team{dir: t.TempDir()}).buildCache()
	if err != nil {
		t.Fatal(err)
	}
	realBin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(runRoot, realBin) {
		t.Fatalf("fixture bin %s lies outside the run cache root %s: the run sandbox would make it read-only", realBin, runRoot)
	}
	cache := os.Getenv("GOCACHE")
	if cache == "" || !filepath.IsAbs(cache) {
		t.Fatalf("GOCACHE %q must be an absolute pinned root when the host leaves it unset", cache)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("pinned GOCACHE must exist: %v", err)
	}
	probe := filepath.Join(cache, "cv-fixture-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatalf("pinned GOCACHE must stay writable: %v", err)
	}
	t.Cleanup(func() { os.Remove(probe) })
}
