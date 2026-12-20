package server

// Server-side install-scope collection (#597): the scope comes only
// from the real configuration — the <install>/etc/server.json shape
// adds the standard install directories, never a guessed HOME; nested
// roots and hard links are deduplicated, symlinks are protected and a
// missing root or a failed subdirectory walk degrades with a cause
// instead of reporting a healthy zero.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func writeBytes(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestStorageInstallRootsFromConfigShape: a <install>/etc/server.json
// config path yields the standard install directories plus the data dir
// and project paths; any other config shape yields only the data dir and
// the projects — HOME and any parent are never guessed.
func TestStorageInstallRootsFromConfigShape(t *testing.T) {
	t.Parallel()
	s, _, _, root, project := storageServer(t)
	if got := storageInstallRoots(filepath.Join(root, "etc", "server.json")); got != root {
		t.Fatalf("the install root must be the parent of etc, got %q", got)
	}
	if got := storageInstallRoots(filepath.Join(root, "server.json")); got != "" {
		t.Fatalf("a bare server.json has no install shape, got %q", got)
	}
	if got := storageInstallRoots(filepath.Join(root, "etc", "runner.json")); got != "" {
		t.Fatalf("a non-server config must not define the install scope, got %q", got)
	}

	// With an install root, bin, releases and preflight join the scope;
	// state and repos are only reached through the real configuration
	// (see TestStorageRootsFollowConfiguration).
	inst := filepath.Join(root, "install")
	for _, name := range []string{"bin", "releases", "preflight", "state", "repos"} {
		writeBytes(t, filepath.Join(inst, name, "f"), 1)
	}
	writeBytes(t, filepath.Join(inst, "releases", "nested-project"), 1) // a project nested under releases
	roots := s.storageRoots(inst)
	seen := map[string]bool{}
	for _, r := range roots {
		seen[r.Label] = true
		if r.Kind == "install" && (r.Label == "state" || r.Label == "repos") {
			t.Fatalf("%s must not be scanned outside the configured data scope", r.Label)
		}
	}
	for _, want := range []string{"bin", "releases", "preflight", "server data", project.Name} {
		if !seen[want] {
			t.Fatalf("install scope must include %q, got %v", want, seen)
		}
	}
	// Without an install shape, only the data dir and projects.
	roots = s.storageRoots("")
	for _, r := range roots {
		if r.Kind == "install" {
			t.Fatal("a scope without an install shape must not add install directories")
		}
	}
}

// TestServerStorageCollectorScopes proves the collector measures only
// configured roots, excludes the proxy facts, deduplicates nested roots
// and hard links, refuses to follow symlinks and reports a missing root
// as unknown — never as a measured zero.
func TestServerStorageCollectorScopes(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	writeBytes(t, filepath.Join(dataDir, "leases", "a.json"), 3<<20)
	writeBytes(t, filepath.Join(dataDir, "state", "proxy", "cache.bin"), 5<<20) // excluded
	writeBytes(t, filepath.Join(dataDir, "etc", "clickvibe-proxy.yaml"), 1<<20) // excluded
	proj := filepath.Join(base, "proj")
	writeBytes(t, filepath.Join(proj, "b.bin"), 2<<20)
	// Hard link shared across both roots: counted once.
	writeBytes(t, filepath.Join(dataDir, "shared.bin"), 4<<20)
	if err := os.Link(filepath.Join(dataDir, "shared.bin"), filepath.Join(proj, "shared.bin")); err != nil {
		t.Fatal(err)
	}
	// A symlinked file is protected: never followed, never counted twice.
	writeBytes(t, filepath.Join(dataDir, "real.bin"), 8<<20)
	if err := os.Symlink(filepath.Join(dataDir, "real.bin"), filepath.Join(proj, "alias.bin")); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(base, "missing")

	roots := []storageRootFact{
		{Path: dataDir, Label: "server data", Kind: "server_data"},
		{Path: proj, Label: "demo", Kind: "project"},
		{Path: missing, Label: "gone", Kind: "project"},
	}
	scope := collectServerStorage(roots)
	if scope.State != p.StorageMeasured {
		t.Fatal("a walkable scope must be measured:", scope.State)
	}
	var total int64
	var sawMissing bool
	for _, d := range scope.Dirs {
		switch d.Label {
		case "server data":
			// 3+4+8 MiB; the proxy facts are excluded.
			if d.State != p.StorageMeasured || d.Bytes != 15<<20 {
				t.Fatalf("server data must be 15MiB measured, got %d %s", d.Bytes, d.State)
			}
			total += d.Bytes
		case "demo":
			// The hard link counts once and the symlink is not followed:
			// only the 2MiB file is new here.
			if d.State != p.StorageMeasured || d.Bytes != 2<<20 {
				t.Fatalf("project must count 2MiB, got %d %s", d.Bytes, d.State)
			}
			total += d.Bytes
		case "gone":
			sawMissing = true
			if d.State == p.StorageMeasured || d.Bytes != 0 || d.Reason == "" {
				t.Fatal("a missing root must not be reported as a measured zero:", d)
			}
		}
	}
	if !sawMissing {
		t.Fatal("all roots must be present in the fact list")
	}
	if total != scope.TotalBytes || total != 17<<20 {
		t.Fatalf("total must be 17MiB, got %d", scope.TotalBytes)
	}
	// Directory shares are global percentages of the measured scope.
	for _, d := range scope.Dirs {
		if d.State == p.StorageMeasured && d.Bytes == 15<<20 && d.SharePct != 100*float64(15<<20)/float64(17<<20) {
			t.Fatalf("share_pct must be the global share, got %v", d.SharePct)
		}
	}
	for _, d := range scope.Dirs {
		if strings.Contains(strings.ToLower(d.Label), "proxy") {
			t.Fatal("proxy subtrees must be excluded, not reported")
		}
	}
}

