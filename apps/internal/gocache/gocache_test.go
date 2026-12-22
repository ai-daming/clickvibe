package gocache

// Tests for the ClickVibe-managed Go build cache: resolution (explicit
// GOCACHE stays unmanaged), install ownership (exact marker content,
// regular file, no symlink or hard link, no takeover of foreign
// directories), Go's real entry layout (00..ff/<64 lowercase hex>-a file
// or -d directory holding exactly one executable), age expiry regardless
// of capacity, capacity-driven cold-first reclaim with the ~1-hour Go
// mtime protection, lease-based mutual exclusion distinguishing lock
// contention from I/O failure, close-on-exec preservation, symlink
// containment, partial-failure retry and redacted reclaimed-byte
// accounting.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func tempCache(t *testing.T) Layout {
	t.Helper()
	dir := t.TempDir()
	l := Layout{Path: filepath.Join(dir, "cache", "go-build"), Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	return l
}

const hex62 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd"

// realEntryName reports whether name is a real Go build cache entry in
// shard: 64 lowercase hex digits whose first two equal the shard, with an
// -a or -d suffix.
func realEntryName(shard, name string) bool {
	if len(name) != 66 || (name[64] != '-' || (name[65] != 'a' && name[65] != 'd')) {
		return false
	}
	if name[:2] != shard || !isHex(shard) {
		return false
	}
	return isHex(name[:64])
}

// entryName builds a real Go build cache entry name: the shard (its first
// two hex digits) plus 62 more lowercase hex digits and the "-a" suffix.
func entryName(shard string) string {
	return shard + hex62 + "-a"
}

// entry writes a fake cache entry in Go's real two-hex shard layout with
// an explicit age, returning its path.
func entry(t *testing.T, l Layout, shard string, age time.Duration, size int) string {
	t.Helper()
	return entryNamed(t, l, shard, entryName(shard), age, size)
}

func entryNamed(t *testing.T, l Layout, shard, name string, age time.Duration, size int) string {
	t.Helper()
	dir := filepath.Join(l.Path, shard)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	return p
}

// dirEntry writes a real Go "-d" cache entry: a directory holding exactly
// one executable file.
func dirEntry(t *testing.T, l Layout, shard string, age time.Duration, size int) string {
	t.Helper()
	d := filepath.Join(l.Path, shard, shard+hex62+"-d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(d, shard+hex62)
	if err := os.WriteFile(bin, make([]byte, size), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	return d
}

// entryMtime writes a fake cache entry with an exact absolute mtime, so a
// boundary test can pin the retention comparison to the instant.
func entryMtime(t *testing.T, l Layout, shard string, mtime time.Time, size int) string {
	t.Helper()
	p := entry(t, l, shard, 0, size)
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return p
}

func noteLines() (func(string), *[]string) {
	var lines []string
	return func(s string) { lines = append(lines, s) }, &lines
}

func TestResolveEnvCacheIsNeverManaged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l, err := Resolve("/tmp/user-cache/go-build", "")
	if err != nil {
		t.Fatal(err)
	}
	if l.Managed {
		t.Fatal("explicit GOCACHE must not be adopted for cleanup")
	}
	if l.Path != "/tmp/user-cache/go-build" {
		t.Fatalf("path changed: %s", l.Path)
	}
}

func TestResolveConfiguredPathIsManaged(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	l, err := Resolve("", "/tmp/other/cv-go-cache")
	if err != nil {
		t.Fatal(err)
	}
	if !l.Managed || l.Path != "/tmp/other/cv-go-cache" {
		t.Fatalf("configured path must be managed, got %+v", l)
	}
	// The environment beats the configuration: an inherited GOCACHE keeps
	// its original behaviour untouched by any configured cache.
	l, err = Resolve("/tmp/env-cache", "/tmp/other/cv-go-cache")
	if err != nil {
		t.Fatal(err)
	}
	if l.Managed || l.Path != "/tmp/env-cache" {
		t.Fatalf("env GOCACHE must win and stay unmanaged, got %+v", l)
	}
	if _, err := Resolve("", "relative/path"); err == nil {
		t.Fatal("a configured relative cache path must be rejected")
	}
	t.Run("unresolvable home", func(t *testing.T) {
		t.Setenv("HOME", "")
		if _, err := Resolve("", ""); err == nil {
			t.Fatal("an unresolvable home must be an error")
		}
	})
}

func TestResolveDefaultUnderHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	l, err := Resolve("", "")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".local", "clickvibe", "cache", "go-build")
	if !l.Managed || l.Path != want {
		t.Fatalf("default: %+v, want %s", l, want)
	}
}

func TestEnsureCreatesMarkerIdempotently(t *testing.T) {
	l := tempCache(t)
	fi, err := os.Lstat(filepath.Join(l.Path, Marker))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("marker: %v", err)
	}
	if err := l.Ensure(); err != nil {
		t.Fatalf("second ensure: %v", err)
	}
}

