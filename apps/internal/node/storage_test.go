package node

// Storage fact collection (#597): the collector measures the runtime root
// and the managed Go build cache without following symlinks, dedupes hard
// links, classifies claim workspaces with the sweep's own facts (a held
// spool lock, the grace bound, pending events — never mtime alone), and
// reports asynchronously on its own exec route. A failed or slow report
// never affects claiming, renewal or the heartbeat.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func storageConfig(t *testing.T, runtime, cache string) Config {
	t.Helper()
	// An empty GoBuildCache would make cache resolution fall back to the
	// machine's default shared tool cache, whose measurement consumes the
	// test's time budget. Tests with no explicit cache always get an
	// isolated path; callers that pass one keep their override.
	if cache == "" {
		cache = filepath.Join(t.TempDir(), "go-build-cache")
	}
	return Config{Runtime: runtime, Capacity: 1, PollSeconds: 1, GoBuildCache: cache,
		Models: p.Models{Lead: []string{"x"}, Worker: []string{"x"}, Reviewer: []string{"x"}}}
}

func mk(t *testing.T, dir string, size int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "data.bin"), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func holdLock(t *testing.T, dir string) *os.File {
	t.Helper()
	f, err := Lock(filepath.Join(dir, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// sess renders the report label for a claim name: session# plus the run's
// 32-hex session marker.
func sess(name string) string { return "session#" + p.RunSession(name) }

func entryByLabel(rep p.StorageReport, prefix string) (p.StorageEntry, bool) {
	for _, e := range rep.Entries {
		if strings.HasPrefix(e.Label, prefix) {
			return e, true
		}
	}
	return p.StorageEntry{}, false
}

func TestCollectStorageMeasuresAndClassifies(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	now := time.Now()

	// A confirmed dead claim: 48-hex name, spool lock present and free,
	// past grace, no pending events, no recorded sessions.
	dead := filepath.Join(runtime, strings.Repeat("ab", 24))
	mk(t, dead, 1000)
	if err := os.WriteFile(filepath.Join(dead, "spool.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ageDir(t, dead, 3*time.Hour)
	// An active claim: its spool lock is held by a live team.
	live := filepath.Join(runtime, strings.Repeat("cd", 24))
	mk(t, live, 2000)
	ageDir(t, live, 3*time.Hour)
	held := holdLock(t, live)
	defer held.Close()
	// A claim inside the grace bound is never dead.
	fresh := filepath.Join(runtime, strings.Repeat("ef", 24))
	mk(t, fresh, 300)
	// A claim with pending events stays un-dead even past the grace bound.
	pending := filepath.Join(runtime, strings.Repeat("12", 24))
	mk(t, pending, 400)
	ageDir(t, pending, 3*time.Hour)
	if err := os.WriteFile(filepath.Join(pending, "pending-1.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Non-claim runtime payload is measured in the total, not as a workspace.
	mk(t, filepath.Join(runtime, "logs"), 500)
	// A symlinked payload must not be followed into the numbers.
	if err := storageTestLink(t, "/etc", filepath.Join(runtime, "etc-link")); err != nil {
		t.Fatal("symlinks are mandatory on macOS and Linux:", err)
	}

	rep := collectStorage(storageConfig(t, runtime, ""), now, sweepFacts{})
	if rep.AdminBytes != 1000+2000+300+400+2+500 { // the 2 bytes are the pending event's JSON
		t.Fatalf("admin total must dedupe to the real files: %d", rep.AdminBytes)
	}
	if rep.AdminState != "measured" {
		t.Fatal("a successful walk must be measured:", rep.AdminState)
	}
	// Every fully-walked claim without cross-claim inode sharing is
	// measured, not estimated: an estimated number can never cross the
	// per-workspace alarm threshold.
	for _, lbl := range []string{sess(strings.Repeat("ab", 24)), sess(strings.Repeat("cd", 24)), sess(strings.Repeat("ef", 24)), sess(strings.Repeat("12", 24))} {
		e, ok := entryByLabel(rep, lbl)
		if !ok || e.State != p.StorageMeasured {
			t.Fatalf("%s must be measured after a clean walk: %+v ok=%v", lbl, e, ok)
		}
	}
	e, ok := entryByLabel(rep, sess(strings.Repeat("ab", 24)))
	if !ok || !e.ConfirmedDead || e.Bytes != 1000 || e.Kind != "workspace" {
		t.Fatalf("dead claim must be confirmed dead with its own size: %+v ok=%v", e, ok)
	}
	if e, ok = entryByLabel(rep, sess(strings.Repeat("cd", 24))); !ok || e.ConfirmedDead {
		t.Fatalf("a team holding its spool lock must never be reported dead: %+v", e)
	}
	if e, ok = entryByLabel(rep, sess(strings.Repeat("ef", 24))); !ok || e.ConfirmedDead {
		t.Fatalf("a claim inside the grace bound must never be dead: %+v", e)
	}
	if e, ok = entryByLabel(rep, sess(strings.Repeat("12", 24))); !ok || e.ConfirmedDead {
		t.Fatalf("a claim with pending events must never be dead: %+v", e)
	}
	if strings.ContainsAny(func() string { s, _ := entryByLabel(rep, sess(strings.Repeat("ab", 24))); return s.Label }(), string(filepath.Separator)) {
		t.Fatal("labels must never carry paths")
	}
	if rep.Disk.State != "measured" || rep.Disk.TotalBytes == 0 {
		t.Fatalf("disk facts must be measured on a real filesystem: %+v", rep.Disk)
	}
}

func TestCollectStorageHardlinkDeduped(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	a := filepath.Join(runtime, strings.Repeat("ab", 24))
	b := filepath.Join(runtime, strings.Repeat("cd", 24))
	mk(t, a, 4096)
	if err := os.MkdirAll(b, 0o700); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(a, "data.bin")
	dst := filepath.Join(b, "linked.bin")
	if err := os.Link(src, dst); err != nil {
		t.Fatal("hard links are mandatory on macOS and Linux:", err)
	}
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	if rep.AdminBytes != 4096 {
		t.Fatalf("one hard-linked file must be counted once: %d", rep.AdminBytes)
	}
	for _, lbl := range []string{sess(strings.Repeat("ab", 24)), sess(strings.Repeat("cd", 24))} {
		e, ok := entryByLabel(rep, lbl)
		if !ok || e.State != "estimated" {
			t.Fatalf("per-claim sizes that may share inodes must be marked estimated: %s %+v", lbl, e)
		}
	}
}

func TestCollectStorageBuildCache(t *testing.T) {
	t.Setenv("GOCACHE", "") // the configured cache, never an inherited one
	runtime := t.TempDir()
	cache := t.TempDir()
	mk(t, filepath.Join(cache, "sub"), 7000)
	if err := os.WriteFile(filepath.Join(cache, gocache.Marker), []byte("clickvibe managed go build cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A nested cache inside the runtime root must not be double counted.
	nested := filepath.Join(runtime, "gocache")
	mk(t, nested, 100)

	rep := collectStorage(storageConfig(t, runtime, cache), time.Now(), sweepFacts{})
	if rep.AdminBytes != 100 {
		t.Fatalf("nested cache must not double count: %d", rep.AdminBytes)
	}
	e, ok := entryByLabel(rep, "")
	_ = e
	if !ok {
		t.Fatal("the standalone build cache must appear")
	}
	found := false
	for _, en := range rep.Entries {
		if en.Kind == "go_build_cache" && en.Bytes == int64(7000+len("clickvibe managed go build cache\n")) && en.State == "measured" {
			found = true
		}
	}
	if !found {
		t.Fatal("the standalone build cache must be measured at its own size")
	}

	// A missing cache path is reported missing, never invented.
	rep = collectStorage(storageConfig(t, runtime, filepath.Join(cache, "gone")), time.Now(), sweepFacts{})
	found = false
	for _, en := range rep.Entries {
		if en.Kind == "go_build_cache" && en.State == "missing" && en.Reason != "" {
			found = true
		}
	}
	if !found {
		t.Fatal("a missing build cache must be reported missing with a cause")
	}
}

func TestCollectStorageUnknownWalkFailure(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("ab", 24))
	mk(t, claim, 100)
	// Controllable failure injection: an unreadable entry inside the claim
	// must degrade that one claim — not the report — regardless of uid,
	// so the path is exercised under root too.
	cfg := walkInjectingErr(t, storageConfig(t, runtime, ""), filepath.Join(claim, "locked"), fs.ErrPermission)
	rep := collectStorage(cfg, time.Now(), sweepFacts{})
	e, ok := entryByLabel(rep, sess(strings.Repeat("ab", 24)))
	if !ok || e.State != "unknown" || e.Reason == "" {
		t.Fatalf("an unreadable claim must degrade to unknown with a cause: %+v ok=%v", e, ok)
	}
	if rep.AdminState != p.StorageEstimated {
		t.Fatalf("a degraded walk must never claim a fully measured total: %s", rep.AdminState)
	}
}

func TestCollectStorageWalkReturnCaptured(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("ab", 24))
	mk(t, claim, 100)
	// The walk's own return value is a fact too: a walk that fails outside
	// any claim invalidates the whole measured total instead of silently
	// reporting the partial sum as authoritative.
	cfg := walkInjectingErr(t, storageConfig(t, runtime, ""), runtime, fs.ErrPermission)
	rep := collectStorage(cfg, time.Now(), sweepFacts{})
	if rep.AdminState != p.StorageUnknown {
		t.Fatalf("a failed walk must yield an unknown admin total, got %s", rep.AdminState)
	}
}

// walkInjectingErr returns a Config whose collector walk behaves normally
// and then reports err at extraPath, so I/O failure paths are exercised
// without permission bits (which root ignores).
func walkInjectingErr(t *testing.T, cfg Config, extraPath string, err error) Config {
	t.Helper()
	cfg.walkOverride = func(wroot string, fn fs.WalkDirFunc) error {
		werr := filepath.WalkDir(wroot, fn)
		if werr != nil {
			return werr
		}
		if ferr := fn(extraPath, nil, err); ferr != nil && ferr != fs.SkipDir {
			return ferr
		}
		return nil
	}
	return cfg
}

func TestCollectStorageLocklessClaimsNeedSweepProofs(t *testing.T) {
	t.Parallel()
	// A lockless claim that is pure read-only module-cache residue (#596's
	// own proof) past the grace bound is confirmed dead.
	runtime, dir, _ := residueClaim(t)
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	e, ok := entryByLabel(rep, sess(strings.Repeat("cd", 24)))
	if !ok || !e.ConfirmedDead {
		t.Fatalf("proven lockless residue past the grace bound must be confirmed dead: %+v ok=%v", e, ok)
	}
	// Confirming death never creates anything in the claim.
	if _, err := os.Lstat(filepath.Join(dir, "spool.lock")); !os.IsNotExist(err) {
		t.Fatalf("the collector must never create a spool lock in a claim: %v", err)
	}

	// A lockless directory that is not proven residue is never dead — and
	// the collector must not create a spool lock in it (no O_CREATE).
	other := filepath.Join(runtime, strings.Repeat("ef", 24))
	mk(t, other, 50)
	ageDir(t, other, 3*time.Hour)
	rep = collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	if e, ok = entryByLabel(rep, sess(strings.Repeat("ef", 24))); !ok || e.ConfirmedDead {
		t.Fatalf("unproven lockless directory must never be reported dead: %+v", e)
	}
	if _, err := os.Lstat(filepath.Join(other, "spool.lock")); !os.IsNotExist(err) {
		t.Fatalf("the collector must never create a spool lock in a claim: %v", err)
	}

	// A claim whose recorded sessions cannot be verified is never dead,
	// even with a free lock, past the grace bound, without pending events.
	live := filepath.Join(runtime, strings.Repeat("12", 24))
	mk(t, live, 60)
	ageDir(t, live, 3*time.Hour)
	if err := os.WriteFile(filepath.Join(live, "spool.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := "999999001 some-start-marker\n" // a group that is not alive: shape is trusted
	if err := os.WriteFile(filepath.Join(live, p.SessionsFile), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	// With verification refused outright, the claim stays un-dead.
	rep = collectStorage(startInjectingErr(storageConfig(t, runtime, "")), time.Now(), sweepFacts{})
	if e, ok = entryByLabel(rep, sess(strings.Repeat("12", 24))); !ok || e.ConfirmedDead {
		t.Fatalf("an unverifiable session record must keep the claim alive: %+v", e)
	}
}

// startInjectingErr returns a Config whose session-verification probe
// fails outright, so the collector's unverifiable-session path is tested
// without touching real processes.
func startInjectingErr(cfg Config) Config {
	cfg.startOverride = func(int) (string, error) { return "", errors.New("injected ps failure") }
	return cfg
}

func TestCollectStorageCacheOwnershipAndCacheID(t *testing.T) {
	t.Setenv("GOCACHE", "") // the configured cache, never an inherited one
	runtime := t.TempDir()
	cache := t.TempDir()
	mk(t, filepath.Join(cache, "sub"), 7000)

	// A configured cache without this installation's marker is not
	// reported at all: ownership is unproven and the cache may be a
	// user's own directory.
	rep := collectStorage(storageConfig(t, runtime, cache), time.Now(), sweepFacts{})
	for _, e := range rep.Entries {
		if e.Kind == p.StorageGoBuildCache {
			t.Fatalf("an unowned cache must stay out of the report: %+v", e)
		}
	}

	// With the marker in place (written directly — never via Ensure), the
	// cache is measured and carries a stable anonymous cache_id.
	if err := os.WriteFile(filepath.Join(cache, gocache.Marker), []byte("clickvibe managed go build cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep = collectStorage(storageConfig(t, runtime, cache), time.Now(), sweepFacts{})
	var ce *p.StorageEntry
	for i := range rep.Entries {
		if rep.Entries[i].Kind == p.StorageGoBuildCache {
			ce = &rep.Entries[i]
		}
	}
	if ce == nil || ce.State != p.StorageMeasured || ce.Bytes != int64(7000+len("clickvibe managed go build cache\n")) {
		t.Fatalf("an owned cache must be measured: %+v", ce)
	}
	if ce.CacheID == "" || len(ce.CacheID) != 16 || ce.CacheID == rep.ID {
		t.Fatalf("cache_id must be a stable anonymous id distinct from the runtime id: %q", ce.CacheID)
	}
	if strings.Contains(ce.CacheID, string(filepath.Separator)) || ce.CacheID == cache {
		t.Fatal("cache_id must never carry the path")
	}

	// A cache nested under the runtime root is reported separately with its
	// own size — the per-cache threshold must still apply — and marked as
	// already counted inside admin_bytes.
	nested := filepath.Join(runtime, "go-build")
	mk(t, nested, 100)
	if err := os.WriteFile(filepath.Join(nested, gocache.Marker), []byte("clickvibe managed go build cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep = collectStorage(storageConfig(t, runtime, nested), time.Now(), sweepFacts{})
	found := false
	for _, e := range rep.Entries {
		if e.Kind == p.StorageGoBuildCache {
			found = true
			if e.Bytes != int64(100+len("clickvibe managed go build cache\n")) || e.State != p.StorageMeasured {
				t.Fatalf("the nested cache must be measured at its own size: %+v", e)
			}
			if !e.CountedInAdmin {
				t.Fatal("a nested cache must be explicitly marked counted_in_admin")
			}
		}
	}
	if !found {
		t.Fatal("a nested owned cache must still be reported for its own threshold")
	}
}

func TestCollectStorageInheritedGOCACHEExcluded(t *testing.T) {
	// An inherited GOCACHE is user property and never enters the report.
	// Not parallel: it swaps the process environment.
	runtime := t.TempDir()
	userCache := t.TempDir()
	mk(t, filepath.Join(userCache, "sub"), 9999)
	t.Setenv("GOCACHE", userCache)
	cfg := storageConfig(t, runtime, userCache)
	rep := collectStorage(cfg, time.Now(), sweepFacts{})
	for _, e := range rep.Entries {
		if e.Kind == p.StorageGoBuildCache {
			t.Fatalf("an inherited GOCACHE must stay out of the report: %+v", e)
		}
	}
}

func TestCollectStorageFiveGiBWorkspaceIsMeasured(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("ab", 24))
	mk(t, claim, 1000)
	// A sparse 5 GiB file: logical size is real for quota and thresholds,
	// and the collector must report the measured logical size — an
	// estimated number can never cross the 5 GiB workspace threshold.
	big := filepath.Join(claim, "big.bin")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(5 << 30); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	ageDir(t, claim, 3*time.Hour)
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	e, ok := entryByLabel(rep, sess(strings.Repeat("ab", 24)))
	if !ok || e.State != p.StorageMeasured || e.Bytes != (5<<30)+1000 {
		t.Fatalf("a 5 GiB workspace must be measured at its real size: %+v ok=%v", e, ok)
	}
	if rep.AdminBytes < 5<<30 || rep.AdminState != p.StorageMeasured {
		t.Fatalf("the admin total must be measured and include the real size: %d %s", rep.AdminBytes, rep.AdminState)
	}
}

func TestCollectStorageEntriesTruncatedWithCap(t *testing.T) {
	t.Setenv("GOCACHE", "") // the configured cache, never an inherited one
	runtime := t.TempDir()
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, gocache.Marker), []byte("clickvibe managed go build cache\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 150; i++ {
		name := fmt.Sprintf("%024x%024x", i, i)
		if err := os.Mkdir(filepath.Join(runtime, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rep := collectStorage(storageConfig(t, runtime, cache), time.Now(), sweepFacts{})
	if len(rep.Entries) != storageMaxEntries {
		t.Fatalf("the entry list must be capped at %d: %d", storageMaxEntries, len(rep.Entries))
	}
	if !rep.Truncated {
		t.Fatal("a capped entry list must be marked truncated")
	}
	// The build cache entry survives truncation: its own threshold must
	// never be dropped.
	found := false
	for _, e := range rep.Entries {
		if e.Kind == p.StorageGoBuildCache {
			found = true
		}
	}
	if !found {
		t.Fatal("the build cache entry must survive truncation")
	}
}

func TestStorageFactsRoundAccounting(t *testing.T) {
	runtime := t.TempDir()
	d1 := oldClaim(t, runtime, strings.Repeat("ab", 24), 2*time.Hour)
	mk(t, d1, 1000)
	d2 := oldClaim(t, runtime, strings.Repeat("cd", 24), 2*time.Hour)
	mk(t, d2, 2000)
	_ = d2
	// The claims' age is set after their last file was written: a fresh
	// write inside the grace bound is a team still starting, not residue.
	ageDir(t, d1, 2*time.Hour)
	ageDir(t, d2, 2*time.Hour)
	// Three reclaim failures inside one sweep round count as one failed
	// round: the alarm counts consecutive failed rounds, not notes.
	alwaysErr := func(string) error { return errors.New("injected removal failure") }
	for i := 0; i < 3; i++ {
		failed, lastFail, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, alwaysErr)
		_ = lastFail
		if !failed || rec.Happened {
			t.Fatalf("a round whose reclaims all failed must be one failed round: %v %+v", failed, rec)
		}
	}
	// Nothing was removed: the claims are still there.
	if _, err := os.Stat(d1); err != nil {
		t.Fatalf("failed rounds must not remove anything: %v", err)
	}
	// A clean round succeeds and reports the actual freed bytes.
	failed, lastFail, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, os.RemoveAll)
	_ = lastFail
	if failed || !rec.Happened || !rec.Known || rec.Bytes != 3000 {
		t.Fatalf("a clean reclaiming round must report its real freed bytes: %v %+v", failed, rec)
	}
	if _, err := os.Stat(d1); !os.IsNotExist(err) {
		t.Fatalf("the clean round must reclaim the dead claims: %v", err)
	}
}

// A reclaimed tree that still shares an inode with a directory the sweep
// kept cannot know how many bytes its removal really freed: the shared
// bytes stay on disk under the other name. The round happened, but its
// freed amount must stay unknown — never an invented number.
func TestSweepUnknownFreedWhenHardlinkHeldOutside(t *testing.T) {
	runtime := t.TempDir()
	claim := oldClaim(t, runtime, strings.Repeat("ab", 24), 2*time.Hour)
	mk(t, claim, 4096)
	ageDir(t, claim, 2*time.Hour) // re-age: mk refreshed the mtime, that grace is not death
	kept := filepath.Join(runtime, "keep.bin")
	if err := os.Link(filepath.Join(claim, "data.bin"), kept); err != nil {
		t.Fatal("hard links are mandatory on macOS and Linux:", err)
	}
	_, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, os.RemoveAll)
	if !rec.Happened {
		t.Fatalf("the dead claim must still be reclaimed: %+v", rec)
	}
	if rec.Known {
		t.Fatalf("a tree sharing an inode with a kept file must not claim a freed byte count: %+v", rec)
	}
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("the outside holder must survive untouched: %v", err)
	}
}

// A tree whose hard links are all inside the tree itself is fully freed:
// the deduped total is the real released amount.
func TestSweepKnownFreedWhenLinksAllInside(t *testing.T) {
	runtime := t.TempDir()
	claim := oldClaim(t, runtime, strings.Repeat("ab", 24), 2*time.Hour)
	mk(t, claim, 4096)
	if err := os.Link(filepath.Join(claim, "data.bin"), filepath.Join(claim, "wt", "linked.bin")); err != nil {
		t.Fatal("hard links are mandatory on macOS and Linux:", err)
	}
	ageDir(t, claim, 2*time.Hour) // re-age: mk refreshed the mtime, that grace is not death
	_, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, os.RemoveAll)
	if !rec.Happened || !rec.Known || rec.Bytes != 4096 {
		t.Fatalf("fully-owned links must free exactly the deduped size once: %+v", rec)
	}
}

func TestStorageFactsConsecutiveRoundsReset(t *testing.T) {
	var f storageFacts
	f.endRound(true, "reclaim claim#ab12…: boom", roundReclaim{})
	f.endRound(true, "reclaim claim#ab12…: boom again", roundReclaim{})
	f.endRound(true, "reclaim claim#ab12…: boom three", roundReclaim{})
	snap := f.snapshot()
	if snap.Failures != 3 || snap.LastFailure == "" {
		t.Fatalf("three consecutive failed rounds must alarm at 3: %+v", snap)
	}
	if snap.LastReclaimAt != nil {
		t.Fatalf("no reclaiming round has run yet: %+v", snap)
	}
	f.endRound(true, "four", roundReclaim{})
	if snap = f.snapshot(); snap.Failures != 4 {
		t.Fatalf("failed rounds accumulate: %+v", snap)
	}
	// One clean reclaiming round clears the alarm and records when the
	// reclaim actually happened and what it really freed.
	f.endRound(false, "", roundReclaim{Happened: true, Bytes: 4096, Known: true})
	snap = f.snapshot()
	if snap.Failures != 0 || snap.LastFailure != "" || !snap.HasFreed || snap.FreedBytes != 4096 {
		t.Fatalf("a clean reclaiming round must reset the count and report freed bytes: %+v", snap)
	}
	if snap.LastReclaimAt == nil || time.Since(*snap.LastReclaimAt) > 5*time.Second {
		t.Fatalf("the reclaim time must be recorded as now: %+v", snap.LastReclaimAt)
	}
	// A clean round without reclamation keeps the last reclaiming round's
	// facts readable: when it ran and what it freed stay the most recent
	// measured truth, never a fabricated reset.
	f.endRound(false, "", roundReclaim{})
	snap = f.snapshot()
	if !snap.HasFreed || snap.FreedBytes != 4096 || snap.LastReclaimAt == nil {
		t.Fatalf("a clean round must keep the last real reclaim facts: %+v", snap)
	}
	// A reclaiming round whose freed amount was unknowable (a shared hard
	// link held outside the tree) reports last_reclaim_at but keeps
	// freed_bytes null — never an invented zero or a stale number.
	f.endRound(false, "", roundReclaim{Happened: true, Known: false})
	snap = f.snapshot()
	if snap.HasFreed {
		t.Fatalf("an unknowable freed amount must stay null: %+v", snap)
	}
	if snap.LastReclaimAt == nil {
		t.Fatal("the reclaim still happened: its time must be recorded")
	}
	// A later known reclaim replaces the unknown with the real amount.
	f.endRound(false, "", roundReclaim{Happened: true, Bytes: 77, Known: true})
	if snap = f.snapshot(); !snap.HasFreed || snap.FreedBytes != 77 {
		t.Fatalf("a known reclaim must restore the freed fact: %+v", snap)
	}
}

// A material change — a failed round, a recovery, an actual reclaim —
// must wake the reporter immediately: a ten-minute report cadence can
// otherwise miss both the third consecutive failure and the recovery
// that follows it. The signal never blocks the sweep.
func TestStorageFactsChangeWakesReporter(t *testing.T) {
	var f storageFacts
	select {
	case <-f.Changed():
		t.Fatal("no change yet")
	default:
	}
	f.endRound(true, "boom", roundReclaim{})
	select {
	case <-f.Changed():
	default:
		t.Fatal("a failed round must wake the reporter")
	}
	// A burst of failures sends at most one pending signal and never
	// blocks.
	for i := 0; i < 100; i++ {
		f.endRound(true, "boom", roundReclaim{})
	}
	// Recovery wakes the reporter too: the alarm clearing is exactly the
	// fact the view has been waiting for.
	f.endRound(false, "", roundReclaim{Happened: true, Bytes: 1, Known: true})
	select {
	case <-f.Changed():
	default:
		t.Fatal("a recovery round must wake the reporter")
	}
}

func TestCollectStorageFreedBytesReported(t *testing.T) {
	runtime := t.TempDir()
	claim := filepath.Join(runtime, strings.Repeat("ab", 24))
	mk(t, claim, 1234)
	ageDir(t, claim, 2*time.Hour)
	// Unknown while nothing was reclaimed.
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	if rep.FreedBytes != nil {
		t.Fatalf("freed_bytes must stay unknown before any reclamation: %+v", rep.FreedBytes)
	}
	rep = collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{FreedBytes: 1234, HasFreed: true})
	if rep.FreedBytes == nil || *rep.FreedBytes != 1234 {
		t.Fatalf("the last reclaiming round's actual freed bytes must travel: %+v", rep.FreedBytes)
	}
	if rep.LastReclaimAt != nil {
		t.Fatal("no reclaiming round has been recorded yet: last_reclaim_at must stay null")
	}
	when := time.Now().UTC().Add(-time.Minute)
	rep = collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{FreedBytes: 1234, HasFreed: true, LastReclaimAt: &when})
	if rep.LastReclaimAt == nil || !rep.LastReclaimAt.Equal(when) {
		t.Fatalf("the last reclaim time must travel verbatim: %+v", rep.LastReclaimAt)
	}
}

// The observation-side JSON contract: a full reclaim-then-report round
// trips last_reclaim_at and freed_bytes as real values, an unknown amount
// stays null, and recovery clears consecutive_failures while the reclaim
// facts stay readable.
func TestStorageReportJSONReclaimAndRecovery(t *testing.T) {
	runtime := t.TempDir()
	var f storageFacts

	// Three failed rounds: the alarm crosses the threshold.
	for i := 0; i < 3; i++ {
		f.endRound(true, "reclaim session#abab…: injected", roundReclaim{})
	}
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), f.snapshot())
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["consecutive_failures"].(float64) != 3 {
		t.Fatalf("three failed rounds must travel: %s", body)
	}
	if v, ok := doc["freed_bytes"]; !ok || v != nil {
		t.Fatalf("freed_bytes must be present and null before any reclamation: %s", body)
	}
	if v, ok := doc["last_reclaim_at"]; ok && v != nil {
		t.Fatalf("last_reclaim_at must stay null before any reclamation: %s", body)
	}

	// A reclaiming round: the alarm clears, the freed amount and the
	// reclaim time travel together in one consistent snapshot.
	f.endRound(false, "", roundReclaim{Happened: true, Bytes: 3000, Known: true})
	rep = collectStorage(storageConfig(t, runtime, ""), time.Now(), f.snapshot())
	body, err = json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	doc = map[string]any{}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["consecutive_failures"].(float64) != 0 {
		t.Fatalf("recovery must clear the failure count in the same report: %s", body)
	}
	if doc["freed_bytes"].(float64) != 3000 {
		t.Fatalf("the real freed amount must travel: %s", body)
	}
	if _, ok := doc["last_reclaim_at"]; !ok || doc["last_reclaim_at"] == nil {
		t.Fatalf("the reclaim time must travel with the report: %s", body)
	}
	at, err := time.Parse(time.RFC3339, doc["last_reclaim_at"].(string))
	if err != nil || time.Since(at) > 5*time.Second {
		t.Fatalf("last_reclaim_at must be the real reclaim time: %s (%v)", body, err)
	}
}

// A runtime top-level non-claim file sharing an inode with a claim must
// not crash the collector, must dedupe in the total, and must make the
// claim's own size estimated — whichever order the walk visits the two
// holders in, so both sort orders are exercised: a name sorting before
// the claim (!logs.bin) and one sorting after it (logs.bin). The deduped
// total is exactly the one file's size in both orders.
func TestCollectStorageTopLevelHardlinkShared(t *testing.T) {
	for _, top := range []string{"!logs.bin", "logs.bin"} {
		t.Run(top, func(t *testing.T) {
			runtime := t.TempDir()
			claim := filepath.Join(runtime, strings.Repeat("ab", 24))
			mk(t, claim, 4096)
			if err := os.Link(filepath.Join(claim, "data.bin"), filepath.Join(runtime, top)); err != nil {
				t.Fatal("hard links are mandatory on macOS and Linux:", err)
			}
			rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
			if rep.AdminBytes != 4096 {
				t.Fatalf("the shared inode must be counted exactly once, want 4096 got %d", rep.AdminBytes)
			}
			e, ok := entryByLabel(rep, "session#"+p.RunSession(strings.Repeat("ab", 24)))
			if !ok || e.State != p.StorageEstimated {
				t.Fatalf("a claim sharing an inode with the runtime top level must be estimated: %+v ok=%v", e, ok)
			}
		})
	}
}

// A round that reclaims several directories must keep its freed fact
// unknown when any one of the measurements was unknowable — whichever
// order the sweep visits them in.
func TestSweepRoundFactsUnknownMeasurementPoisonsTheRound(t *testing.T) {
	for _, unknownFirst := range []bool{true, false} {
		name := "unknown measurement last"
		if unknownFirst {
			name = "unknown measurement first"
		}
		t.Run(name, func(t *testing.T) {
			runtime := t.TempDir()
			// ab sorts first, cd second: the shared-inode claim is the
			// unknown one in both visits orders.
			unknownName := strings.Repeat("cd", 24)
			if unknownFirst {
				unknownName = strings.Repeat("ab", 24)
			}
			unknown := oldClaim(t, runtime, unknownName, 2*time.Hour)
			mk(t, unknown, 4096)
			known := oldClaim(t, runtime, strings.Repeat("ef", 24), 2*time.Hour)
			if unknownFirst {
				known = oldClaim(t, runtime, strings.Repeat("cd", 24), 2*time.Hour)
			}
			mk(t, known, 100)
			// The unknown tree shares an inode with a file outside it.
			kept := filepath.Join(runtime, "keep.bin")
			if err := os.Link(filepath.Join(unknown, "data.bin"), kept); err != nil {
				t.Fatal("hard links are mandatory on macOS and Linux:", err)
			}
			ageDir(t, unknown, 2*time.Hour)
			ageDir(t, known, 2*time.Hour)
			_, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, os.RemoveAll)
			if !rec.Happened {
				t.Fatalf("both dead claims must be reclaimed: %+v", rec)
			}
			if rec.Known {
				t.Fatalf("one unknowable measurement must keep the whole round's freed fact unknown: %+v", rec)
			}
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("the outside holder must survive untouched: %v", err)
			}
		})
	}
}

// A residue reclamation whose cleanup fails is a real failed round —
// counted exactly once — while a foreign lockless directory that the
// sweep keeps is no failure at all.
func TestSweepResidueFailureCountsAsRoundFailure(t *testing.T) {
	runtime := t.TempDir()
	foreign := filepath.Join(runtime, "foreign-dir")
	mk(t, foreign, 10)
	failed, _, rec := sweepRuntimeFacts(storageConfig(t, runtime, ""), time.Now(), func(string) {}, os.RemoveAll)
	if failed || rec.Happened {
		t.Fatalf("a kept foreign directory is neither a failure nor a reclaim: %v %+v", failed, rec)
	}

	_, dir, c := residueClaim(t)
	var lastFail string
	failed, lastFail, rec = sweepRuntimeFacts(c, time.Now(), func(string) {}, func(string) error { return errors.New("injected removal failure") })
	if !failed {
		t.Fatal("a residue cleanup failure must count the round failed")
	}
	if rec.Happened {
		t.Fatalf("a failed residue cleanup is no reclaim: %+v", rec)
	}
	if lastFail != "reclaim failed" || strings.Contains(lastFail, "cdcd") || strings.Contains(lastFail, "/") {
		t.Fatalf("the structured failure must be the fixed safe classification only, no claim text, no path: %q", lastFail)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a failed residue cleanup must keep the directory: %v", err)
	}
}

// Each claim whose subtree the walk could not fully read is unknown on
// its own, with its own redacted cause; the other claims stay measured.
func TestCollectStorageMultipleWalkFailuresMarkedSeparately(t *testing.T) {
	runtime := t.TempDir()
	a := strings.Repeat("ab", 24)
	b := strings.Repeat("cd", 24)
	c := strings.Repeat("ef", 24)
	mk(t, filepath.Join(runtime, a), 100)
	mk(t, filepath.Join(runtime, b), 200)
	mk(t, filepath.Join(runtime, c), 300)
	base := filepath.WalkDir
	errA := errors.New("injected walk failure A")
	errB := errors.New("injected walk failure B")
	cfg := storageConfig(t, runtime, "")
	cfg.walkOverride = func(root string, fn fs.WalkDirFunc) error {
		return base(root, func(path string, d fs.DirEntry, err error) error {
			switch path {
			case filepath.Join(runtime, a, "data.bin"):
				return fn(path, d, errA)
			case filepath.Join(runtime, b, "data.bin"):
				return fn(path, d, errB)
			}
			return fn(path, d, err)
		})
	}
	rep := collectStorage(cfg, time.Now(), sweepFacts{})
	if rep.AdminState != p.StorageEstimated {
		t.Fatalf("a partial walk must not claim a measured total: %q", rep.AdminState)
	}
	get := func(name string) (p.StorageEntry, bool) {
		return entryByLabel(rep, "session#"+p.RunSession(name))
	}
	ea, oka := get(a)
	eb, okb := get(b)
	ec, okc := get(c)
	if !oka || ea.State != p.StorageUnknown || !strings.Contains(ea.Reason, "injected walk failure A") {
		t.Fatalf("claim A must be unknown with its own cause: %+v ok=%v", ea, oka)
	}
	if !okb || eb.State != p.StorageUnknown || !strings.Contains(eb.Reason, "injected walk failure B") {
		t.Fatalf("claim B must be unknown with its own cause: %+v ok=%v", eb, okb)
	}
	if !okc || ec.State != p.StorageMeasured {
		t.Fatalf("the untouched claim must stay measured: %+v ok=%v", ec, okc)
	}
}

// Workspace labels are the run's session markers, never a claim prefix:
// session# followed by the 32 hex digits of p.RunSession.
func TestCollectStorageLabelsAreSessionMarkers(t *testing.T) {
	runtime := t.TempDir()
	name := strings.Repeat("ab", 24)
	mk(t, filepath.Join(runtime, name), 10)
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	e, ok := entryByLabel(rep, "session#")
	if !ok {
		t.Fatalf("the workspace must carry a session label: %+v", rep.Entries)
	}
	if e.Label != "session#"+p.RunSession(name) {
		t.Fatalf("the label must be the run's session marker, got %q want %q", e.Label, "session#"+p.RunSession(name))
	}
	if !regexp.MustCompile(`^session#[0-9a-f]{32}$`).MatchString(e.Label) {
		t.Fatalf("the label must be exactly session# plus 32 hex digits: %q", e.Label)
	}
}

// The reporting loop must send immediately on a material fact change,
// not wait out its whole interval.
func TestStorageLoopReportsOnFactChange(t *testing.T) {
	runtime := t.TempDir()
	var mu sync.Mutex
	var bodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/storage", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := storageConfig(t, runtime, "")
	c := NewClient(srv.URL, "key", "", runtime)
	f := &storageFacts{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go storageLoopWith(ctx, c, cfg, f, slog.Default(), 5*time.Millisecond, time.Hour)
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the first report never arrived")
		}
		time.Sleep(time.Millisecond)
	}
	// A failed round wakes the loop at once even though the interval is
	// an hour.
	f.endRound(true, "reclaim session#abab…: boom", roundReclaim{})
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		last := map[string]any(nil)
		if n > 0 {
			last = bodies[n-1]
		}
		mu.Unlock()
		if last != nil && last["consecutive_failures"].(float64) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the changed fact must be reported immediately, got %d reports", n)
		}
		time.Sleep(time.Millisecond)
	}
	// Reaching the alarm threshold — the third consecutive failed round —
	// is material in itself: a recovery within the same ten-minute
	// interval must never erase the fact that the alarm fired.
	f.endRound(true, "reclaim session#abab…: boom", roundReclaim{})
	f.endRound(true, "reclaim session#abab…: boom", roundReclaim{})
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		last := map[string]any(nil)
		if n > 0 {
			last = bodies[n-1]
		}
		mu.Unlock()
		if last != nil && last["consecutive_failures"].(float64) == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the third consecutive failure must be reported immediately, got %d reports", n)
		}
		time.Sleep(time.Millisecond)
	}
	// The recovery is reported just as immediately, clearing the count.
	f.endRound(false, "", roundReclaim{})
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(bodies)
		last := map[string]any(nil)
		if n > 0 {
			last = bodies[n-1]
		}
		mu.Unlock()
		if last != nil && last["consecutive_failures"].(float64) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the recovery must be reported immediately, got %d reports", n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSendStorageReportPostsOnOwnRoute(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	var mu sync.Mutex
	var routes []string
	var bodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		routes = append(routes, r.URL.Path)
		var b map[string]any
		if err := json.NewDecoder(r.Body).Decode(&b); err == nil {
			bodies = append(bodies, b)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := storageConfig(t, runtime, "")
	c := NewClient(srv.URL, "key", "", runtime)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sendStorageReport(ctx, c, cfg, sweepFacts{Failures: 2, LastFailure: "reclaim claim#ab12…: boom"}); err != nil {
		t.Fatal("report send:", err)
	}
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(routes, "\n")
	if !strings.Contains(joined, "/api/v1/exec/storage") {
		t.Fatal("the report must go to its own route:", joined)
	}
	if strings.Contains(joined, "heartbeat") {
		t.Fatal("the storage loop must not impersonate the heartbeat")
	}
	last := bodies[len(bodies)-1]
	if int(last["consecutive_failures"].(float64)) != 2 {
		t.Fatal("the sweep failure count must travel with the report")
	}
}

