package node

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestWindowsStorageIdentityFailureOnlyDegradesAffectedClaim(t *testing.T) {
	root := t.TempDir()
	bad, good := strings.Repeat("ab", 24), strings.Repeat("cd", 24)
	a := oldClaim(t, root, bad, 2*time.Hour)
	b := oldClaim(t, root, good, 2*time.Hour)
	mk(t, a, 77)
	mk(t, b, 99)
	cfg := storageConfig(t, root, "")
	// Keep the walk's metadata but remove the name before the handle
	// probe. The next claim still has a trustworthy size.
	cfg.walkOverride = func(path string, fn fs.WalkDirFunc) error {
		return filepath.WalkDir(path, func(name string, entry fs.DirEntry, err error) error {
			if name == filepath.Join(a, "data.bin") {
				fi, e := entry.Info()
				must(t, e)
				entry = fs.FileInfoToDirEntry(fi)
				must(t, os.Remove(name))
			}
			return fn(name, entry, err)
		})
	}
	rep := collectStorage(cfg, time.Now(), sweepFacts{})
	if rep.AdminState != p.StorageEstimated {
		t.Fatalf("partial report state %v", rep.AdminState)
	}
	if e, ok := entryByLabel(rep, sess(bad)); !ok || e.State != p.StorageUnknown || e.Reason == "" {
		t.Fatalf("unverifiable file: %+v", e)
	}
	if e, ok := entryByLabel(rep, sess(good)); !ok || e.State != p.StorageMeasured || e.Bytes != 99 {
		t.Fatalf("independent claim: %+v", e)
	}
	if rep.Disk.State != p.StorageMeasured || rep.Disk.TotalBytes == 0 || rep.Disk.FreeBytes > rep.Disk.TotalBytes {
		t.Fatalf("disk: %+v", rep.Disk)
	}
}

func TestWindowsSweepPreservesSharedReadOnlyAttributes(t *testing.T) {
	root := t.TempDir()
	dir := oldClaim(t, root, strings.Repeat("ab", 24), 2*time.Hour)
	ext := filepath.Join(t.TempDir(), "retained")
	must(t, os.WriteFile(ext, []byte("shared"), 0600))
	must(t, os.Link(ext, filepath.Join(dir, "payload")))
	must(t, os.Chmod(ext, 0400))
	t.Cleanup(func() { _ = os.Chmod(ext, 0600) })
	ageDir(t, dir, 2*time.Hour)
	if _, known := treeSize(dir); known {
		t.Fatal("external hard link: cannot claim bytes freed")
	}
	notes := runSweep(t, root)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("claim not reclaimed: %v %v", err, notes)
	}
	fi, err := os.Stat(ext)
	must(t, err)
	if fi.Mode().Perm()&0222 != 0 {
		t.Fatal("reclamation changed the retained object's read-only attribute")
	}
	if b, err := os.ReadFile(ext); err != nil || string(b) != "shared" {
		t.Fatalf("external object: %q %v", b, err)
	}
}

func TestWindowsSweepRetriesAfterSharingViolation(t *testing.T) {
	root := t.TempDir()
	dir := oldClaim(t, root, strings.Repeat("ef", 24), 2*time.Hour)
	spool := filepath.Join(dir, "spool.lock")
	mk(t, dir, 33)
	f, err := os.Open(filepath.Join(dir, "data.bin"))
	must(t, err)
	defer f.Close()
	ageDir(t, dir, 2*time.Hour)
	before, err := os.Stat(spool)
	must(t, err)
	key, _, err := storageIdentity(spool, before)
	must(t, err)
	failed, _, r := sweepRuntimeFacts(Config{Runtime: root}, time.Now(), func(string) {}, removeClaimTree)
	if !failed || r.Happened {
		t.Fatalf("blocked reclaim: failed=%v result=%+v", failed, r)
	}
	after, err := os.Stat(spool)
	must(t, err)
	got, _, err := storageIdentity(spool, after)
	must(t, err)
	if key != got {
		t.Fatal("blocked reclamation replaced the spool lock")
	}
	must(t, f.Close())
	ageDir(t, dir, 2*time.Hour)
	notes := runSweep(t, root)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry: %v %v", err, notes)
	}
}

func TestWindowsSweepProtectsAmbiguousSpoolBeforeCleanup(t *testing.T) {
	root := t.TempDir()
	dir := oldClaim(t, root, strings.Repeat("ab", 24), 2*time.Hour)
	mk(t, dir, 12)
	outside := filepath.Join(t.TempDir(), "held")
	must(t, os.Link(filepath.Join(dir, "spool.lock"), outside))
	ageDir(t, dir, 2*time.Hour)
	if dead, _ := classifyClaim(Config{Runtime: root}, dir, time.Now(), time.Hour); dead {
		t.Fatal("a shared spool is not an exclusive ownership proof")
	}
	if got := failNotes(runSweep(t, root)); len(got) != 1 {
		t.Fatalf("ambiguous spool must be diagnosed: %v", got)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "data.bin")); err != nil || len(b) != 12 {
		t.Fatalf("workspace changed before ownership was established: %v", err)
	}
	must(t, os.Remove(outside))
	ageDir(t, dir, 2*time.Hour)
	notes := runSweep(t, root)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reclaim after retry: %v %v", err, notes)
	}
}

func TestWindowsSweepRetainsLockOnBlockedDirectory(t *testing.T) {
	root := t.TempDir()
	dir := oldClaim(t, root, strings.Repeat("aa", 24), 2*time.Hour)
	path := filepath.Join(dir, "spool.lock")
	before, err := os.Stat(path)
	must(t, err)
	key, _, err := storageIdentity(path, before)
	must(t, err)
	guard, err := os.Open(dir)
	must(t, err)
	defer guard.Close()
	if notes := failNotes(runSweep(t, root)); len(notes) != 1 {
		t.Fatalf("held directory must report one failure: %v", notes)
	}
	after, err := os.Stat(path)
	must(t, err)
	current, _, err := storageIdentity(path, after)
	must(t, err)
	if key != current {
		t.Fatal("lost the spool lock on a blocked directory")
	}
	must(t, guard.Close())
	ageDir(t, dir, 2*time.Hour)
	notes := runSweep(t, root)
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retry: %v %v", err, notes)
	}
}