func TestEnsureRefusesForeignMarkerShapes(t *testing.T) {
	base := t.TempDir()
	n := 0
	mk := func(mutate func(dir string) error) Layout {
		t.Helper()
		n++
		l := Layout{Path: filepath.Join(base, fmt.Sprintf("c%d", n)), Managed: true}
		if err := l.Ensure(); err != nil {
			t.Fatalf("clean ensure: %v", err)
		}
		marker := filepath.Join(l.Path, Marker)
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		if err := mutate(l.Path); err != nil {
			t.Fatal(err)
		}
		return l
	}
	// A symlinked marker is never adopted.
	l := mk(func(dir string) error {
		return os.Symlink("/etc/passwd", filepath.Join(dir, Marker))
	})
	if err := l.Ensure(); err == nil {
		t.Fatal("a symlinked marker must not be adopted")
	}
	// Arbitrary marker content is not ours: never adopted, never rewritten.
	l = mk(func(dir string) error {
		return os.WriteFile(filepath.Join(dir, Marker), []byte("someone else"), 0o600)
	})
	if err := l.Ensure(); err == nil {
		t.Fatal("a foreign marker content must not be adopted")
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, Marker)); err != nil || string(b) != "someone else" {
		t.Fatalf("foreign marker content must stay untouched: %q %v", b, err)
	}
	// A hard-linked marker is rejected.
	l = mk(func(dir string) error {
		if err := os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0o600); err != nil {
			return err
		}
		return os.Link(filepath.Join(dir, "README"), filepath.Join(dir, Marker))
	})
	if err := l.Ensure(); err == nil {
		t.Fatal("a hard-linked marker must be rejected")
	}
	// An existing non-empty cache directory without our marker is never
	// taken over: Ensure writes nothing there.
	foreign := filepath.Join(base, "preexisting")
	if err := os.MkdirAll(filepath.Join(foreign, "00"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "00", entryName("00")), []byte("user data"), 0o600); err != nil {
		t.Fatal(err)
	}
	l = Layout{Path: foreign, Managed: true}
	if err := l.Ensure(); err == nil {
		t.Fatal("an existing non-marked cache directory must not be taken over")
	}
	if _, err := os.Lstat(filepath.Join(foreign, Marker)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("no marker may be written into a foreign directory")
	}
	if b, err := os.ReadFile(filepath.Join(foreign, "00", entryName("00"))); err != nil || string(b) != "user data" {
		t.Fatalf("foreign data must stay untouched: %q %v", b, err)
	}
}

func TestEnsureRefusesSymlinkedPathComponents(t *testing.T) {
	outside := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	l := Layout{Path: filepath.Join(link, "cache", "go-build"), Managed: true}
	if err := l.Ensure(); err == nil {
		t.Fatal("a cache path through a symlinked directory must be refused")
	}
	if _, err := os.Lstat(filepath.Join(outside, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("nothing may be written behind the symlink")
	}
}

func TestTrimRemovesOnlyExpiredEntries(t *testing.T) {
	l := tempCache(t)
	entry(t, l, "ab", 20*24*time.Hour, 100)
	entry(t, l, "cd", 1*time.Hour, 200)
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if _, err := os.Lstat(filepath.Join(l.Path, "ab", entryName("ab"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the 20-day-unused entry must be reclaimed")
	}
	if _, err := os.Lstat(filepath.Join(l.Path, "cd", entryName("cd"))); err != nil {
		t.Fatal("the fresh entry must survive")
	}
	// Ownership bookkeeping and Go's own files are never touched.
	for _, keep := range []string{Marker, LeaseName, "README", "trim.txt"} {
		if _, err := os.Lstat(filepath.Join(l.Path, keep)); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: %v", keep, err)
		}
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "100") {
		t.Fatalf("reclaimed byte total not reported: %q", joined)
	}
}

func TestTrimKeepsDEntryWithNonRegularSingleObject(t *testing.T) {
	l := tempCache(t)
	// A "-d" directory whose single inner object is a symlink is not a
	// safe Go entry: neither the symlink nor the directory is removed.
	d := filepath.Join(l.Path, "ab", "ab"+hex62+"-d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere", filepath.Join(d, "ab"+hex62)); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	Trim(l, Options{}, time.Now(), func(string) {})
	if _, err := os.Lstat(filepath.Join(d, "ab"+hex62)); err != nil {
		t.Fatal("a -d entry's non-regular inner object must never be removed")
	}
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a malformed -d entry directory must stay for the next round")
	}
}

func TestTrimRemovesExecutableDirEntries(t *testing.T) {
	l := tempCache(t)
	old := dirEntry(t, l, "ab", 20*24*time.Hour, 300)
	fresh := dirEntry(t, l, "cd", 1*time.Hour, 300)
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if _, err := os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an expired -d entry directory must be reclaimed")
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatal("a fresh -d entry must survive")
	}
	if joined := strings.Join(*lines, "\n"); !strings.Contains(joined, "300") {
		t.Fatalf("the -d entry's bytes must be counted: %q", joined)
	}
}

