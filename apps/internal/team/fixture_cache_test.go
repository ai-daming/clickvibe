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
	// The sandbox resolves both paths. On macOS a temporary cache may
	// be spelled /var/... or /private/var/... for the same directory.
	realRoot, err := filepath.EvalSymlinks(runRoot)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(realRoot, realBin) {
		t.Fatalf("fixture bin %s lies outside the run cache root %s: the run sandbox would make it read-only", realBin, realRoot)
	}
	cache := os.Getenv("GOCACHE")
	if cache == "" || !filepath.IsAbs(cache) {
		t.Fatalf("GOCACHE %q must be an absolute pinned root when the host leaves it unset", cache)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("pinned GOCACHE must exist: %v", err)
	}
	// Exclusive temp file inside the pinned root: a fixed probe name in
	// the shared inherited cache root would race with concurrent tests.
	f, err := os.CreateTemp(cache, "cv-fixture-probe-*")
	if err != nil {
		t.Fatalf("pinned GOCACHE must stay writable: %v", err)
	}
	name := f.Name()
	f.Close()
	t.Cleanup(func() { os.Remove(name) })
}
