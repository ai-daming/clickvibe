package team

// Managed Go build cache integration: buildCache resolves the install's
// dedicated cache delivered through the run context (never the process
// environment), refuses a managed path that overlaps the repo or team
// directory before writing any marker, holds a shared lease so the
// runner's trim never overlaps a live team, releases the lease when the
// run ends, and is safe under concurrent memberEnv calls. An inherited
// GOCACHE keeps its original behaviour and is never adopted for cleanup.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestBuildCacheContextPathIsManaged(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	tk := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tk.releaseCacheLease()
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != cfgCache {
		t.Fatalf("cache %s, want the configured %s", cache, cfgCache)
	}
	if _, err := os.Stat(filepath.Join(cache, gocache.Marker)); err != nil {
		t.Fatalf("the configured cache must be marked as owned: %v", err)
	}
	if tk.cacheLease == nil {
		t.Fatal("a managed cache must be leased by the team")
	}
	// The lease is real: an exclusive acquirer (the runner's trim) is
	// blocked while the team holds it.
	other, err := os.OpenFile(filepath.Join(cache, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := tryLockTestFileExclusive(other); err == nil {
		_ = unlockStateFile(other)
		t.Fatal("the team must hold a shared lease on the managed cache")
	}
}

func TestBuildCacheTwoTeamsShareLease(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	first := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer first.releaseCacheLease()
	second := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer second.releaseCacheLease()
	a, err := first.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	b, err := second.buildCache()
	if err != nil {
		t.Fatalf("a second team must share the cache lease: %v", err)
	}
	if a != b {
		t.Fatalf("both teams must resolve the same cache: %s vs %s", a, b)
	}
}

func TestBuildCacheInheritedEnvUntouched(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GOCACHE", dir)
	managed := filepath.Join(t.TempDir(), "managed")
	tk := &team{dir: t.TempDir(), cachePath: managed}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != dir {
		t.Fatalf("an inherited GOCACHE must keep its original behaviour: %s", cache)
	}
	if _, err := os.Stat(filepath.Join(dir, gocache.Marker)); err == nil {
		t.Fatal("an inherited GOCACHE must never be marked as this install's cache")
	}
	// No lease is taken on an unmanaged cache, and the configured managed
	// path is not created either: the environment wins outright.
	if tk.cacheLease != nil {
		t.Fatal("no lease belongs on an unmanaged cache")
	}
	if _, err := os.Stat(managed); err == nil {
		t.Fatal("the managed path must not be created while GOCACHE is inherited")
	}
}

func TestBuildCacheEmptyContextFallsBackTeamLocal(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	dir := t.TempDir()
	tk := &team{dir: dir}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != filepath.Join(dir, "gocache") {
		t.Fatalf("without a configured cache the team-local fallback must serve: %s", cache)
	}
	if tk.cacheLease != nil {
		t.Fatal("no lease belongs on the team-local fallback")
	}
}

func TestBuildCacheRefusesOverlapWithRepo(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	repo := t.TempDir()
	dir := t.TempDir()
	cfgCache := filepath.Join(repo, "cache", "go-build")
	tk := &team{dir: dir, repo: repo, cachePath: cfgCache}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != filepath.Join(dir, "gocache") {
		t.Fatalf("a managed cache overlapping the repo must fall back to the team-local cache, got %s", cache)
	}
	if _, err := os.Lstat(filepath.Join(cfgCache, gocache.Marker)); !os.IsNotExist(err) {
		t.Fatal("no marker may be written into a path overlapping the repo")
	}
}

func TestBuildCacheRefusesOverlapWithTeamDir(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	dir := t.TempDir()
	cfgCache := filepath.Join(dir, "nested", "go-build")
	tk := &team{dir: dir, cachePath: cfgCache}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != filepath.Join(dir, "gocache") {
		t.Fatalf("a managed cache inside the team directory must fall back to its own gocache, got %s", cache)
	}
	if _, err := os.Lstat(filepath.Join(dir, "nested")); !os.IsNotExist(err) {
		t.Fatal("nothing may be created at the overlapping managed path before validation")
	}
}

func TestBuildCacheConcurrentIsStableAndLeasesOnce(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	tk := &team{dir: t.TempDir(), cachePath: cfgCache}
	defer tk.releaseCacheLease()
	const n = 8
	paths := make(chan string, n)
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			p, err := tk.buildCache()
			paths <- p
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
		if got := <-paths; got != cfgCache {
			t.Fatalf("concurrent buildCache must be stable: %s", got)
		}
	}
	if tk.cacheLease == nil {
		t.Fatal("the team must end up holding exactly one shared lease")
	}
}