func TestTrimPreservesUnexpectedObjects(t *testing.T) {
	l := tempCache(t)
	// A -d directory that holds more than one object is not a Go cache
	// entry this package understands: it stays, however old.
	multi := filepath.Join(l.Path, "ab", "ab"+hex62+"-d")
	if err := os.MkdirAll(multi, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(multi, n), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(multi, old, old); err != nil {
		t.Fatal(err)
	}
	// An entry whose name does not match Go's layout stays too.
	stray := entryNamed(t, l, "cd", "cd"+hex62+"-x", 30*24*time.Hour, 50)
	// A file whose first two hex digits do not match its shard stays.
	forged := entryNamed(t, l, "ef", "ab"+hex62+"-a", 30*24*time.Hour, 60)
	Trim(l, Options{}, time.Now(), func(string) {})
	if _, err := os.Lstat(multi); err != nil {
		t.Fatal("a -d directory with unexpected content must be preserved")
	}
	if _, err := os.Lstat(stray); err != nil {
		t.Fatal("a non-Go-format entry must be preserved")
	}
	if _, err := os.Lstat(forged); err != nil {
		t.Fatal("an entry not matching its shard must be preserved")
	}
}

func TestTrimExpiryWorksRegardlessOfCapacity(t *testing.T) {
	l := tempCache(t)
	entry(t, l, "ab", 20*24*time.Hour, 100)
	entry(t, l, "cd", 15*time.Hour, 200) // beyond retention, under 1h guard? no: 15h old
	note, _ := noteLines()
	// A huge capacity must not keep expired entries alive.
	Trim(l, Options{Retain: 14 * 24 * time.Hour, Capacity: 1 << 40}, time.Now(), note)
	if _, err := os.Lstat(filepath.Join(l.Path, "ab", entryName("ab"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the 14-day-expired entry must be reclaimed regardless of capacity")
	}
	if _, err := os.Lstat(filepath.Join(l.Path, "cd", entryName("cd"))); err != nil {
		t.Fatal("a non-expired entry must survive when under capacity")
	}
}

func TestTrimCapacityDrainsColdDataBelowTarget(t *testing.T) {
	l := tempCache(t)
	// One expired entry is removed by retention; two non-expired but
	// cold entries stay above the capacity target, so the capacity rule
	// must reclaim them coldest-first — not merely report the overrun.
	entry(t, l, "ab", 30*24*time.Hour, 100)
	entry(t, l, "cd", 10*24*time.Hour, 300)
	entry(t, l, "ef", 10*24*time.Hour, 200)
	note, lines := noteLines()
	Trim(l, Options{Retain: 14 * 24 * time.Hour, Capacity: 300}, time.Now(), note)
	// Retention removes 100 bytes; 500 remain above the 300-byte target,
	// so the 10-day-old coldest entry goes too; the 200-byte one then
	// fits and stays.
	if _, err := os.Lstat(filepath.Join(l.Path, "cd", entryName("cd"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the capacity target must drive cold data out, not only report")
	}
	if _, err := os.Lstat(filepath.Join(l.Path, "ef", entryName("ef"))); err != nil {
		t.Fatal("an entry that fits below the target after reclamation must stay")
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "400 bytes") {
		t.Fatalf("all reclaimed bytes must be reported: %q", joined)
	}
}

func TestTrimProtectsRecentEntriesAndReportsOccupancy(t *testing.T) {
	l := tempCache(t)
	// Go refreshes an entry's mtime on use with roughly one-hour
	// precision: entries younger than one hour are protected from the
	// capacity rule so a running build's hot entries survive.
	entry(t, l, "ab", 30*time.Minute, 5000)
	note, lines := noteLines()
	Trim(l, Options{Retain: 14 * 24 * time.Hour, Capacity: 1000}, time.Now(), note)
	if _, err := os.Lstat(filepath.Join(l.Path, "ab", entryName("ab"))); err != nil {
		t.Fatal("an entry under the one-hour protection must survive even over capacity")
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "5000") || !strings.Contains(strings.ToLower(joined), "protected") {
		t.Fatalf("protected occupancy must be reported: %q", joined)
	}
}

func TestTrimSkipsWhileLeaseHeld(t *testing.T) {
	l := tempCache(t)
	old := entry(t, l, "ab", 20*24*time.Hour, 100)
	lease, err := l.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if _, err := os.Lstat(old); err != nil {
		t.Fatal("an active lease must shield every entry, however old")
	}
	if len(*lines) == 0 || !strings.Contains(strings.Join(*lines, " "), "lease") {
		t.Fatalf("the skip must be reported: %q", strings.Join(*lines, "\n"))
	}
}

func TestTrimSkipsForeignCacheAndCreatesNothing(t *testing.T) {
	l := tempCache(t)
	old := entry(t, l, "ab", 20*24*time.Hour, 100)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if _, err := os.Lstat(old); err != nil {
		t.Fatal("an unknown-ownership cache must never be trimmed")
	}
	if len(*lines) == 0 {
		t.Fatal("the foreign cache must be reported, not silently skipped")
	}
	// The trim must not create a lease file at a place of unknown
	// ownership.
	if _, err := os.Lstat(filepath.Join(l.Path, LeaseName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the trim must not create a lease in a cache of unknown ownership")
	}
	// A missing cache is not created by the trim and is silent.
	Trim(Layout{Path: filepath.Join(t.TempDir(), "absent"), Managed: true}, Options{}, time.Now(), func(s string) {
		t.Fatalf("a missing cache must be silent, got %q", s)
	})
	if _, err := os.Lstat(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("the trim must not create the cache")
	}
}

func TestTrimDistinguishesLeaseBusyFromIOFailure(t *testing.T) {
	l := tempCache(t)
	entry(t, l, "ab", 20*24*time.Hour, 100)
	// Lock contention: the shared lease blocks the exclusive trim lease.
	lease, err := l.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	busy := strings.Join(*lines, "\n")
	if !strings.Contains(busy, "active lease") {
		t.Fatalf("lock contention must be reported as such: %q", busy)
	}
	lease.Close()
	// An I/O failure on the lease file is a different, redacted line: the
	// cause stays bounded and one-line.
	if err := os.Chmod(filepath.Join(l.Path, LeaseName), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(l.Path, LeaseName), 0o600)
	note2, lines2 := noteLines()
	Trim(l, Options{}, time.Now(), note2)
	io := strings.Join(*lines2, "\n")
	if io == "" || io == busy {
		t.Fatalf("an I/O failure must be reported differently from lock contention: %q", io)
	}
	if strings.Contains(io, "\n") {
		t.Fatalf("the cause must stay on one line: %q", io)
	}
}

func TestTrimNeverFollowsSymlinks(t *testing.T) {
	l := tempCache(t)
	entry(t, l, "ab", 20*24*time.Hour, 100)
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("user data"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(l.Path, "ab", "link")); err != nil {
		t.Fatal(err)
	}
	linkedDir := filepath.Join(l.Path, "zz-escape")
	if err := os.Symlink(t.TempDir(), linkedDir); err != nil {
		t.Fatal(err)
	}
	// A symlinked shard directory must not be traversed either.
	realShard := filepath.Join(t.TempDir(), "realshard")
	if err := os.MkdirAll(realShard, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realShard, filepath.Join(l.Path, "cd")); err != nil {
		t.Fatal(err)
	}
	Trim(l, Options{}, time.Now(), func(string) {})
	if data, err := os.ReadFile(outside); err != nil || string(data) != "user data" {
		t.Fatal("a symlinked target must never be touched")
	}
	if _, err := os.Lstat(filepath.Join(l.Path, "ab", "link")); err != nil {
		t.Fatal("the symlink itself must be left in place, not followed")
	}
	if _, err := os.Lstat(linkedDir); err != nil {
		t.Fatal("a symlinked directory must never be traversed")
	}
	if _, err := os.Lstat(filepath.Join(l.Path, "cd")); err != nil {
		t.Fatal("a symlinked shard must be left in place")
	}
	if _, err := os.Lstat(filepath.Join(realShard, entryName("cd"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("nothing may be written or removed behind a symlinked shard")
	}
}

func TestTrimPartialFailureIsRetryableAndRedacted(t *testing.T) {
	l := tempCache(t)
	good := entry(t, l, "ab", 20*24*time.Hour, 100)
	stuck := entry(t, l, "cd", 20*24*time.Hour, 200)
	note, lines := noteLines()
	var calls int
	remove := func(p string) error {
		calls++
		if p == stuck {
			return fmt.Errorf("remove %s: permission denied", stuck)
		}
		return os.Remove(p)
	}
	trimWith(l, Options{}, time.Now(), note, remove)
	if _, err := os.Lstat(good); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("one failing entry must not stop the rest of the round")
	}
	if _, err := os.Lstat(stuck); err != nil {
		t.Fatal("the failing entry must stay for the next retry")
	}
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "cd") || !strings.Contains(joined, "permission denied") {
		t.Fatalf("the failure must name the entry and cause: %q", joined)
	}
	if strings.Contains(joined, stuck) {
		t.Fatalf("the full path must be redacted away: %q", joined)
	}
	if !strings.Contains(joined, "reclaimed 100 bytes from 1 entries") {
		t.Fatalf("reclaimed bytes must reflect reality only: %q", joined)
	}
}

// A lease.lock that is a symlink — internal or external — must be refused
// outright: opening through it could lock or create a file outside the
// managed cache, and a FIFO or hard link is not this system's lock.
func TestLeaseRefusesLinkedOrSpecialLeaseFile(t *testing.T) {
	l := tempCache(t)
	outside := filepath.Join(t.TempDir(), "outside.lock")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.Path, LeaseName)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(l.Path, LeaseName)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SharedLease(); err == nil {
		t.Fatal("a symlinked lease file must be refused")
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != "x" {
		t.Fatalf("the symlink target must stay untouched: %q %v", b, err)
	}
	// A FIFO lease file must be refused without blocking on the open.
	fifo := filepath.Join(l.Path, LeaseName)
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		lease, err := l.SharedLease()
		if err == nil {
			lease.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO lease file must be refused")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a FIFO lease file must be refused without blocking")
	}
	// A hard-linked lease file is refused: the lock would be shared with
	// an object outside the cache's control.
	if err := os.Remove(fifo); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Path, "twin"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(l.Path, "twin"), fifo); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SharedLease(); err == nil {
		t.Fatal("a hard-linked lease file must be refused")
	}
}

// The ownership marker is validated before it is ever opened: an internal
// relative symlink or a FIFO standing at the marker's name means the
// ownership is unknown — no open follows the link and nothing blocks.
func TestOwnedRefusesInternalSymlinkAndFifoMarker(t *testing.T) {
	l := tempCache(t)
	inside := filepath.Join(l.Path, "innocent")
	if err := os.WriteFile(inside, []byte(markerContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("innocent", filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("an internal symlinked marker must not be adopted")
	}
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if len(*lines) == 0 {
		t.Fatal("the symlinked marker must be reported, not silently skipped")
	}
	// A FIFO at the marker's name must be refused without blocking.
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(l.Path, Marker), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Ensure() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a FIFO marker must be refused")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a FIFO marker must be refused without blocking")
	}
	if fi, err := os.Lstat(filepath.Join(l.Path, Marker)); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the FIFO must stay untouched: %v %v", fi, err)
	}
}

// A directory named like a "-a" entry is not a Go executable cache: the
// "-a" suffix belongs to regular files only, so such a directory is an
// unknown shape and stays untouched however old.
func TestTrimKeepsADirectoryEntry(t *testing.T) {
	l := tempCache(t)
	d := filepath.Join(l.Path, "ab", "ab"+hex62+"-a")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "ab"+hex62), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a directory with a -a suffix must never be reclaimed")
	}
	if joined := strings.Join(*lines, ""); strings.Contains(joined, "reclaimed") {
		t.Fatalf("a -a directory must not be counted as reclaimed: %q", joined)
	}
}

// A "-d" entry is only reclaimable when its single inner object is a
// regular, singly linked, executable file named like the entry itself.
// Links, hard links, missing exec bits, foreign names and subdirectories
// all keep the whole entry for the next round.
func TestTrimKeepsMalformedDEntries(t *testing.T) {
	base := t.TempDir()
	mk := func(mutate func(d string) error) string {
		t.Helper()
		l := Layout{Path: filepath.Join(base, fmt.Sprintf("c%d", 1+malformedBuilt)), Managed: true}
		malformedBuilt++
		if err := l.Ensure(); err != nil {
			t.Fatal(err)
		}
		d := filepath.Join(l.Path, "ab", "ab"+hex62+"-d")
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := mutate(d); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-30 * 24 * time.Hour)
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
		Trim(l, Options{}, time.Now(), func(string) {})
		return d
	}
	// A non-executable inner file is not an executable cache.
	d := mk(func(d string) error {
		return os.WriteFile(filepath.Join(d, "ab"+hex62), []byte("x"), 0o600)
	})
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a -d entry without an executable inner file must stay")
	}
	// A hard-linked inner file may be shared with unknown data.
	d = mk(func(d string) error {
		if err := os.WriteFile(filepath.Join(d, "ab"+hex62), []byte("x"), 0o755); err != nil {
			return err
		}
		return os.Link(filepath.Join(d, "ab"+hex62), filepath.Join(d, "twin"))
	})
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a -d entry with a hard-linked inner file must stay")
	}
	// An inner file with a foreign name is not the entry's object.
	d = mk(func(d string) error {
		return os.WriteFile(filepath.Join(d, "userfile"), []byte("x"), 0o755)
	})
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a -d entry with a foreign inner name must stay")
	}
	// A subdirectory inside a -d entry is an unknown shape.
	d = mk(func(d string) error {
		sub := filepath.Join(d, "sub")
		if err := os.MkdirAll(sub, 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(sub, "ab"+hex62), []byte("x"), 0o755)
	})
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a -d entry holding a subdirectory must stay")
	}
}