// TestServerStorageCollectorPartialFailure: one root's walk failure
// degrades that root with a cause while every other root keeps its
// measured numbers and the scope stays measured overall.
func TestServerStorageCollectorPartialFailure(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	okA, okB := filepath.Join(base, "a"), filepath.Join(base, "b")
	writeBytes(t, filepath.Join(okA, "f"), 1<<20)
	writeBytes(t, filepath.Join(okB, "f"), 2<<20)
	broken := filepath.Join(base, "broken")
	roots := []storageRootFact{
		{Path: okA, Label: "a", Kind: "server_data"},
		{Path: broken, Label: "broken", Kind: "project"},
		{Path: okB, Label: "b", Kind: "project"},
	}
	orig := scopeWalk()
	hook := func(root string, seen map[[2]uint64]bool) (int64, error) {
		if root == broken {
			return 0, fmt.Errorf("read %s: permission denied", root)
		}
		return orig(root, seen)
	}
	walkScope.Store(&hook)
	defer walkScope.Store(nil)
	scope := collectServerStorage(roots)
	if scope.State != p.StorageMeasured {
		t.Fatal("a partially failed scope must stay measured over its good roots:", scope.State)
	}
	states := map[string]storageDirFact{}
	for _, d := range scope.Dirs {
		states[d.Label] = d
	}
	if d := states["broken"]; d.State != p.StorageUnknown || d.Reason == "" {
		t.Fatalf("the failed root must be degraded with a cause, got %+v", d)
	}
	if d := states["a"]; d.State != p.StorageMeasured || d.Bytes != 1<<20 {
		t.Fatalf("the healthy root must keep its measurement, got %+v", d)
	}
	if d := states["b"]; d.State != p.StorageMeasured || d.Bytes != 2<<20 {
		t.Fatalf("the other healthy root must keep its measurement, got %+v", d)
	}
	if scope.TotalBytes != 3<<20 {
		t.Fatalf("the total must sum only the measured roots, got %d", scope.TotalBytes)
	}
}

// TestStorageCollectorLifecycleAndCombinedAlert runs the asynchronous
// collector through its real entry point and proves the combined
// admin-total alert crosses the 30 GiB threshold with measured values.
func TestStorageCollectorLifecycleAndCombinedAlert(t *testing.T) {
	t.Parallel()
	s, _, h, root, _ := storageServer(t)
	s.storageCollectFirstWait = 5 * time.Millisecond
	s.storageCollectInterval = 10 * time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.RunStorageCollector(ctx, filepath.Join(root, "etc", "server.json"))
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		s.storageMu.Lock()
		ready := s.serverStorage != nil
		s.storageMu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the collector never produced a first scope")
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the collector did not stop with its context")
	}

	// Combined: server scope 2 GiB + runner 29 GiB crosses 30 GiB.
	s.setServerStorage(&serverStorageScope{At: s.now(), TotalBytes: 2 << 30, State: p.StorageMeasured, Dirs: []storageDirFact{}})
	rep := strings.Replace(validStorageReport(nodeID("a")), `"admin_bytes":1000`, fmt.Sprintf(`"admin_bytes":%d`, 29<<30), 1)
	if w := storagePost(h, "private", rep); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	w := storageGet(h, "admin", "pass")
	var saw bool
	for _, a := range mustAlerts(t, w) {
		if a.Kind == "admin_total" {
			saw = true
			if !strings.Contains(a.Detail, "31") && !strings.Contains(a.Detail, "30") {
				t.Fatal("the alert must carry the measured size:", a.Detail)
			}
		}
	}
	if !saw {
		t.Fatal("the combined admin total over 30 GiB must alert")
	}
	// 29 GiB alone stays below the threshold.
	s2, _, h2, _, _ := storageServer(t)
	s2.setServerStorage(&serverStorageScope{At: s2.now(), TotalBytes: 0, State: p.StorageMeasured, Dirs: []storageDirFact{}})
	if w := storagePost(h2, "private", rep); w.Code != 200 {
		t.Fatal("report must be accepted:", w.Code)
	}
	for _, a := range mustAlerts(t, storageGet(h2, "admin", "pass")) {
		if a.Kind == "admin_total" {
			t.Fatal("29 GiB alone must not alert")
		}
	}
}