// The report JSON must carry only the fixed safe classifications: the
// sweep's failure line, a walk fault's redacted IO original and any claim
// text or path stay on the node, never in the report.
func TestSendStorageReportSanitizesReasonsBeforeSend(t *testing.T) {
	t.Parallel()
	runtime := t.TempDir()
	a := strings.Repeat("ab", 24)
	cd := strings.Repeat("cd", 24)
	mk(t, filepath.Join(runtime, a), 100)
	base := filepath.WalkDir
	cfg := storageConfig(t, runtime, "")
	cfg.walkOverride = func(root string, fn fs.WalkDirFunc) error {
		return base(root, func(path string, d fs.DirEntry, err error) error {
			if path == filepath.Join(runtime, a, "data.bin") {
				return fn(path, d, errors.New("raw injected walk failure "+cd))
			}
			return fn(path, d, err)
		})
	}
	var mu sync.Mutex
	var body []byte
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/exec/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("{}"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := NewClient(srv.URL, "key", "", runtime)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	facts := sweepFacts{Failures: 1, LastFailure: "reclaim claim#" + cd + "\u2026: raw removal failure /private/tmp/leak"}
	if err := sendStorageReport(ctx, c, cfg, facts); err != nil {
		t.Fatal("report send:", err)
	}
	mu.Lock()
	defer mu.Unlock()
	var rep p.StorageReport
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatalf("the posted body must be a storage report: %v", err)
	}
	if rep.LastFailure != "reclaim failed" {
		t.Fatalf("the report's last failure must be the fixed classification only: %q", rep.LastFailure)
	}
	leaked := false
	for _, e := range rep.Entries {
		if e.State == p.StorageUnknown && e.Reason != "walk failed" {
			t.Fatalf("an unknown entry's report reason must be the fixed classification, got %q", e.Reason)
		}
		for _, secret := range []string{a, cd, "raw injected", "removal failure", "/private", "/" + runtime} {
			if strings.Contains(e.Reason, secret) {
				leaked = true
			}
		}
	}
	for _, secret := range []string{a, cd, "raw injected", "removal failure", "/private"} {
		if strings.Contains(string(body), secret) {
			leaked = true
		}
	}
	if leaked {
		t.Fatal("the report JSON must carry no claim name, no raw IO cause and no path")
	}
}

