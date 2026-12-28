package gocache

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// publishRelease creates a complete, valid release directory for
// tool/version at the layout and stamps the release directory's mtime.
func publishRelease(t *testing.T, root string, tool toolenv.Tool, version, goos, goarch string, files map[string]int64, mode os.FileMode, mtime time.Time) string {
	t.Helper()
	spec := toolenv.Spec{Tool: tool, Version: version}
	dir := toolenv.Dir(root, spec, goos, goarch)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, size := range files {
		full := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, size), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: tool, Version: version, OS: goos, Arch: goarch}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(dir, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return dir
}

func manifestSize(t *testing.T, dir string) int64 {
	t.Helper()
	fi, err := os.Stat(filepath.Join(dir, toolenv.ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Size()
}

func TestTrimToolchainsReclaimsExpiredReleaseAtomically(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	nodeDir := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 4000, "lib/runner.js": 600}, 0o644, old)
	goDir := publishRelease(t, tools.Path, toolenv.Go, "1.22.0", "linux", "amd64",
		map[string]int64{"bin/go": 5000}, 0o644, now)

	nodeManifest := manifestSize(t, nodeDir)
	var notes []string
	reclaimed, failed, lastErr := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("unexpected failure: %v %v", lastErr, notes)
	}
	if reclaimed != 4600+nodeManifest {
		t.Fatalf("reclaimed = %d, want %d (notes=%v)", reclaimed, 4600+nodeManifest, notes)
	}
	if _, err := os.Stat(nodeDir); !os.IsNotExist(err) {
		t.Fatalf("expired release must be reclaimed whole: %v", err)
	}
	if _, err := os.Stat(goDir); err != nil {
		t.Fatalf("recent release must be retained: %v", err)
	}
	// Empty platform and tool directories are pruned; toolchain top stays.
	if _, err := os.Stat(filepath.Join(tools.Path, ToolchainTopDir, "node", "linux-amd64")); !os.IsNotExist(err) {
		t.Fatalf("empty platform dir must be pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tools.Path, ToolchainTopDir, "node")); !os.IsNotExist(err) {
		t.Fatalf("empty tool dir must be pruned: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tools.Path, ToolchainTopDir, "go")); err != nil {
		t.Fatalf("toolchain top of a live tool must remain: %v", err)
	}
}

func TestTrimToolchainsSkipsWhileLeaseHeld(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	dir := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 100}, 0o644, now.Add(-20*24*time.Hour))
	// A live user (or a concurrent prepare) holds the shared lease.
	l, err := tools.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var notes []string
	reclaimed, failed, _ := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed || reclaimed != 0 {
		t.Fatalf("lease contention is a protective skip: reclaimed=%d failed=%v notes=%v", reclaimed, failed, notes)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("in-use release must be protected: %v", err)
	}
	if len(notes) == 0 || !contains(notes, "active lease") {
		t.Fatalf("expected active-lease skip note, got %v", notes)
	}
}

func contains(list []string, sub string) bool {
	for _, s := range list {
		if len(s) >= len(sub) && (s == sub || len(s) > 0 && indexOf(s, sub) >= 0) {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestTrimToolchainsCapacityReclaimsColdestFirst(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a := publishRelease(t, tools.Path, toolenv.Node, "18.0.0", "linux", "amd64",
		map[string]int64{"bin/node": 900}, 0o644, now.Add(-72*time.Hour))
	b := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 900}, 0o644, now.Add(-48*time.Hour))
	c := publishRelease(t, tools.Path, toolenv.Node, "22.0.0", "linux", "amd64",
		map[string]int64{"bin/node": 900}, 0o644, now)
	o := Options{Retain: time.Nanosecond, Capacity: 1000}

	want := (900 + manifestSize(t, a)) + (900 + manifestSize(t, b))
	reclaimed, failed, lastErr := TrimToolchains(tools, o, now, func(string) {})
	if failed {
		t.Fatalf("unexpected failure: %v", lastErr)
	}
	if reclaimed != want {
		t.Fatalf("reclaimed = %d, want %d (two coldest releases)", reclaimed, want)
	}
	if _, err := os.Stat(a); !os.IsNotExist(err) {
		t.Fatalf("coldest release must be reclaimed: %v", err)
	}
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Fatalf("second coldest release must be reclaimed: %v", err)
	}
	if _, err := os.Stat(c); err != nil {
		t.Fatalf("newest release must fit capacity and remain: %v", err)
	}
}