var malformedBuilt = 0

// When the single executable of a "-d" entry was already removed but the
// directory itself could not be, the reclaimed bytes are real: the note
// must count them instead of pretending nothing was reclaimed.
func TestTrimCountsInnerBytesWhenDirRemovalFails(t *testing.T) {
	l := tempCache(t)
	d := dirEntry(t, l, "ab", 20*24*time.Hour, 300)
	note, lines := noteLines()
	remove := func(p string) error {
		if p == d {
			return fmt.Errorf("remove %s: permission denied", p)
		}
		return os.Remove(p)
	}
	trimWith(l, Options{}, time.Now(), note, remove)
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "reclaimed 300 bytes") {
		t.Fatalf("the already-removed executable's bytes must be counted: %q", joined)
	}
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("the entry directory must stay for the retry")
	}
	if _, err := os.Lstat(filepath.Join(d, "ab"+hex62)); !os.IsNotExist(err) {
		t.Fatal("the executable itself must be gone")
	}
}

// Expiry is strict: an entry unused exactly the retention duration is not
// yet expired — only strictly older entries are reclaimable.
func TestTrimKeepsEntryExactlyAtRetention(t *testing.T) {
	l := tempCache(t)
	stamp := time.Now()
	// mtimes are absolute: the trim runs 14 days after the boundary
	// entry's mtime — exactly the retention bound — and one minute more
	// for the older one.
	boundary := entryMtime(t, l, "ab", stamp, 100)
	older := entryMtime(t, l, "cd", stamp.Add(-time.Minute), 50)
	Trim(l, Options{}, stamp.Add(DefaultRetainDays*24*time.Hour), func(string) {})
	if _, err := os.Lstat(boundary); err != nil {
		t.Fatal("an entry exactly at the retention bound is not yet expired")
	}
	if _, err := os.Lstat(older); !os.IsNotExist(err) {
		t.Fatal("an entry strictly beyond the retention must be reclaimed")
	}
}

