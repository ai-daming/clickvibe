package gocache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestManagedCacheVolumeRoot verifies that the volume root of the test's
// temporary directory — the filesystem root on Unix — is refused as a
// cache path, while a plain, not-yet-created subdirectory of the
// temporary directory (with a Chinese name and spaces) is accepted.
func TestManagedCacheVolumeRoot(t *testing.T) {
	tmp := t.TempDir()

	var root string
	if vol := filepath.VolumeName(tmp); vol != "" {
		root = vol + string(filepath.Separator)
	} else {
		root = string(filepath.Separator)
	}
	if err := validateManagedPath(root); err == nil {
		t.Fatalf("validateManagedPath(%q) accepted the volume/filesystem root", root)
	}

	sub := filepath.Join(tmp, "缓存 目录", "cache", "go-build")
	if err := validateManagedPath(sub); err != nil {
		t.Fatalf("validateManagedPath(%q) refused a plain subdirectory: %v", sub, err)
	}
}

// TestTrimWaitsForLastSharedLease verifies that a trim is skipped while
// any shared lease is held, and that after the last lease is released a
// retry reclaims exactly the expired entries with their full content.
func TestTrimWaitsForLastSharedLease(t *testing.T) {
	l := tempCache(t)
	now := time.Now()

	e1 := entry(t, l, "ab", 15*24*time.Hour, 100)
	e2 := entry(t, l, "cd", 15*24*time.Hour, 200)

	lease1, err := l.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	lease2, err := l.SharedLease()
	if err != nil {
		t.Fatal(err)
	}

	reclaimed, failed, lastErr := Trim(l, Options{}, now, func(s string) { t.Log(s) })
	if failed || lastErr != nil {
		t.Fatalf("trim with held leases failed: %v", lastErr)
	}
	if reclaimed != 0 {
		t.Fatalf("trim with held leases reclaimed %d bytes, want 0", reclaimed)
	}
	for _, p := range []string{e1, e2} {
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("entry %s removed despite held lease: %v", p, err)
		}
	}

	if err := lease1.Close(); err != nil {
		t.Fatal(err)
	}
	reclaimed, failed, lastErr = Trim(l, Options{}, now, func(s string) { t.Log(s) })
	if failed || lastErr != nil {
		t.Fatalf("trim with one held lease failed: %v", lastErr)
	}
	if reclaimed != 0 {
		t.Fatalf("trim with one held lease reclaimed %d bytes, want 0", reclaimed)
	}

	if err := lease2.Close(); err != nil {
		t.Fatal(err)
	}
	reclaimed, failed, lastErr = Trim(l, Options{}, now, func(s string) { t.Log(s) })
	if failed || lastErr != nil {
		t.Fatalf("trim after last release failed: %v", lastErr)
	}
	if reclaimed != 300 {
		t.Fatalf("trim after last release reclaimed %d bytes, want 300", reclaimed)
	}
	for _, p := range []string{e1, e2} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Fatalf("entry %s still present after trim: %v", p, err)
		}
	}
}