func TestTrimToolchainsLeavesUnmanagedContentUntouched(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)

	// A version directory without a manifest is not a published release.
	noManifest := filepath.Join(tools.Path, ToolchainTopDir, "node", "linux-amd64", "99.0.0")
	if err := os.MkdirAll(noManifest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noManifest, "bin"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(noManifest, old, old)

	// A release whose manifest mismatches the directory is not reclaimable.
	mismatch := publishRelease(t, tools.Path, toolenv.Node, "21.0.0", "linux", "amd64",
		map[string]int64{"bin/node": 100}, 0o644, old)
	renamed := filepath.Join(tools.Path, ToolchainTopDir, "node", "linux-amd64", "21.0.1")
	if err := os.Rename(mismatch, renamed); err != nil {
		t.Fatal(err)
	}
	mismatch = renamed

	// An escaping absolute symlink marks the release unsafe.
	escape := publishRelease(t, tools.Path, toolenv.Go, "1.22.0", "linux", "amd64",
		map[string]int64{"bin/go": 100}, 0o644, old)
	if err := os.Symlink("/etc/passwd", filepath.Join(escape, "bin", "escaped")); err != nil {
		t.Fatal(err)
	}
	// A relative symlink escaping via .. is equally unsafe.
	dotdot := publishRelease(t, tools.Path, toolenv.Go, "1.21.0", "linux", "amd64",
		map[string]int64{"bin/go": 100}, 0o644, old)
	if err := os.Symlink("../../../../outside", filepath.Join(dotdot, "out")); err != nil {
		t.Fatal(err)
	}
	// Per-release lock files and unknown names are never touched.
	lock := filepath.Join(tools.Path, ToolchainTopDir, "node", "linux-amd64", "20.11.1.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(tools.Path, ToolchainTopDir, "jdk", "linux-amd64", "17")
	if err := os.MkdirAll(foreign, 0o755); err != nil {
		t.Fatal(err)
	}

	var notes []string
	reclaimed, failed, _ := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("unmanaged content is skipped, not a failure: %v", notes)
	}
	if reclaimed != 0 {
		t.Fatalf("nothing unmanaged is reclaimable, got %d bytes", reclaimed)
	}
	for _, p := range []string{noManifest, mismatch, escape, dotdot, lock, foreign} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("unmanaged %s must be left untouched: %v", p, err)
		}
	}
	if !contains(notes, "not reclaimable") || !contains(notes, "unsafe content") {
		t.Fatalf("expected skip notes for invalid releases, got %v", notes)
	}
}

func TestTrimToolchainsHandlesSymlinksReadOnlyAndStaging(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)

	dir := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 500}, 0o444, old)
	// A read-only file in a read-only directory, as a hardened distribution ships.
	ro := filepath.Join(dir, "lib")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ro, "index.js"), make([]byte, 300), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	// A legitimate relative symlink inside the release (as npm ships).
	if err := os.Symlink(filepath.Join("..", "bin", "node"), filepath.Join(dir, "bin", "node-real")); err != nil {
		t.Fatal(err)
	}
	// An in-release relative symlink to a directory.
	if err := os.Symlink("lib", filepath.Join(dir, "libs")); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dir, old, old)
	// A leftover staging directory from a dead prepare.
	staging := filepath.Join(tools.Path, ToolchainTopDir, "go", "linux-amd64", ".staging-1.22.0-123-abc")
	if err := os.MkdirAll(filepath.Join(staging, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "bin", "go"), make([]byte, 700), 0o644); err != nil {
		t.Fatal(err)
	}

	releaseManifest := manifestSize(t, dir)
	var notes []string
	reclaimed, failed, lastErr := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("unexpected failure: %v %v", lastErr, notes)
	}
	if reclaimed != 1500+releaseManifest {
		t.Fatalf("reclaimed = %d, want %d (release + staging)", reclaimed, 1500+releaseManifest)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expired release must be reclaimed whole: %v", err)
	}
	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Fatalf("leftover staging must be reclaimed: %v", err)
	}
	// Nothing escaped the cache root: the outside target of no link was touched.
}

