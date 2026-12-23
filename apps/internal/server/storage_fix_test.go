package server

// Round-4 hardening tests (#597): the summary must count a colocated
// runner's external dedicated cache and deduplicate caches already
// counted into admin, unmeasured facts must never make a total measured,
// the runner registry must release stale entries, the install scope must
// follow the real configuration only, the macOS system /tmp and /var
// aliases must stay readable, trend writes must refuse a symlinked
// storage parent, concurrent GETs must not race on shared slices, git and
// deploy reasons must be classified into the fixed safe categories, and
// the whole node→server path must work end to end from a real collected
// report.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// localRunnerFixture points the server's install directory at inst with
// an etc/runner.json naming runtime and cache.
func localRunnerFixture(t *testing.T, inst, runtime, cache string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(inst, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"runtime":%q,"go_build_cache":%q}`, runtime, cache)
	if err := os.WriteFile(filepath.Join(inst, "etc", "runner.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

func reportWithCache(id string, admin int64, cacheJSON string) string {
	body := strings.Replace(validStorageReport(id), `"admin_bytes":1000`, fmt.Sprintf(`"admin_bytes":%d`, admin), 1)
	return strings.Replace(body, `"entries":[`, `"entries":[`+cacheJSON+`,`, 1)
}

// TestStorageSummaryCountsExternalCacheOfContainedRuntime: a runner whose
// runtime is inside the server's own measured scope still has its
// external dedicated cache counted — the containment skip covers the
// admin bytes only, never the runner's own external cache.
func TestStorageSummaryCountsExternalCacheOfContainedRuntime(t *testing.T) {
	t.Parallel()
	s, _, h, _, _ := storageServer(t)
	base := t.TempDir()
	inst := filepath.Join(base, "install")
	runtime := filepath.Join(s.root, "state", "runtime") // inside the server scope
	cache := filepath.Join(base, "external-cache")       // outside it
	localRunnerFixture(t, inst, runtime, cache)
	s.storageMu.Lock()
	s.storageInstallDir = inst
	s.storageMu.Unlock()
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 5000, State: p.StorageMeasured, Dirs: []storageDirFact{}})

	cacheID := node.RunnerID(cache)
	local := reportWithCache(node.RunnerID(runtime), 1000,
		fmt.Sprintf(`{"label":"go build cache","kind":"go_build_cache","bytes":300,"state":"measured","cache_id":%q,"counted_in_admin":false}`, cacheID))
	if w := storagePost(h, "private", local); w.Code != 200 {
		t.Fatal("local report must be accepted:", w.Code, w.Body.String())
	}
	var v storageView
	if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	// server 5000 (contains the 1000 admin) + external cache 300.
	if v.TotalBytes != 5300 {
		t.Fatalf("the external cache of a contained runtime must be counted, want 5300 got %d", v.TotalBytes)
	}
	if v.TotalState != p.StorageMeasured {
		t.Fatalf("a fully measured scope must stay measured, got %q", v.TotalState)
	}
}

// TestStorageSummaryCacheCountedInAdminDedup: when one runner reports a
// cache already counted into its admin (counted_in_admin=true) and
// another runner reports the same cache_id as a dedicated cache, the
// cache is counted exactly once — never a second time, in either report
// arrival order (the Go map must not decide the outcome).
func TestStorageSummaryCacheCountedInAdminDedup(t *testing.T) {
	t.Parallel()
	for _, countedFirst := range []bool{true, false} {
		name := "counted_in_admin reported last"
		if countedFirst {
			name = "counted_in_admin reported first"
		}
		t.Run(name, func(t *testing.T) {
			_, _, h, _, _ := storageServer(t)
			cid := nodeID("shared-cache")
			a := reportWithCache(nodeID("a"), 1000,
				fmt.Sprintf(`{"label":"go build cache","kind":"go_build_cache","bytes":900,"state":"measured","cache_id":%q,"counted_in_admin":true}`, cid))
			b := reportWithCache(nodeID("b"), 700,
				fmt.Sprintf(`{"label":"go build cache","kind":"go_build_cache","bytes":900,"state":"measured","cache_id":%q,"counted_in_admin":false}`, cid))
			pair := []string{a, b}
			if !countedFirst {
				pair = []string{b, a}
			}
			for i, body := range pair {
				if w := storagePost(h, "private", body); w.Code != 200 {
					t.Fatalf("report %d must be accepted: %d %s", i, w.Code, w.Body.String())
				}
			}
			var v storageView
			if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
				t.Fatal("view JSON:", err)
			}
			// The shared cache lives inside runner A's admin and must not be
			// added again: 1000 + 700, no cache on top.
			if v.TotalBytes != 1700 {
				t.Fatalf("a cache counted into admin must not be added twice, want 1700 got %d", v.TotalBytes)
			}
			if v.TotalState != p.StorageMeasured {
				t.Fatalf("a fully measured scope must stay measured, got %q", v.TotalState)
			}
			// The trend's dedicated cache metering measures the cache itself
			// — the max real measurement across the reports sharing the
			// cache id — while the global total keeps it out.
			if len(v.Trend) == 0 {
				t.Fatal("the trend must carry a sample")
			}
			tp := v.Trend[len(v.Trend)-1]
			if tp.BuildCacheBytes != 900 || tp.TotalBytes != 1700 {
				t.Fatalf("trend must meter the cache at its max measured bytes without adding it to the total, want build_cache_bytes=900 total=1700, got %d/%d", tp.BuildCacheBytes, tp.TotalBytes)
			}
		})
	}
}

// TestStorageSummaryUnmeasuredNeverMeasured: an unknown cache entry, a
// stale or unknown server scope, and a configured local runner without a
// fresh report each stop the total from claiming a complete measured
// state. The bytes stay honest; the state says estimated.
func TestStorageSummaryUnmeasuredNeverMeasured(t *testing.T) {
	t.Parallel()

	t.Run("unknown cache entry", func(t *testing.T) {
		t.Parallel()
		_, _, h, _, _ := storageServer(t)
		body := reportWithCache(nodeID("a"), 1000,
			`{"label":"go build cache","kind":"go_build_cache","bytes":0,"state":"unknown","cache_id":"`+nodeID("cx")+`","reason":"walk failed"}`)
		if w := storagePost(h, "private", body); w.Code != 200 {
			t.Fatal("report must be accepted:", w.Code, w.Body.String())
		}
		var v storageView
		if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.TotalBytes != 1000 {
			t.Fatalf("an unknown cache must add no bytes, want 1000 got %d", v.TotalBytes)
		}
		if v.TotalState == p.StorageMeasured {
			t.Fatal("an unmeasured cache entry must stop a measured total")
		}
	})

	t.Run("stale server scope", func(t *testing.T) {
		t.Parallel()
		s, _, h, _, _ := storageServer(t)
		s.setServerStorage(&serverStorageScope{At: s.now().Add(-time.Hour), TotalBytes: 5000, State: p.StorageMeasured, Dirs: []storageDirFact{}})
		if w := storagePost(h, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
			t.Fatal("report must be accepted:", w.Code)
		}
		var v storageView
		if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.TotalState == p.StorageMeasured {
			t.Fatal("a stale server scope must stop a measured total:", v.TotalState)
		}
	})

	t.Run("partially failed server dir beside a valid one", func(t *testing.T) {
		t.Parallel()
		s, _, h, _, _ := storageServer(t)
		s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 5000, State: p.StorageMeasured, Dirs: []storageDirFact{
			{Label: "server data", Kind: "server_data", Bytes: 5000, State: p.StorageMeasured},
			{Label: "demo", Kind: "project", Bytes: 0, State: p.StorageUnknown, Reason: "walk failed"},
		}})
		if w := storagePost(h, "private", validStorageReport(nodeID("a"))); w.Code != 200 {
			t.Fatal("report must be accepted:", w.Code)
		}
		var v storageView
		if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.TotalState == p.StorageMeasured {
			t.Fatal("a scope with a failed directory beside a valid one must not claim a measured total:", v.TotalState)
		}
	})

	t.Run("known local runner without a fresh report", func(t *testing.T) {
		t.Parallel()
		s, _, h, _, _ := storageServer(t)
		inst := filepath.Join(t.TempDir(), "install")
		localRunnerFixture(t, inst, filepath.Join(inst, "state", "runtime"), "")
		s.storageMu.Lock()
		s.storageInstallDir = inst
		s.storageMu.Unlock()
		s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 5000, State: p.StorageMeasured, Dirs: []storageDirFact{}})
		var v storageView
		if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
			t.Fatal("view JSON:", err)
		}
		if v.TotalState == p.StorageMeasured {
			t.Fatal("a known runner root missing from the total must stop a measured state:", v.TotalState)
		}
	})
}

// TestStorageSummaryEqualRootPathsDedup: a cache whose path equals one of
// the server's own roots exactly is inside the measured scope — the
// anonymous id match is not required, the equal root path alone dedups.
func TestStorageSummaryEqualRootPathsDedup(t *testing.T) {
	t.Parallel()
	s, _, h, _, _ := storageServer(t)
	base := t.TempDir()
	inst := filepath.Join(base, "install")
	bin := filepath.Join(inst, "bin")
	writeBytes(t, filepath.Join(bin, "f"), 1<<20)
	runtime := filepath.Join(inst, "state", "runtime")
	localRunnerFixture(t, inst, runtime, bin) // the cache IS the bin root
	s.storageMu.Lock()
	s.storageInstallDir = inst
	s.storageMu.Unlock()
	scope := collectServerStorage(s.storageRoots(inst))
	s.setServerStorage(scope)

	local := reportWithCache(node.RunnerID(runtime), 0,
		fmt.Sprintf(`{"label":"go build cache","kind":"go_build_cache","bytes":1048576,"state":"measured","cache_id":%q,"counted_in_admin":false}`, node.RunnerID(bin)))
	if w := storagePost(h, "private", local); w.Code != 200 {
		t.Fatal("local report must be accepted:", w.Code, w.Body.String())
	}
	var v storageView
	if err := json.Unmarshal(mustBody(t, storageGet(h, "admin", "pass")), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if v.TotalBytes != scope.TotalBytes {
		t.Fatalf("a cache equal to a measured root must not be added twice, want %d got %d", scope.TotalBytes, v.TotalBytes)
	}
}

// TestStorageRunnerRegistryEvictsStale: when the registry is full, a new
// runner replaces the stalest expired report instead of being refused.
func TestStorageRunnerRegistryEvictsStale(t *testing.T) {
	t.Parallel()
	_, clock, h, _, _ := storageServer(t)
	for i := 0; i < 32; i++ {
		if w := storagePost(h, "private", validStorageReport(nodeID(fmt.Sprintf("r%d", i)))); w.Code != 200 {
			t.Fatalf("runner %d must be accepted: %d", i, w.Code)
		}
	}
	clock.Add(45 * time.Minute) // every stored report is now past the stale bound
	if w := storagePost(h, "private", validStorageReport(nodeID("fresh"))); w.Code != 200 {
		t.Fatalf("a fresh runner must evict a stale one at the cap: %d %s", w.Code, w.Body.String())
	}
}

// TestStorageRootsFollowConfiguration: the install shape adds bin,
// releases and preflight only; state counts only when the data dir is
// state or under it; repos is never scanned wholesale; identical paths
// appear once.
func TestStorageRootsFollowConfiguration(t *testing.T) {
	t.Parallel()
	s, _, _, root, project := storageServer(t)
	inst := filepath.Join(t.TempDir(), "install")

	roots := s.storageRoots(inst)
	labels := map[string]bool{}
	for _, r := range roots {
		labels[r.Label] = true
	}
	for _, want := range []string{"bin", "releases", "preflight"} {
		if !labels[want] {
			t.Fatalf("the install scope must include %q, got %v", want, labels)
		}
	}
	if labels["state"] {
		t.Fatal("state must not be scanned when the data dir is not under it")
	}
	if labels["repos"] {
		t.Fatal("repos must never be scanned wholesale")
	}
	for _, r := range roots {
		if strings.HasSuffix(r.Path, "/repos") {
			t.Fatal("a repos root must not be in the scope")
		}
	}

	// The data dir inside <install>/state brings the state root in.
	s2, _, _, _, _ := storageServer(t)
	stateDir := filepath.Join(inst, "state", "data")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s2.root = stateDir
	roots = s2.storageRoots(inst)
	sawState := false
	for _, r := range roots {
		if r.Path == filepath.Join(inst, "state") {
			sawState = true
		}
	}
	if !sawState {
		t.Fatal("a data dir under <install>/state must count the state root")
	}

	// Identical paths are shown once: the data dir also configured as a
	// project path collapses into one root.
	s3, _, _, _, _ := storageServer(t)
	s3.projects[project.Name] = p.Project{Name: project.Name, Path: root}
	roots = s3.storageRoots("")
	seen := 0
	for _, r := range roots {
		if r.Path == root {
			seen++
		}
	}
	if seen != 1 {
		t.Fatalf("identical roots must be shown once, got %d", seen)
	}
	// The duplicate must not double the measured bytes.
	// The duplicate must not double the measured bytes. The fixture
	// itself holds the pre-initialized log index, so measure the delta
	// around the new file instead of an absolute byte total.
	baseBytes := collectServerStorage(s3.storageRoots("")).TotalBytes
	writeBytes(t, filepath.Join(root, "x.bin"), 2<<20)
	scope := collectServerStorage(s3.storageRoots(""))
	if scope.TotalBytes != baseBytes+2<<20 {
		t.Fatalf("a duplicated root must be measured once, got %d", scope.TotalBytes)
	}
}

// TestStorageRootsPreflightOptional: an absent preflight directory is an
// honest missing fact, never a scope failure or a fake zero.
func TestStorageRootsPreflightOptional(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	writeBytes(t, filepath.Join(bin, "f"), 1<<20)
	roots := []storageRootFact{
		{Path: bin, Label: "bin", Kind: "install"},
		{Path: filepath.Join(base, "preflight"), Label: "preflight", Kind: "install"},
	}
	scope := collectServerStorage(roots)
	if scope.State != p.StorageMeasured || scope.TotalBytes != 1<<20 {
		t.Fatalf("an optional missing preflight must not degrade the scope, got %+v", scope)
	}
	for _, d := range scope.Dirs {
		if d.Label == "preflight" && (d.State == p.StorageMeasured || d.Reason == "") {
			t.Fatalf("a missing preflight must be an honest missing fact, got %+v", d)
		}
	}
}

// TestPlainDirChainAcceptsSystemTmpVarAlias: when this host's temp root
// really is reachable through the standard /tmp or /var alias (macOS's
// /private/tmp, /private/var), a fact path through that alias is
// legitimate and must work; a custom TMPDIR with no such alias is
// supported too — the plain path simply stands on its own. Any other
// symlinked component stays refused.
func TestPlainDirChainAcceptsSystemTmpVarAlias(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fact := []byte(`{"at":"2026-12-20T00:04:00Z","consecutive_failures":0,"reason":"ok"}`)
	if err := os.WriteFile(filepath.Join(dir, "deploy.json"), fact, 0o600); err != nil {
		t.Fatal(err)
	}
	// The plain path is always accepted and always readable.
	if !plainDirChain(dir) {
		t.Fatalf("the plain path %q must be accepted", dir)
	}
	if data, ok := readFactFile(filepath.Join(dir, "deploy.json")); !ok || string(data) != string(fact) {
		t.Fatal("a fact file must be readable through the plain path")
	}
	// When the host actually has a /tmp or /var alias for this temp root,
	// the alias path is accepted and the fact file stays readable there.
	if alias := hostAliasPath(t, dir); alias != "" {
		if !plainDirChain(alias) {
			t.Fatalf("the standard system alias path %q must be accepted", alias)
		}
		if data, ok := readFactFile(filepath.Join(alias, "deploy.json")); !ok || string(data) != string(fact) {
			t.Fatal("a fact file must be readable through the system alias path")
		}
	}
	// Any other symlinked component is still refused.
	link := filepath.Join(root, "link")
	other := filepath.Join(root, "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if plainDirChain(filepath.Join(link, "deep")) {
		t.Fatal("a non-system symlinked directory must stay refused")
	}
}

// hostAliasPath renders path through the leading /tmp or /var alias of
// the host when the alias really exists for this path — by resolving the
// actual symlinks, never by assuming the temp root lives under /tmp or
// /var (a custom TMPDIR has no such rendering and returns "").
func hostAliasPath(t *testing.T, path string) string {
	t.Helper()
	path = filepath.Clean(path)
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	for _, root := range []string{"/tmp", "/var"} {
		aliasReal, err := filepath.EvalSymlinks(root)
		if err != nil || aliasReal == root {
			continue // a real directory: no alias on this host
		}
		for _, p := range []string{path, real} {
			if p == aliasReal || strings.HasPrefix(p, aliasReal+string(filepath.Separator)) {
				return root + p[len(aliasReal):]
			}
		}
	}
	return ""
}

// TestTrendWriteRefusesSymlinkedStorageParent: a symlinked storage
// directory redirects nothing — the trend write refuses instead of
// writing through the link to an outside directory.
func TestTrendWriteRefusesSymlinkedStorageParent(t *testing.T) {
	t.Parallel()
	s, _, _, root, _ := storageServer(t)
	real := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "storage")); err != nil {
		t.Fatal(err)
	}
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 100, State: p.StorageMeasured, Dirs: []storageDirFact{}})
	s.recordStorageTrend()
	if _, err := os.Stat(filepath.Join(real, "trend.json")); err == nil {
		t.Fatal("the trend must not be written through a symlinked storage directory")
	}
}

// TestStorageSnapshotConcurrentGETsNoRace: two concurrent GETs must not
// mutate each other's share of the scope directories — the deep copy is
// what keeps this race-free (run with -race).
func TestStorageSnapshotConcurrentGETsNoRace(t *testing.T) {
	t.Parallel()
	s, _, h, _, _ := storageServer(t)
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 3000, State: p.StorageMeasured, Dirs: []storageDirFact{
		{Label: "server data", Kind: "server_data", Bytes: 2000, State: p.StorageMeasured},
		{Label: "demo", Kind: "project", Bytes: 1000, State: p.StorageMeasured},
	}})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				w := storageGet(h, "admin", "pass")
				if w.Code != 200 {
					t.Error("concurrent GET must be 200:", w.Code)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// TestStorageFactCauseClassification: git and deploy fact reasons are
// classified into the fixed safe categories — real fixed phrases pass,
// protection reasons are never shown as failures, and arbitrary text
// with paths, tokens or claim keys degrades to the fixed unknown.
func TestStorageFactCauseClassification(t *testing.T) {
	t.Parallel()
	pass := map[string]string{
		"ok":                               "ok",
		"prune failed":                     "prune failed",
		"active lease: mutations deferred": "active lease: mutations deferred",
		"project busy: maintenance skipped under the lock":               "reclaim failed: lock held",
		"kept worktree registration: registrations are live":             "kept worktree registration",
		"branch moved forward: candidate re-queued":                      "branch advanced",
		"reference ownership unclear":                                    "reference ownership unclear",
		"deploy blocked: release pinned":                                 "deploy blocked",
		"kept task/branch-x: branch moved past the delivered tip":        "branch advanced",
		"kept task/branch-x: no confirmed delivered record":              "保留：无已确认交付记录",
		"kept task/branch-x: another record still references the branch": "保留：其他记录仍引用分支",
		"aborted: the protection set is unknown":                         "reclaim failed",
		"releases: unlink failed (permission denied)":                    "reclaim failed",
		"repository layout untrusted: maintenance stopped":               "collection failed",
		"baseline ref unreadable: maintenance stopped":                   "collection failed",
	}
	for raw, want := range pass {
		if got := storageFactCause(raw); got != want {
			t.Fatalf("cause %q must classify as %q, got %q", raw, want, got)
		}
	}
	for _, raw := range []string{
		"open /Users/secret/x: permission denied",
		"token ghp_abcdefghijklmnopqrstuvwxyz123456 leaked",
		"48hex6789abcdef0123456789abcdef0123456789abcdef0123 failed",
		"claim dead for claim#ab12… somewhere",
		"git -C /private/var/repo failed",
	} {
		if got := storageFactCause(raw); got != "unknown" {
			t.Fatalf("attack-shaped cause %q must degrade to the fixed unknown, got %q", raw, got)
		}
	}
}

// TestStorageFactReasonsNeverLeakThroughView: an attack-shaped git or
// deploy reason in a fact file never reaches the view raw — the fixed
// unknown category is shown instead.
func TestStorageFactReasonsNeverLeakThroughView(t *testing.T) {
	t.Parallel()
	_, clock, h, root, project := storageServer(t)
	dir := filepath.Join(root, "storage")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := clock.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	git := fmt.Sprintf(`{%q:{"at":%q,"consecutive_failures":3,"reason":"open /Users/secret/repo: token ghp_abcdefghijklmnopqrstuvwxyz123456"}}`, project.Name, now)
	if err := os.WriteFile(filepath.Join(dir, "git.json"), []byte(git), 0o600); err != nil {
		t.Fatal(err)
	}
	deploy := fmt.Sprintf(`{"at":%q,"consecutive_failures":3,"reason":"48hex6789abcdef0123456789abcdef0123456789abcdef0123 /abs/path claim#deadbeef…"}`, now)
	if err := os.WriteFile(filepath.Join(dir, "deploy.json"), []byte(deploy), 0o600); err != nil {
		t.Fatal(err)
	}
	w := storageGet(h, "admin", "pass")
	body := w.Body.String()
	for _, secret := range []string{"/Users/secret", "ghp_", "48hex6789", "/abs/path", "claim#deadbeef"} {
		if strings.Contains(body, secret) {
			t.Fatalf("the view must never leak %q from a fact reason", secret)
		}
	}
	if !strings.Contains(body, `"reason":"unknown"`) {
		t.Fatal("unclassifiable fact reasons must show the fixed unknown:", body)
	}
}

// TestStorageAdminTotalAlertNeedsMeasured: an estimated total never
// claims the 30 GiB admin threshold; a measured one names the largest
// directory object.
func TestStorageAdminTotalAlertNeedsMeasured(t *testing.T) {
	t.Parallel()
	s, _, h, _, _ := storageServer(t)
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 0, State: p.StorageMeasured, Dirs: []storageDirFact{}})
	rep := strings.Replace(validStorageReport(nodeID("a")), `"admin_bytes":1000`, fmt.Sprintf(`"admin_bytes":%d`, 31<<30), 1)
	// Mark the runner's admin estimated: the total becomes estimated.
	rep = strings.Replace(rep, `"admin_state":"measured"`, `"admin_state":"estimated"`, 1)
	if w := storagePost(h, "private", rep); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	for _, a := range mustAlerts(t, storageGet(h, "admin", "pass")) {
		if a.Kind == "admin_total" {
			t.Fatal("an estimated total must not claim the 30 GiB threshold")
		}
	}

	s2, _, h2, _, _ := storageServer(t)
	s2.setServerStorage(&serverStorageScope{At: s2.now(), TotalBytes: 0, State: p.StorageMeasured, Dirs: []storageDirFact{
		{Label: "server data", Kind: "server_data", Bytes: 20 << 30, State: p.StorageMeasured},
	}})
	rep2 := strings.Replace(validStorageReport(nodeID("a")), `"admin_bytes":1000`, fmt.Sprintf(`"admin_bytes":%d`, 31<<30), 1)
	if w := storagePost(h2, "private", rep2); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	var saw bool
	for _, a := range mustAlerts(t, storageGet(h2, "admin", "pass")) {
		if a.Kind == "admin_total" {
			saw = true
			if !strings.Contains(a.Detail, "server data") {
				t.Fatal("the admin-total alert must name the concrete object:", a.Detail)
			}
		}
	}
	if !saw {
		t.Fatal("a measured total over 30 GiB must alert")
	}
}

// TestNodeCollectToServerIntegration: a real node collection over a real
// runtime tree — a flocked spool lock (live team), an unarchived pending
// event, an owned managed build cache — posted to the real exec route,
// must show the protection reasons verbatim, never a dead-residue alert,
// and a measured cache. No handwritten JSON.
func TestNodeCollectToServerIntegration(t *testing.T) {
	// t.Setenv cannot coexist with t.Parallel; this fixture must clear
	// GOCACHE, so it stays serial.
	t.Setenv("GOCACHE", "") // the collection must use the configured cache only
	base := t.TempDir()
	runtime := filepath.Join(base, "runtime")
	cache := filepath.Join(base, "gocache")
	if err := os.MkdirAll(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)

	// A live team: held spool lock, well past the grace bound.
	live := filepath.Join(runtime, strings.Repeat("ab", 24))
	if err := os.MkdirAll(live, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(live, "spool.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal("flock:", err)
	}
	if err := os.Chtimes(live, old, old); err != nil {
		t.Fatal(err)
	}

	// A pending team: free lock, unarchived pending events.
	pending := filepath.Join(runtime, strings.Repeat("cd", 24))
	if err := os.MkdirAll(pending, 0o700); err != nil {
		t.Fatal(err)
	}
	pf, err := os.OpenFile(filepath.Join(pending, "spool.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	pf.Close()
	if err := os.WriteFile(filepath.Join(pending, "pending-1.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(pending, old, old); err != nil {
		t.Fatal(err)
	}

	// An owned managed build cache with real bytes.
	layout, err := gocache.Resolve("", cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, filepath.Join(cache, "blob"), 4096)
	markerSt, err := os.Stat(filepath.Join(cache, gocache.Marker))
	if err != nil {
		t.Fatal("the managed cache marker must exist after Ensure:", err)
	}
	cacheTotal := 4096 + markerSt.Size()

	rep := node.CollectStorageSnapshot(node.Config{Runtime: runtime, GoBuildCache: cache}, time.Now().UTC(), 0, "")
	if rep.AdminState != p.StorageMeasured {
		t.Fatalf("a walkable runtime must report measured, got %q (%+v)", rep.AdminState, rep)
	}

	_, clock, h, _, _ := storageServer(t)
	// The server's fake clock must agree with the real report's real
	// time, or the ingest would read the report as arriving from the
	// future and refuse it.
	clock.cur = rep.At
	body, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if w := storagePost(h, "private", string(body)); w.Code != 200 {
		t.Fatal("a real node report must be accepted:", w.Code, w.Body.String())
	}
	w := storageGet(h, "admin", "pass")
	if w.Code != 200 {
		t.Fatal("GET must be 200:", w.Code)
	}
	var v storageView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal("view JSON:", err)
	}
	if len(v.Runners) != 1 {
		t.Fatal("the collected runner must be visible:", w.Body.String())
	}
	alive := map[string]bool{}
	for _, ws := range v.Runners[0].Workspaces {
		alive[ws.Reason] = true
		if ws.ConfirmedDead {
			t.Fatalf("a live or pending team must never be confirmed dead: %+v", ws)
		}
	}
	if !alive["spool lock held: live team (active or waiting)"] {
		t.Fatalf("the live-team protection reason must reach the view verbatim: %+v", v.Runners[0].Workspaces)
	}
	if !alive["unarchived pending events"] {
		t.Fatalf("the pending protection reason must reach the view verbatim: %+v", v.Runners[0].Workspaces)
	}
	if v.Runners[0].BuildCache == nil || v.Runners[0].BuildCache.State != p.StorageMeasured || v.Runners[0].BuildCache.Bytes != cacheTotal {
		t.Fatalf("the owned cache must be measured at its exact real size (%d incl. marker): %+v", cacheTotal, v.Runners[0].BuildCache)
	}
	for _, a := range v.Alerts {
		if a.Kind == "dead_residue" {
			t.Fatal("protected teams must not raise the dead-residue alert")
		}
	}
	// The end-to-end total is exact: the measured cache plus the admin
	// bytes — here exactly the two bytes of the unarchived pending-1.json
	// ({}), the only regular files the runtime holds.
	if v.TotalState != p.StorageMeasured || v.TotalBytes != cacheTotal+2 {
		t.Fatalf("the end-to-end total must be measured and exactly cache %d + 2 pending bytes, got %d %q", cacheTotal, v.TotalBytes, v.TotalState)
	}
}

// TestStorageRuntimeOtherLabelIsFixed: runtime_other entries carry only
// the fixed display label; free text, tokens and paths are refused.
func TestStorageRuntimeOtherLabelIsFixed(t *testing.T) {
	t.Parallel()
	_, _, h, _, _ := storageServer(t)
	ok := reportWithCache(nodeID("a"), 1000, `{"label":"runtime other","kind":"runtime_other","bytes":10,"state":"measured"}`)
	if w := storagePost(h, "private", ok); w.Code != 200 {
		t.Fatal("the fixed runtime_other label must be accepted:", w.Code, w.Body.String())
	}
	for _, label := range []string{
		"tmp misc",
		"token ghp_x /abs/path",
		"session#" + strings.Repeat("ab", 16),
	} {
		body := reportWithCache(nodeID("b"), 1000, fmt.Sprintf(`{"label":%q,"kind":"runtime_other","bytes":10,"state":"measured"}`, label))
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("free-text runtime_other label %q must be 422, got %d", label, w.Code)
		}
	}
	// A workspace label with a token or absolute path is refused too.
	for _, label := range []string{"/abs/path", "token ghp_abcdef claim"} {
		body := reportWithCache(nodeID("c"), 1000, fmt.Sprintf(`{"label":%q,"kind":"workspace","bytes":10,"state":"measured"}`, label))
		if w := storagePost(h, "private", body); w.Code != 422 {
			t.Fatalf("attack-shaped workspace label %q must be 422, got %d", label, w.Code)
		}
	}
}