// The reason classifier keeps the fixed protective phrases verbatim and
// maps known collection-fault prefixes onto their classifications; any
// unrecognised text degrades to the fixed collection fault.
func TestStorageReasonClassMapsKnownCategories(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"":                                  "",
		"walk failed":                       "walk failed",
		"walk failed: open [x]: permission": "walk failed",
		"statfs failed: open /x: io":        "statfs failed",
		"reclaim failed":                    "reclaim failed",
		"reclaim claim#ab12\u2026: boom":    "reclaim failed",
		"spool lock held: live team (active or waiting)": "spool lock held: live team (active or waiting)",
		"the configured build cache path does not exist": "the configured build cache path does not exist",
		"raw text with /paths and claim#ab12\u2026":      "collection failed",
	}
	for raw, want := range cases {
		if got := storageReasonClass(raw); got != want {
			t.Fatalf("storageReasonClass(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCollectStorageDiskErrorIsUnknown(t *testing.T) {
	t.Parallel()
	// A runtime root that vanishes between listing and statfs is a
	// synthetic case: use a path that is not a directory-bound filesystem
	// source. The collector must mark disk facts unknown with a cause.
	runtime := t.TempDir()
	rep := collectStorage(storageConfig(t, runtime, ""), time.Now(), sweepFacts{})
	if rep.Disk.State != "measured" {
		t.Fatal("a real directory must yield measured disk facts")
	}
	// Gone root: nothing readable at all.
	gone := filepath.Join(runtime, "gone")
	rep = collectStorage(storageConfig(t, gone, ""), time.Now(), sweepFacts{Failures: 3, LastFailure: "lock claim#ab12…: EWOULDBLOCK"})
	if rep.AdminState != "unknown" || rep.Entries != nil {
		t.Fatalf("an unreadable runtime root must be unknown without invented entries: %+v", rep)
	}
	if rep.ConsecutiveFailures != 3 || rep.LastFailure == "" {
		t.Fatal("the sweep failure facts must travel verbatim")
	}
}