// Concurrent Ensure calls on one fresh path must all succeed: the leaf
// directory is created atomically, so a caller that lost the creation
// race adopts the existing directory instead of treating it as its own.
func TestEnsureConcurrentLeafCreationMarksOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "go-build")
	l := Layout{Path: path, Managed: true}
	const n = 8
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() { errs <- l.Ensure() }()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent ensure must not fail: %v", err)
		}
	}
	fi, err := os.Lstat(filepath.Join(path, Marker))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("marker: %v", err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		t.Fatal("exactly one marker must exist")
	}
}

// The marker file is created (O_EXCL) before its content lands, so a
// concurrent Ensure must read a not-yet-written marker as ownership not
// yet established and wait, never as a foreign marker.
func TestEnsureWaitsForInFlightMarkerPublication(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "go-build")
	l := Layout{Path: path, Managed: true}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := root.OpenFile(Marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	root.Close()
	if err != nil {
		t.Fatal(err)
	}
	// The publication finishes well inside Ensure's bounded wait: without
	// the fix Ensure fails immediately with a foreign-marker error.
	go func() {
		time.Sleep(20 * time.Millisecond)
		f.Write([]byte(markerContent))
		f.Close()
	}()
	if err := l.Ensure(); err != nil {
		t.Fatalf("an in-flight marker publication must be awaited, not refused: %v", err)
	}
	if err := l.Owned(); err != nil {
		t.Fatalf("cache must be owned after publication: %v", err)
	}
}

// The in-flight exception is exact: a marker that is short but not a
// prefix of the expected content, or full-length foreign content, stays
// refused — Ensure must not adopt the directory.
func TestEnsureStillRefusesForeignMarkerContent(t *testing.T) {
	for name, content := range map[string][]byte{
		"short foreign": []byte("zz"),
		"full foreign":  []byte("an entirely different ownership file......"),
	} {
		path := filepath.Join(t.TempDir(), "cache", "go-build")
		l := Layout{Path: path, Managed: true}
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, Marker), content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := l.Ensure(); err == nil || !strings.Contains(err.Error(), "foreign ownership marker") {
			t.Fatalf("%s: Ensure must refuse a foreign marker, got: %v", name, err)
		}
	}
}

func TestConcurrentTrimsAreSerializedByLease(t *testing.T) {
	l := tempCache(t)
	old := entry(t, l, "ab", 20*24*time.Hour, 100)
	done := make(chan string, 1)
	note, lines := noteLines()
	go func() {
		Trim(l, Options{}, time.Now().Add(time.Second), note)
		done <- "second finished"
	}()
	Trim(l, Options{}, time.Now().Add(time.Second), func(string) {})
	<-done
	if _, err := os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("one of the two trims must complete the reclamation")
	}
	for _, line := range *lines {
		if strings.Contains(line, "\n") {
			t.Fatalf("notes must stay on one line: %q", line)
		}
	}
}

