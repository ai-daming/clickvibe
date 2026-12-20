package node

// Runner-side wiring of the managed Go build cache: the capacity and
// retention parameters are validated at load, the periodic sweep trims the
// configured or default cache under its lease, and the configured cache
// path reaches the team child process through the environment.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Real Go build cache entry names for the ab and cd shards.
const (
	entryAb = "ab" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcd" + "-a"
	entryCd = "ab" + "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210" + "-a"
)

func TestValidateCacheOptions(t *testing.T) {
	c := Config{Server: "http://127.0.0.1:8787", Runtime: t.TempDir(),
		Models: p.Models{Lead: []string{"l"}, Worker: []string{"w"}, Reviewer: []string{"r"}}}
	c.GoCacheMaxMB = -1
	if err := c.Validate(); err == nil {
		t.Fatal("a negative capacity must be rejected at load")
	}
	c.GoCacheMaxMB = 0
	c.GoCacheRetainDays = -1
	if err := c.Validate(); err == nil {
		t.Fatal("a negative retention must be rejected at load")
	}
	c.GoCacheRetainDays = 0
	c.GoBuildCache = "relative/path"
	if err := c.Validate(); err == nil {
		t.Fatal("a configured cache path must be absolute")
	}
}

func TestTrimGoBuildCacheReclaimsExpired(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache") // a fresh, unadopted root
	t.Setenv("GOCACHE", "")
	// Ownership first: the trim only runs on this install's marked cache.
	l, err := resolveCacheLayout(Config{GoBuildCache: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	// Real Go entry names: 64 lowercase hex digits whose first two match
	// the shard, with the -a suffix.
	old := filepath.Join(shard, entryAb)
	if err := os.WriteFile(old, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	fresh := filepath.Join(shard, entryCd)
	if err := os.WriteFile(fresh, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var notes []string
	trimGoBuildCache(Config{GoBuildCache: dir, GoCacheRetainDays: 14, GoCacheMaxMB: 10 * 1024}, time.Now(), func(s string) { notes = append(notes, s) })
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatal("the 30-day-unused entry must be reclaimed")
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatal("the fresh entry must survive")
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "300") {
		t.Fatalf("the reclaimed amount must be reported: %q", joined)
	}
}

func TestTrimGoBuildCacheSkipsForeignAndMissing(t *testing.T) {
	t.Setenv("GOCACHE", "")
	dir := t.TempDir() // no marker: never trimmed
	shard := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(shard, "ab")
	if err := os.WriteFile(old, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var notes []string
	trimGoBuildCache(Config{GoBuildCache: dir}, time.Now(), func(s string) { notes = append(notes, s) })
	if _, err := os.Lstat(old); err != nil {
		t.Fatal("a foreign cache must never be trimmed")
	}
	if len(notes) == 0 {
		t.Fatal("the skip must be reported")
	}
	// A missing cache is not created by the trim and is silent.
	trimGoBuildCache(Config{GoBuildCache: filepath.Join(t.TempDir(), "absent")}, time.Now(), func(s string) {
		t.Fatalf("a missing cache must be silent, got %q", s)
	})
}

// The cache path travels to team children through the run context — the
// single funnel for resident claims, -once runs and hidden children — so
// Serve never mutates the whole process environment.
func TestCacheContextCarriesConfiguredPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	// Without configuration the install default is injected and managed,
	// resolved under the isolated home.
	ctx := withCacheContext(context.Background(), Config{})
	layout, err := gocache.Resolve("", gocache.FromContext(ctx))
	if err != nil || !layout.Managed {
		t.Fatalf("the injected default cache must be managed: %v %+v", err, layout)
	}
	if !strings.HasPrefix(layout.Path, home) {
		t.Fatalf("the default cache must resolve under the isolated home, got %q", layout.Path)
	}
	cfg := filepath.Join(t.TempDir(), "cache", "go-build")
	ctx = withCacheContext(context.Background(), Config{GoBuildCache: cfg})
	if got := gocache.FromContext(ctx); got != cfg {
		t.Fatalf("the configured cache must reach the run context, got %q", got)
	}
}

// An inherited GOCACHE is user property: the runner's trim must skip a
// cache the environment already claims, by the same resolve rule the team
// uses.
func TestTrimGoBuildCacheSkipsWhenGOCACHEPointsAtCache(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache") // the cache root itself must not pre-exist
	l, err := resolveCacheLayout(Config{GoBuildCache: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(shard, "ab")
	if err := os.WriteFile(old, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", dir)
	var notes []string
	trimGoBuildCache(Config{GoBuildCache: dir}, time.Now(), func(s string) { notes = append(notes, s) })
	if _, err := os.Lstat(old); err != nil {
		t.Fatal("a cache the environment GOCACHE claims must never be trimmed")
	}
	if len(notes) == 0 {
		t.Fatal("the skip must be reported")
	}
}

// A team that died without cleanup can leave stray member sessions that
// still build against the managed cache. The trim reuses the sweep's
// facts — the spool lock and the recorded session groups — and skips
// while any claim is live, locked or within its startup grace.
func TestTrimSkippedWhileClaimLockHeld(t *testing.T) {
	t.Setenv("GOCACHE", "")
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("ab", 24)) // a 48-hex claim name
	if err := os.MkdirAll(claim, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := Lock(filepath.Join(claim, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	dir := filepath.Join(t.TempDir(), "cache")
	l, err := resolveCacheLayout(Config{GoBuildCache: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(shard, entryAb)
	if err := os.WriteFile(old, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(old, past, past); err != nil {
		t.Fatal(err)
	}
	var notes []string
	trimGoBuildCache(Config{Runtime: runtime, GoBuildCache: dir}, time.Now(), func(s string) { notes = append(notes, s) })
	if _, err := os.Lstat(old); err != nil {
		t.Fatal("a locked claim's cache entries must never be trimmed")
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "skipped") {
		t.Fatalf("the skip must be reported: %q", joined)
	}
}

// A crashed team's recorded session groups are the sweep's session facts:
// while a stray group is still alive the cache must not be trimmed, even
// though the spool lock is free.
func TestTrimSkippedWhileStraySessionLive(t *testing.T) {
	t.Setenv("GOCACHE", "")
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("cd", 24))
	if err := os.MkdirAll(claim, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claim, "spool.lock"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(claim, old, old); err != nil {
		t.Fatal(err)
	}
	// The stray group is this test's own process group — alive by the
	// sweep's groupAlive fact — and the start marker is injected so the
	// record matches without needing ps inside the sandbox.
	pgid := syscall.Getpgrp()
	if err := os.WriteFile(filepath.Join(claim, p.SessionsFile), []byte(p.FormatSessionRecord(pgid, "started-marker")), 0o600); err != nil {
		t.Fatal(err)
	}
	// The session record's write refreshed the claim's mtime: restore the
	// old one so the grace bound is genuinely passed.
	if err := os.Chtimes(claim, old, old); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "cache")
	l, err := resolveCacheLayout(Config{GoBuildCache: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	shard := filepath.Join(dir, "ab")
	if err := os.MkdirAll(shard, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(shard, entryAb)
	if err := os.WriteFile(entry, make([]byte, 300), 0o600); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(entry, past, past); err != nil {
		t.Fatal(err)
	}
	var notes []string
	cfg := Config{Runtime: runtime, GoBuildCache: dir}
	now := time.Now()
	if !cacheInUseWith(cfg, now, func(s string) { notes = append(notes, s) },
		func(int) (string, error) { return "started-marker", nil }) {
		t.Fatal("a live recorded session group must make the cache busy")
	}
	if joined := strings.Join(notes, "\n"); !strings.Contains(joined, "stray session") {
		t.Fatalf("the stray session must be reported: %q", joined)
	}
	if _, err := os.Lstat(entry); err != nil {
		t.Fatal("a stray session's cache entries must never be trimmed")
	}
}

// A cache the runner cannot even stat is not silently skipped: the cause
// is reported redacted, without disclosing the cache path.
func TestTrimNotesStatFailure(t *testing.T) {
	t.Setenv("GOCACHE", "")
	base := t.TempDir()
	dir := filepath.Join(base, "cache", "go-build")
	if err := os.MkdirAll(filepath.Join(base, "cache"), 0o000); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(base, "cache"), 0o700)
	var notes []string
	trimGoBuildCache(Config{GoBuildCache: dir}, time.Now(), func(s string) { notes = append(notes, s) })
	joined := strings.Join(notes, "\n")
	if joined == "" {
		t.Fatal("a stat failure must be reported, not silently skipped")
	}
	if strings.Contains(joined, dir) {
		t.Fatalf("the cache path must not leak into the note: %q", joined)
	}
}

// A claim's session record file is only a fact when it is a plain,
// readable, well-formed file: a symlinked file is never read through its
// link, a FIFO never blocks, an unreadable or corrupt file with mixed bad
// lines counts as live, and the note never discloses the claim's path.
func TestTrimSkipsSuspiciousSessionFiles(t *testing.T) {
	t.Setenv("GOCACHE", "")
	old := time.Now().Add(-2 * time.Hour)
	dead := p.FormatSessionRecord(999999, "gone")
	live := p.FormatSessionRecord(syscall.Getpgrp(), "started-marker")
	var notes []string
	note := func(s string) { notes = append(notes, s) }

	// Each sample runs in its own runtime, so no claim can colour another
	// sample's verdict; a busy sample must produce a redacted diagnostic.
	sample := func(name, record string) string {
		t.Helper()
		runtime := t.TempDir()
		claim := filepath.Join(runtime, name)
		if err := os.MkdirAll(claim, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claim, "spool.lock"), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		if record != "" {
			if err := os.WriteFile(filepath.Join(claim, p.SessionsFile), []byte(record), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return runtime
	}
	ageClaim := func(runtime, name string) {
		t.Helper()
		if err := os.Chtimes(filepath.Join(runtime, name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	expectBusy := func(runtime string, why string) {
		t.Helper()
		notes = nil
		cfg := Config{Runtime: runtime, GoBuildCache: filepath.Join(t.TempDir(), "c")}
		if !cacheInUseWith(cfg, time.Now(), note, func(int) (string, error) { return "started-marker", nil }) {
			t.Fatalf("%s must keep the cache busy", why)
		}
		if len(notes) == 0 {
			t.Fatalf("%s must produce a diagnostic", why)
		}
		for _, n := range notes {
			if strings.Contains(n, runtime) {
				t.Fatalf("%s: the note must not disclose the claim path: %q", why, n)
			}
		}
	}
	start := func(int) (string, error) { return "started-marker", nil }

	// A symlinked sessions file: the link is never followed, so the dead
	// group recorded inside the target is never trusted as quiet evidence,
	// and the claim counts as busy.
	linkRuntime := sample(strings.Repeat("ef", 24), "")
	target := filepath.Join(linkRuntime, "target", "sessions")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(dead), 0o600); err != nil {
		t.Fatal(err)
	}
	claim := filepath.Join(linkRuntime, strings.Repeat("ef", 24))
	if err := os.Symlink(target, filepath.Join(claim, p.SessionsFile)); err != nil {
		t.Fatal(err)
	}
	ageClaim(linkRuntime, strings.Repeat("ef", 24))
	expectBusy(linkRuntime, "a symlinked sessions file")

	// A FIFO where the sessions file belongs must be refused without
	// ever being opened for reading — this sample only runs once the
	// implementation Lstats before opening, or it would block here.
	fifoRuntime := sample(strings.Repeat("ab", 24), "")
	if err := syscall.Mkfifo(filepath.Join(fifoRuntime, strings.Repeat("ab", 24), p.SessionsFile), 0o600); err != nil {
		t.Fatal(err)
	}
	ageClaim(fifoRuntime, strings.Repeat("ab", 24))
	expectBusy(fifoRuntime, "a FIFO sessions file")

	// A corrupt file mixing bad lines into the record format is not a
	// trusted fact: the claim counts as busy.
	corruptRuntime := sample(strings.Repeat("cd", 24), "pgid not-a-number x\npgid 99999 y\njunk line\n"+live)
	ageClaim(corruptRuntime, strings.Repeat("cd", 24))
	expectBusy(corruptRuntime, "a corrupt sessions file")

	// A record whose start marker is empty is not a verifiable fact.
	emptyRuntime := sample(strings.Repeat("34", 24), "pgid 999999 \n")
	ageClaim(emptyRuntime, strings.Repeat("34", 24))
	expectBusy(emptyRuntime, "an empty start marker")

	// A torn file without its trailing newline is not a trusted fact.
	tornRuntime := sample(strings.Repeat("56", 24), strings.TrimSuffix(live, "\n"))
	ageClaim(tornRuntime, strings.Repeat("56", 24))
	expectBusy(tornRuntime, "a torn sessions file")

	// A well-formed record naming a dead group keeps the trim running:
	// the conservative rule must not freeze every claim.
	deadRuntime := sample(strings.Repeat("12", 24), dead)
	ageClaim(deadRuntime, strings.Repeat("12", 24))
	notes = nil
	cfg := Config{Runtime: deadRuntime, GoBuildCache: filepath.Join(t.TempDir(), "c")}
	if cacheInUseWith(cfg, time.Now(), note, start) {
		t.Fatal("a well-formed record of a dead group must not keep the cache busy")
	}

	// No note may disclose a claim directory's path.
	for _, n := range notes {
		if strings.Contains(n, deadRuntime) {
			t.Fatalf("the note must not disclose the claim path: %q", n)
		}
	}
}