// TestCacheLeaseProbe runs only inside a fake-model subprocess: it checks
// that the managed cache it inherited is the expected one and that its
// shared lease blocks an exclusive trim with EWOULDBLOCK.
func TestCacheLeaseProbe(t *testing.T) {
	want := os.Getenv("EXPECT_MANAGED_CACHE")
	if want == "" {
		return
	}
	if got := os.Getenv("GOCACHE"); got != want {
		t.Fatalf("GOCACHE %q, want the managed cache %q", got, want)
	}
	probe, err := os.OpenFile(filepath.Join(want, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	err = tryLockTestFileExclusive(probe)
	if err == nil {
		_ = unlockStateFile(probe)
		t.Fatal("the live run must hold a shared lease that blocks an exclusive trim")
	}
	if !lockTestConflict(err) {
		t.Fatalf("the trim probe must be blocked with EWOULDBLOCK, got: %v", err)
	}
	if err := os.WriteFile(filepath.Join(want, "fakebin", "lead.probe-ran"), []byte("blocked"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestRunReleasesCacheLease: while a run with a configured cache is alive
// its shared lease blocks the runner's exclusive trim; after the run ends
// the lease is released and the trim can proceed.
func TestRunReleasesCacheLease(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "go-cache")
	l := gocache.Layout{Path: cache, Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOCACHE", "") // this case resolves the cache from the context alone
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	repo := initRepoIn(t, t.TempDir())
	bin := filepath.Join(cache, "fakebin")
	dir := t.TempDir()
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Head = commitTree(t, repo, j.Base, "empty resume")
	target := commitTree(t, repo, j.Head, "target advance")
	privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
	probeRan := filepath.Join(bin, "lead.probe-ran")
	// The managed cache is the sandbox-writable root; put the probe binary
	// inside it so the fake model can execute the real probe in isolation.
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	probeBin := filepath.Join(bin, "team-probe")
	if err := os.Link(exe, probeBin); err != nil {
		data, rerr := os.ReadFile(exe)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if werr := os.WriteFile(probeBin, data, 0o755); werr != nil {
			t.Fatal(werr)
		}
	}
	lead := fakeModelIn(t, bin, "lead", fmt.Sprintf(
		"EXPECT_MANAGED_CACHE=%q %q -test.run='^TestCacheLeaseProbe$' >&2 || exit 31",
		cache, probeBin), []string{`{"name":"cv_no_changes","arguments":{"summary":"done"}}`})
	reads := 0
	sink := &memSink{repo: repo, readBase: func() (string, error) {
		reads++
		if reads == 1 {
			return j.Base, nil
		}
		return target, nil
	}}
	models := p.Models{Lead: lead}
	r, e := Run(gocache.WithCache(t.Context(), cache), j, models, dir, sink)
	if e != nil || r.Status != "no_changes" {
		t.Fatal(e, r)
	}
	if _, err := os.Stat(probeRan); err != nil {
		t.Fatalf("the fake model must have executed the lease probe: %v", err)
	}
	// After the run ends the lease is released: the runner can trim again.
	probe, err := os.OpenFile(filepath.Join(cache, gocache.LeaseName), os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := tryLockTestFileExclusive(probe); err != nil {
		t.Fatalf("the run must release its cache lease when it ends: %v", err)
	}
	_ = unlockStateFile(probe)
}

// Without a configured cache in the context the run must serve from the
// team-local fallback and never adopt an install-wide cache.
func TestRunWithoutContextFallsBackTeamLocal(t *testing.T) {
	t.Setenv("GOCACHE", "") // no inherited cache: only the team-local fallback
	dir := t.TempDir()
	repo := initRepoIn(t, t.TempDir())
	bin := filepath.Join(dir, "gocache", "fakebin")
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Head = commitTree(t, repo, j.Base, "empty resume")
	target := commitTree(t, repo, j.Head, "target advance")
	privateGitTestRun(t, repo, "update-ref", "refs/heads/main", target)
	lead := fakeModelIn(t, bin, "lead", "", []string{`{"name":"cv_no_changes","arguments":{"summary":"done"}}`})
	reads := 0
	sink := &memSink{repo: repo, readBase: func() (string, error) {
		reads++
		if reads == 1 {
			return j.Base, nil
		}
		return target, nil
	}}
	r, e := Run(t.Context(), j, p.Models{Lead: lead}, dir, sink)
	if e != nil || r.Status != "no_changes" {
		t.Fatal(e, r)
	}
	if _, err := os.Stat(filepath.Join(dir, "gocache")); err != nil {
		t.Fatalf("the run must have used the team-local fallback: %v", err)
	}
}

// If the shared lease cannot be acquired, the managed directory must not
// be used unshielded: the team-local fallback serves instead.
func TestBuildCacheLeaseFailureFallsBackTeamLocal(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	l := gocache.Layout{Path: cfgCache, Managed: true}
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	// Hold the lease file open without locking does not block shared
	// acquisition; make acquisition fail by breaking the lease file
	// itself: an exclusive foreign lock is contention, which buildCache
	// must treat as unusable and fall back rather than serve unshielded.
	blocker, err := os.OpenFile(filepath.Join(cfgCache, gocache.LeaseName), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if err := tryLockTestFileExclusive(blocker); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tk := &team{dir: dir, cachePath: cfgCache}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != filepath.Join(dir, "gocache") {
		t.Fatalf("a contended lease must fall back to the team-local cache, got %s", cache)
	}
	if tk.cacheLease != nil {
		t.Fatal("no lease may be attributed to the fallback path")
	}
	if tk.cacheIssue == "" {
		t.Fatal("a failed lease must be recorded, not silent")
	}
	if strings.Contains(tk.cacheIssue, cfgCache) {
		t.Fatalf("the cache path must not leak into the record: %q", tk.cacheIssue)
	}
	_ = unlockStateFile(blocker)
}

// A managed cache Ensure refuses — a foreign, unmarked directory — must
// not be a silent fallback: the reason is recorded redacted, without
// disclosing the cache path, so operations can locate the blocked cache.
func TestBuildCacheEnsureFailureRecordedRedacted(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	if err := os.MkdirAll(filepath.Join(cfgCache, "00"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgCache, "00", "data"), []byte("user data"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	tk := &team{dir: dir, cachePath: cfgCache}
	cache, err := tk.buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if cache != filepath.Join(dir, "gocache") {
		t.Fatalf("a refused cache must fall back to the team-local one, got %s", cache)
	}
	if tk.cacheIssue == "" {
		t.Fatal("the refused Ensure must be recorded, not silent")
	}
	if strings.Contains(tk.cacheIssue, cfgCache) {
		t.Fatalf("the cache path must not leak into the record: %q", tk.cacheIssue)
	}
	if _, err := os.Lstat(filepath.Join(cfgCache, gocache.Marker)); !os.IsNotExist(err) {
		t.Fatal("no marker may be written into the foreign cache")
	}
}

// The same team hitting the same managed-cache refusal repeatedly must
// warn once: cacheFallback records the redacted cause and the run log
// carries the note only the first time, deduplicated under the cache lock.
func TestCacheFallbackDeduplicatesNote(t *testing.T) {
	t.Setenv("GOCACHE", "") // serial test: isolate the ambient environment
	cfgCache := filepath.Join(t.TempDir(), "go-cache")
	// A foreign, unmarked directory: every buildCache falls back and
	// would previously log the same note again.
	if err := os.MkdirAll(cfgCache, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sink := &memSink{repo: dir}
	tk := &team{dir: dir, repo: dir, cachePath: cfgCache, sink: sink}
	for i := 0; i < 3; i++ {
		cache, err := tk.buildCache()
		if err != nil {
			t.Fatal(err)
		}
		if cache != filepath.Join(dir, "gocache") {
			t.Fatalf("a refused cache must fall back, got %s", cache)
		}
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var notes []string
	for _, ev := range sink.events {
		if ev.Kind == "note" && strings.Contains(ev.Text, "go build cache unavailable") {
			notes = append(notes, ev.Text)
		}
	}
	if len(notes) != 1 {
		t.Fatalf("the same refusal must warn exactly once, got %d: %q", len(notes), notes)
	}
	for _, n := range notes {
		if strings.Contains(n, cfgCache) {
			t.Fatalf("the cache path must not leak into the note: %q", n)
		}
	}
	if tk.cacheIssue == "" {
		t.Fatal("the refusal must stay recorded after deduplication")
	}
}