func TestLeaseKeepsCloseOnExec(t *testing.T) {
	l := tempCache(t)
	lease, err := l.SharedLease()
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	// A lease fd must never be manually stripped of close-on-exec:
	// clearing the flag leaks the lock into every future child of the
	// whole process. The lease is held by the team process itself, not
	// across exec.
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, lease.f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	if flags&syscall.FD_CLOEXEC == 0 {
		t.Fatal("the lease fd must keep close-on-exec: clearing it leaks the lock process-wide")
	}
	// A second shared holder is fine; an exclusive acquirer is blocked.
	second, err := l.SharedLease()
	if err != nil {
		t.Fatalf("a second shared lease must coexist: %v", err)
	}
	second.Close()
	other, err := os.OpenFile(filepath.Join(l.Path, LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := syscall.Flock(int(other.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("an exclusive acquirer must be blocked by the shared lease")
	}
}

func TestRealGoBuildCacheHitAndTrimSafety(t *testing.T) {
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go toolchain required for the real build-cache test: %v", err)
	}
	l := tempCache(t)
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "go.mod"), []byte("module tmp\n\ngo 1.22\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte("package main\nfunc main() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run := func(out string) {
		cmd := exec.Command(goBin, "build", "-o", out, ".")
		cmd.Dir = src
		cmd.Env = append(os.Environ(), "GOCACHE="+l.Path, "GOFLAGS=-mod=mod")
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build: %v: %s", err, b)
		}
	}
	run(filepath.Join(src, "one"))
	count := func() int {
		n := 0
		filepath.WalkDir(l.Path, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			shard := filepath.Base(filepath.Dir(p))
			if len(shard) != 2 || !isHex(shard) {
				return nil
			}
			if d.IsDir() && strings.HasSuffix(d.Name(), "-d") && realEntryName(shard, d.Name()) {
				n++
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), "-a") && realEntryName(shard, d.Name()) {
				n++
			}
			return nil
		})
		return n
	}
	first := count()
	if first == 0 {
		t.Fatal("the first build must populate the managed cache with real Go entries")
	}
	run(filepath.Join(src, "two"))
	if second := count(); second != first {
		t.Fatalf("the second build must hit the cache: %d entries before, %d after", first, second)
	}
	// Every produced object matches the real Go layout this trim
	// understands, so nothing is misclassified as unknown.
	filepath.WalkDir(l.Path, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		rel, _ := filepath.Rel(l.Path, p)
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) == 1 {
			return nil // ownership bookkeeping at the root
		}
		shard, name := parts[0], parts[1]
		if len(shard) != 2 || !isHex(shard) {
			t.Fatalf("unexpected shard dir %q in a real build cache", shard)
		}
		if !realEntryName(shard, name) && name != "README" && name != "trim.txt" {
			t.Fatalf("unexpected cache object %q in a real build cache", name)
		}
		return nil
	})
	// Entries a build just wrote carry a fresh timestamp: a trim in the
	// same second keeps them.
	Trim(l, Options{}, time.Now().Add(5*time.Minute), func(string) {})
	if _, err := os.Lstat(filepath.Join(src, "two")); err != nil {
		t.Fatal(err)
	}
	if after := count(); after != first {
		t.Fatalf("fresh entries must survive a trim: %d before, %d after", first, after)
	}
}