func TestTrimToolchainsRefusesUnmanagedLayout(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	// A symlinked tool directory is never entered.
	if err := os.MkdirAll(filepath.Join(tools.Path, ToolchainTopDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, filepath.Join(tools.Path, ToolchainTopDir, "node")); err != nil {
		t.Fatal(err)
	}
	reclaimed, failed, _ := TrimToolchains(tools, Options{}, now, func(string) {})
	if failed || reclaimed != 0 {
		t.Fatalf("symlinked tool dir must be skipped: reclaimed=%d failed=%v", reclaimed, failed)
	}
	// An unmanaged (foreign) cache root is never touched at all.
	foreign := Layout{Path: filepath.Join(base, "someone-elses"), Managed: false}
	if r, f, _ := TrimToolchains(foreign, Options{}, now, nil); r != 0 || f {
		t.Fatalf("unmanaged layout must be a no-op")
	}
}

// TestTrimToolchainsInjectedDeleteFailureLeavesRecoverableResidue injects a
// delete failure after the atomic move-out and verifies the interrupted
// state: the version name is already free (supply can republish), the
// .trash- residue survives, and the next round cleans it while keeping the
// capacity accounting of published releases intact.
func TestTrimToolchainsInjectedDeleteFailureLeavesRecoverableResidue(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	dir := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 4000, "lib/runner.js": 600}, 0o644, old)
	size := 4600 + manifestSize(t, dir)
	fresh := publishRelease(t, tools.Path, toolenv.Node, "22.14.0", "linux", "amd64",
		map[string]int64{"bin/node": 100}, 0o644, now)

	real := removeReleaseDir
	var injected int
	removeReleaseDir = func(root *os.Root, rootPath, rel string) (int64, error) {
		if strings.Contains(rel, trashPrefix) && injected == 0 {
			injected++
			return 0, fmt.Errorf("injected delete failure")
		}
		return real(root, rootPath, rel)
	}
	t.Cleanup(func() { removeReleaseDir = real })

	var notes []string
	reclaimed, failed, _ := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if !failed || injected != 1 {
		t.Fatalf("injected delete failure must be reported: failed=%v injected=%d", failed, injected)
	}
	if reclaimed != 0 {
		t.Fatalf("nothing was fully removed, got %d bytes", reclaimed)
	}
	// The version name was freed by the atomic move-out before the
	// injected failure: the supply wave can republish the same version.
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("release must be moved out of its version name before deletion: %v", err)
	}
	republished := publishRelease(t, tools.Path, toolenv.Node, "20.11.1", "linux", "amd64",
		map[string]int64{"bin/node": 10}, 0o644, now)
	if _, err := os.Stat(republished); err != nil {
		t.Fatalf("supply must be able to republish the freed version name: %v", err)
	}
	// Exactly one pending-delete residue remains.
	residues, err := filepath.Glob(filepath.Join(filepath.Dir(dir), trashPrefix+"*"))
	if err != nil || len(residues) != 1 {
		t.Fatalf("exactly one .trash- residue expected, got %v (%v)", residues, err)
	}

	// Next round, without the injected failure, cleans the residue. The
	// republished release and the fresh release stay within capacity.
	removeReleaseDir = real
	o := Options{Retain: time.Nanosecond, Capacity: 100 * 1024 * 1024}
	reclaimed, failed, err2 := TrimToolchains(tools, o, now, func(s string) { notes = append(notes, s) })
	if failed {
		t.Fatalf("residue cleanup must succeed: %v", err2)
	}
	if reclaimed != size {
		t.Fatalf("reclaimed = %d, want %d (residue bytes only, notes=%v)", reclaimed, size, notes)
	}
	if _, err := os.Stat(residues[0]); !os.IsNotExist(err) {
		t.Fatalf("residue must be reclaimed by the next round: %v", err)
	}
	for _, p := range []string{republished, fresh} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("published releases must survive: %s: %v", p, err)
		}
	}
}

// TestTrimToolchainsResidueDoesNotDistortCapacityStats verifies that
// leftover staging/pending-delete bytes are reclaimed but never counted
// against the published-release capacity: a residue far above the capacity
// budget must not push a live release out of the cache.
func TestTrimToolchainsResidueDoesNotDistortCapacityStats(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	live := publishRelease(t, tools.Path, toolenv.Node, "22.14.0", "linux", "amd64",
		map[string]int64{"bin/node": 100}, 0o644, now)
	liveSize := 100 + manifestSize(t, live)
	// Residues from an interrupted prepare and an interrupted reclaim.
	residue := filepath.Join(tools.Path, ToolchainTopDir, "node", "linux-amd64", ".staging-20.11.1-123-abc")
	if err := os.MkdirAll(filepath.Join(residue, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(residue, "bin", "node"), make([]byte, 9000), 0o644); err != nil {
		t.Fatal(err)
	}
	trash := filepath.Join(tools.Path, ToolchainTopDir, "go", "linux-amd64", ".trash-1.22.0-456-dead")
	if err := os.MkdirAll(filepath.Join(trash, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(trash, "pkg", "go"), make([]byte, 9000), 0o644); err != nil {
		t.Fatal(err)
	}

	o := Options{Retain: time.Hour, Capacity: liveSize + 50}
	reclaimed, failed, lastErr := TrimToolchains(tools, o, now, func(string) {})
	if failed {
		t.Fatalf("unexpected failure: %v", lastErr)
	}
	if reclaimed != 18000 {
		t.Fatalf("reclaimed = %d, want 18000 residue bytes", reclaimed)
	}
	if _, err := os.Stat(residue); !os.IsNotExist(err) {
		t.Fatalf("staging residue must be reclaimed: %v", err)
	}
	if _, err := os.Stat(trash); !os.IsNotExist(err) {
		t.Fatalf("pending-delete residue must be reclaimed: %v", err)
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("residue bytes must not push a live release out of capacity: %v", err)
	}
}

// TestTrimToolchainsToolchainTopSymlinkDoesNotEscape verifies that a
// symlinked toolchain/ top is never followed: the release behind it is
// neither inventoried nor touched, and nothing outside the cache is
// modified.
func TestTrimToolchainsToolchainTopSymlinkDoesNotEscape(t *testing.T) {
	base := t.TempDir()
	goCache := filepath.Join(base, "go-build")
	tools := ToolsLayout(goCache)
	if err := tools.Ensure(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	old := now.Add(-20 * 24 * time.Hour)
	// An attacker-planted tree outside the cache that looks like a valid,
	// expired release behind a symlinked toolchain/ top.
	outside := filepath.Join(base, "outside", "node", "linux-amd64", "20.11.1")
	if err := os.MkdirAll(filepath.Join(outside, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "bin", "node"), make([]byte, 5000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(outside, toolenv.Manifest{Tool: toolenv.Node, Version: "20.11.1", OS: "linux", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(outside, old, old)
	top := filepath.Join(tools.Path, ToolchainTopDir)
	if err := os.MkdirAll(top, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(top); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "outside"), top); err != nil {
		t.Fatal(err)
	}

	var notes []string
	reclaimed, failed, _ := TrimToolchains(tools, Options{}, now, func(s string) { notes = append(notes, s) })
	if failed || reclaimed != 0 {
		t.Fatalf("symlinked top must be skipped, not scanned: reclaimed=%d failed=%v notes=%v", reclaimed, failed, notes)
	}
	fi, err := os.Lstat(filepath.Join(outside, "bin", "node"))
	if err != nil || fi.Size() != 5000 {
		t.Fatalf("outside content must be untouched: %v", err)
	}
	outsides, gerr := filepath.Glob(filepath.Join(filepath.Dir(outside), trashPrefix+"*"))
	if gerr != nil || len(outsides) != 0 {
		t.Fatalf("nothing may be moved or removed outside the cache: %v %v", outsides, gerr)
	}
	if !contains(notes, "symlink") {
		t.Fatalf("expected a symlink skip note, got %v", notes)
	}
}