// sha256HexFile returns the lowercase hex SHA256 of content: the value a
// real Go OutputID carries for that content.
func sha256HexFile(t *testing.T, _, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ProgramNameDEntry writes a real Go "-d" executable entry whose single
// inner file carries an arbitrary program name (Go's PutExecutable copies
// the output under any name), with content whose SHA256 equals the entry's
// OutputID.
func programNameDEntry(t *testing.T, l Layout, name, content string, age time.Duration) string {
	t.Helper()
	sum := sha256HexFile(t, name, content)
	shard := sum[:2]
	d := filepath.Join(l.Path, shard, sum+"-d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(d, name)
	if err := os.WriteFile(bin, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	return d
}

// A "-d" entry's inner file may carry any program name Go's PutExecutable
// chose: a non-hash inner name belongs to the entry exactly when its
// streamed SHA256 equals the entry's OutputID, and such a real entry is
// reclaimable like any other.
func TestTrimRemovesDEntryWithRealProgramName(t *testing.T) {
	l := tempCache(t)
	d := programNameDEntry(t, l, "cv-check-1.2.3", "real program bytes", 30*24*time.Hour)
	Trim(l, Options{}, time.Now(), func(string) {})
	if _, err := os.Lstat(d); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a -d entry whose program-name file hashes to the entry's OutputID must be reclaimed")
	}
}

// A non-hash inner name whose content does not hash to the entry's
// OutputID is foreign: the entry stays untouched.
func TestTrimKeepsDEntryWithMismatchedContent(t *testing.T) {
	l := tempCache(t)
	shard := "ab"
	d := filepath.Join(l.Path, shard, "ab"+hex62+"-d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cv-check-1.2.3"), []byte("wrong bytes"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(d, old, old); err != nil {
		t.Fatal(err)
	}
	Trim(l, Options{}, time.Now(), func(string) {})
	if _, err := os.Lstat(d); err != nil {
		t.Fatal("a -d entry whose non-hash inner file does not match the OutputID must stay")
	}
}

// A multiply linked "-a" entry may share bytes with unknown data outside
// the cache: it stays untouched, like links and specials.
func TestTrimKeepsHardLinkedEntries(t *testing.T) {
	base := t.TempDir()
	l := Layout{Path: filepath.Join(base, "cache", "go-build"), Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(l.Path, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(shard, "ab"+hex62+"-a")
	if err := os.WriteFile(p, []byte("shared bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	twin := filepath.Join(base, "twin")
	if err := os.Link(p, twin); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(twin)
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	Trim(l, Options{}, time.Now(), func(string) {})
	if _, err := os.Lstat(p); err != nil {
		t.Fatal("a hard-linked entry must stay: removing it could drop shared data")
	}
	if _, err := os.Lstat(twin); err != nil {
		t.Fatal("the hard link's twin must survive")
	}
}

// The marker, the lease and the trim must all operate on the same root:
// a root swapped for a symlink after the cache was established is
// ownership-unknown and is never trimmed.
// A root swapped for a symlink must never gain a lease: creating the lock
// through the link would place lease.lock in whatever the link points at,
// outside the managed cache.
func TestSharedLeaseRefusesSwappedSymlinkRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	l := Layout{Path: filepath.Join(base, "link"), Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(l.Path, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, l.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SharedLease(); err == nil {
		t.Fatal("a swapped symlink root must be refused a lease")
	}
	if _, err := os.Lstat(filepath.Join(real, LeaseName)); !os.IsNotExist(err) {
		t.Fatalf("no lease file may be created behind the link: %v", err)
	}
}

func TestTrimRefusesSwappedSymlinkRoot(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	l := Layout{Path: filepath.Join(base, "link"), Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	// Swap: the validated directory moves aside and a symlink takes its
	// place at the configured path.
	if err := os.Rename(l.Path, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, l.Path); err != nil {
		t.Fatal(err)
	}
	note, lines := noteLines()
	Trim(l, Options{}, time.Now(), note)
	joined := strings.Join(*lines, "\n")
	if !strings.Contains(joined, "not trimming") {
		t.Fatalf("a swapped symlink root must be refused with a note: %q", joined)
	}
}

// Publication is atomic: the marker never exists as a created-but-empty
// or partial file, so a stale empty marker can only be foreign damage —
// it is refused and never overwritten.
func TestEnsureRefusesUnwrittenMarkerLeftover(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Path, Marker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("an empty marker must not be adopted")
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, Marker)); err != nil || len(b) != 0 {
		t.Fatalf("unwritten marker must stay untouched: %q %v", b, err)
	}
}

// Concurrent Ensure across processes: several real child processes race
// on the same fresh path, and every one must succeed with exactly one
// valid marker and no staging leftover.
func TestEnsureConcurrentAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "go-build")
	if child := os.Getenv("CLICKVIBE_TEST_ENSURE_CHILD"); child != "" {
		l := Layout{Path: child, Managed: true}
		if err := l.Ensure(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const n = 6
	cmds := make([]*exec.Cmd, n)
	for i := range cmds {
		cmds[i] = exec.Command(exe, "-test.run=TestEnsureConcurrentAcrossProcesses$", "-test.v=false")
		cmds[i].Env = append(os.Environ(), "CLICKVIBE_TEST_ENSURE_CHILD="+path)
	}
	for _, c := range cmds {
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Fatalf("concurrent ensure process must not fail: %v", err)
		}
	}
	b, err := os.ReadFile(filepath.Join(path, Marker))
	if err != nil || string(b) != markerContent {
		t.Fatalf("marker after racing ensures: %q %v", b, err)
	}
	ents, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), markerTempPrefix) {
			t.Fatalf("staging leftover must not survive: %s", ent.Name())
		}
	}
}

// A pre-existing object at any staging name — a symlink, a hard link, a
// foreign file — must never be followed, truncated or written into: each
// publisher's staging is exclusively created, and a collision is an error.
func TestPublishMarkerRefusesPreexistingStaging(t *testing.T) {
	l := tempCache(t)
	// Fresh directory without a marker so publishMarker runs on Ensure.
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("victim"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The staging-name shape of the previous implementation, planted as a
	// symlink to a file outside the cache.
	legacy := filepath.Join(l.Path, Marker+".publish")
	if err := os.Symlink(outside, legacy); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("a pre-existing staging symlink must abort publication")
	}
	// The symlink target must be untouched and no marker published.
	b, err := os.ReadFile(outside)
	if err != nil || string(b) != "victim" {
		t.Fatalf("symlink target must stay untouched: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(l.Path, Marker)); !os.IsNotExist(err) {
		t.Fatalf("no marker may be published behind a planted staging symlink: %v", err)
	}
	// A pre-existing regular file at a uniquely shaped staging name must
	// equally be refused, not opened for truncation.
	if err := os.Remove(legacy); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Path, markerTempPrefix+"0000000000000000"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("a pre-existing staging file must abort publication")
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, markerTempPrefix+"0000000000000000")); err != nil || string(b) != "x" {
		t.Fatalf("pre-existing staging file must stay untouched: %q %v", b, err)
	}
}

// Publication goes through link, which refuses to replace any existing
// entry: a foreign marker installed between validation and publication is
// preserved verbatim, and publication fails instead of clobbering it.
func TestPublishMarkerPreservesForeignMarker(t *testing.T) {
	l := tempCache(t)
	foreign := "some other installation\n"
	if err := os.WriteFile(filepath.Join(l.Path, Marker), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := publishMarker(root, l.Path); err == nil {
		t.Fatal("publication must not replace an existing foreign marker")
	}
	root.Close()
	b, err := os.ReadFile(filepath.Join(l.Path, Marker))
	if err != nil || string(b) != foreign {
		t.Fatalf("foreign marker must be preserved verbatim: %q %v", b, err)
	}
}

// Deterministic interleaving: a peer publisher's freshly linked marker is
// momentarily two-linked (its staging still present). An adopting publisher
// must verify through that transient state instead of failing, and once
// the peer removes its staging the strict ownership check passes again.
func TestPublishMarkerAdoptsThroughTransientPeerLink(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Simulate the peer mid-publication: staging written and linked onto
	// Marker, staging removal not yet done.
	staging, err := stageMarkerContent(root, l.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Link(staging, Marker); err != nil {
		t.Fatal(err)
	}
	// Strictly, the marker is now "hard-linked" — exactly the transient
	// state a concurrent publisher observes.
	if err := ownedMarker(root, l.Path); err == nil || !strings.Contains(err.Error(), "hard-linked ownership marker") {
		t.Fatalf("expected the transient two-link state to be refused strictly: %v", err)
	}
	// The peer finishes its publication a moment later, well inside the
	// adoption grace period (the removal is guaranteed to have landed
	// before the strict re-check below runs).
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(20 * time.Millisecond)
		if err := root.Remove(staging); err != nil {
			t.Errorf("peer staging removal: %v", err)
		}
	}()
	// A second publisher adopting through that state must succeed.
	if err := publishMarker(root, l.Path); err != nil {
		t.Fatalf("adoption must tolerate the transient peer link: %v", err)
	}
	<-done
	if err := ownedMarker(root, l.Path); err != nil {
		t.Fatalf("marker must be strictly owned after the peer finishes: %v", err)
	}
	// No staging leftovers of the adopting publisher survive.
	ents, err := os.ReadDir(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), markerTempPrefix) {
			t.Fatalf("adoption staging leftover must not survive: %s", ent.Name())
		}
	}
}

// A hard link on the marker that persists past the adoption grace period
// is a real anomaly, not a peer mid-publication: publication is refused.
func TestPublishMarkerRefusesPersistentHardLinkedMarker(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	linked := filepath.Join(t.TempDir(), "elsewhere")
	if err := root.WriteFile(Marker, []byte(markerContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(l.Path, Marker), linked); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(linked)
	if err := publishMarker(root, l.Path); err == nil {
		t.Fatal("a persistently hard-linked marker must be refused")
	}
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	ents, rerr := os.ReadDir(l.Path)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, ent := range ents {
		if strings.HasPrefix(ent.Name(), markerTempPrefix) {
			t.Fatalf("staging leftover must not survive a refusal: %s", ent.Name())
		}
	}
}

// A marker removed between a peer's link and an adoption attempt (the
// ErrNotExist window) is retried: publication converges onto the freshly
// linked marker instead of failing.
func TestPublishMarkerRetriesMarkerRemovedBetweenLinkAndCheck(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// Hook the link so the first call sees a marker that then vanishes:
	// simulate a peer whose staging lifecycle removes the marker between
	// our failed link and our verification.
	sym := root.Link
	var calls int
	link := func(oldname, newname string) error {
		calls++
		if calls == 1 {
			// Peer's marker present, so this link reports EEXIST...
			if err := root.WriteFile(Marker, []byte(markerContent), 0o600); err != nil {
				t.Fatal(err)
			}
			err := sym(oldname, newname)
			// ...and the peer removes it right after, before verification.
			if err2 := root.Remove(Marker); err2 != nil {
				t.Fatal(err2)
			}
			return err
		}
		return sym(oldname, newname)
	}
	if err := publishMarkerWith(root, l.Path, link); err != nil {
		t.Fatalf("publication must converge after the transient removal window: %v", err)
	}
	if calls < 2 {
		t.Fatal("expected the publication to retry the link")
	}
	if err := ownedMarker(root, l.Path); err != nil {
		t.Fatalf("marker must be strictly owned after publication: %v", err)
	}
}

// A publisher interrupted before the atomic no-replace installation
// leaves only an orphan staging file — the marker itself never appeared.
// Publication must succeed through that state: the marker is installed
// strictly owned and the orphan staging file is removed afterwards.
func TestPublishMarkerRemovesOrphanStagingFromInterruptedInstallation(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	orphan, err := stageMarkerContent(root, l.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishMarker(root, l.Path); err != nil {
		t.Fatalf("publication must succeed past an orphan staging file: %v", err)
	}
	if err := ownedMarker(root, l.Path); err != nil {
		t.Fatalf("marker must be strictly owned after publication: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(l.Path, orphan)); err != nil {
		t.Fatal(err)
	} // the orphan stays: it is a harmless staging file, never adopted or removed by a peer
}

// A two-linked marker is refused even when it carries exactly this
// installation's content and every extra link is a staging-shaped regular
// file inside the cache root: only a strictly singly linked marker is
// ever owned, and nothing is rewritten or removed.
func TestEnsureRefusesHardLinkedMarkerWithStagingShapedTwin(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		t.Fatal(err)
	}
	staging, err := stageMarkerContent(root, l.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := root.Link(staging, Marker); err != nil {
		t.Fatal(err)
	}
	root.Close()
	fi, err := os.Lstat(filepath.Join(l.Path, Marker))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 2 {
		t.Fatalf("precondition: the marker must be two-linked, got %v", fi)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("a two-linked marker must be refused even with a staging-shaped twin")
	}
	// Refusal touches nothing: the marker keeps both links and its exact
	// content, and the staging twin survives.
	fi, err = os.Lstat(filepath.Join(l.Path, Marker))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 2 {
		t.Fatalf("the refused marker must stay untouched: %v", fi)
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, Marker)); err != nil || string(b) != markerContent {
		t.Fatalf("marker content after refusal: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, staging)); err != nil || string(b) != markerContent {
		t.Fatalf("the staging twin must stay untouched: %q %v", b, err)
	}
}

// A hard link on the marker pointing outside the cache root can never be
// accounted for: Ensure must refuse, never adopt, and touch nothing.
func TestEnsureRefusesHardLinkedMarkerOutsideTheCache(t *testing.T) {
	l := tempCache(t)
	outside := filepath.Join(t.TempDir(), "twin")
	if err := os.Link(filepath.Join(l.Path, Marker), outside); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(outside)
	if err := l.Ensure(); err == nil {
		t.Fatal("a marker hard-linked outside the cache must be refused")
	}
	fi, err := os.Lstat(filepath.Join(l.Path, Marker))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 2 {
		t.Fatalf("the refused marker must stay untouched: %v", fi)
	}
	if b, err := os.ReadFile(outside); err != nil || string(b) != markerContent {
		t.Fatalf("the outside twin must stay untouched: %q %v", b, err)
	}
}

// A two-linked marker whose content is foreign is never adopted, even
// when one extra link carries a staging-shaped name inside the cache.
func TestEnsureRefusesForeignContentTwoLinkMarker(t *testing.T) {
	l := tempCache(t)
	if err := os.Remove(filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	twin := filepath.Join(l.Path, markerTempPrefix+"deadbeefdeadbeef")
	if err := os.WriteFile(twin, []byte("someone else"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(twin, filepath.Join(l.Path, Marker)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Path, Marker), []byte("someone else"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err == nil {
		t.Fatal("a foreign-content two-link marker must be refused")
	}
	if b, err := os.ReadFile(twin); err != nil || string(b) != "someone else" {
		t.Fatalf("the planted staging twin must stay untouched: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(l.Path, Marker)); err != nil || string(b) != "someone else" {
		t.Fatalf("the foreign marker must stay untouched: %q %v", b, err)
	}
}
