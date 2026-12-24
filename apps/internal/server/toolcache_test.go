package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestIngestStorageToolCacheValidationAndSummary(t *testing.T) {
	s, clock, _, _, _ := storageServer(t)
	now := clock.Now().UTC()
	runnerID := node.RunnerID("/srv/runner-a")
	goID := node.RunnerID("/srv/cache/go-build")
	toolID := node.RunnerID("/srv/cache/tools")

	makeRep := func(entries []p.StorageEntry) p.StorageReport {
		return p.StorageReport{
			ID:         runnerID,
			At:         now,
			AdminBytes: 1000,
			AdminState: p.StorageMeasured,
			Disk:       p.StorageDisk{State: p.StorageMeasured, TotalBytes: 10000, FreeBytes: 5000},
			Entries:    entries,
		}
	}

	// Reject bad label.
	if err := s.ingestStorage(makeRep([]p.StorageEntry{
		{Label: "wrong", Kind: p.StorageToolCache, Bytes: 50, State: p.StorageMeasured, CacheID: toolID},
	})); err == nil {
		t.Fatal("bad tool_cache label must be rejected")
	}

	// Reject duplicate tool_cache entry.
	if err := s.ingestStorage(makeRep([]p.StorageEntry{
		{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 50, State: p.StorageMeasured, CacheID: toolID},
		{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 60, State: p.StorageMeasured, CacheID: toolID},
	})); err == nil {
		t.Fatal("duplicate tool_cache entry must be rejected")
	}

	// Accept valid go_build_cache + tool_cache and include both in summary totals.
	if err := s.ingestStorage(makeRep([]p.StorageEntry{
		{Label: storageCacheLabel, Kind: p.StorageGoBuildCache, Bytes: 200, State: p.StorageMeasured, CacheID: goID},
		{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 300, State: p.StorageMeasured, CacheID: toolID},
	})); err != nil {
		t.Fatalf("valid tool_cache report rejected: %v", err)
	}
	s.storageMu.Lock()
	sum := s.storageSummaryLocked(now)
	s.storageMu.Unlock()
	if sum.BuildCacheBytes != 500 || sum.TotalBytes != 1500 {
		t.Fatalf("summary = %+v, want BuildCacheBytes=500 TotalBytes=1500", sum)
	}

	// CountedInAdmin excludes tool cache bytes from TotalBytes while keeping BuildCacheBytes.
	now = now.Add(time.Second)
	if err := s.ingestStorage(p.StorageReport{
		ID:         runnerID,
		At:         now,
		AdminBytes: 1300,
		AdminState: p.StorageMeasured,
		Disk:       p.StorageDisk{State: p.StorageMeasured, TotalBytes: 10000, FreeBytes: 5000},
		Entries: []p.StorageEntry{
			{Label: storageCacheLabel, Kind: p.StorageGoBuildCache, Bytes: 200, State: p.StorageMeasured, CacheID: goID},
			{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 300, State: p.StorageMeasured, CacheID: toolID, CountedInAdmin: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	s.storageMu.Lock()
	sum = s.storageSummaryLocked(now)
	s.storageMu.Unlock()
	if sum.BuildCacheBytes != 500 || sum.TotalBytes != 1500 {
		t.Fatalf("counted-in-admin summary = %+v, want BuildCacheBytes=500 TotalBytes=1500", sum)
	}

	// Lazily-created missing tool cache (external and nested) keeps TotalState measured.
	for _, counted := range []bool{false, true} {
		now = now.Add(time.Second)
		if err := s.ingestStorage(p.StorageReport{
			ID:         runnerID,
			At:         now,
			AdminBytes: 1000,
			AdminState: p.StorageMeasured,
			Disk:       p.StorageDisk{State: p.StorageMeasured, TotalBytes: 10000, FreeBytes: 5000},
			Entries: []p.StorageEntry{
				{Label: storageCacheLabel, Kind: p.StorageGoBuildCache, Bytes: 200, State: p.StorageMeasured, CacheID: goID},
				{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 0, State: p.StorageMissing, Reason: "the configured tool cache path does not exist", CacheID: toolID, CountedInAdmin: counted},
			},
		}); err != nil {
			t.Fatal(err)
		}
		s.storageMu.Lock()
		sum = s.storageSummaryLocked(now)
		s.storageMu.Unlock()
		if sum.TotalState != p.StorageMeasured || sum.BuildCacheBytes != 200 || sum.TotalBytes != 1200 {
			t.Fatalf("missing tool cache (counted=%v) degraded total: %+v", counted, sum)
		}
	}

	// Unknown or estimated tool cache still degrades TotalState to estimated.
	for _, st := range []string{p.StorageUnknown, p.StorageEstimated} {
		now = now.Add(time.Second)
		if err := s.ingestStorage(p.StorageReport{
			ID:         runnerID,
			At:         now,
			AdminBytes: 1000,
			AdminState: p.StorageMeasured,
			Disk:       p.StorageDisk{State: p.StorageMeasured, TotalBytes: 10000, FreeBytes: 5000},
			Entries: []p.StorageEntry{
				{Label: storageCacheLabel, Kind: p.StorageGoBuildCache, Bytes: 200, State: p.StorageMeasured, CacheID: goID},
				{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 0, State: st, Reason: "walk failed", CacheID: toolID},
			},
		}); err != nil {
			t.Fatal(err)
		}
		s.storageMu.Lock()
		sum = s.storageSummaryLocked(now)
		s.storageMu.Unlock()
		if sum.TotalState != p.StorageEstimated {
			t.Fatalf("%s tool cache must degrade TotalState to estimated, got %+v", st, sum)
		}
	}
}

func TestLocalRunnerScopeDedupsContainedToolCache(t *testing.T) {
	s, clock, _, root, _ := storageServer(t)
	install := t.TempDir()
	runtime := filepath.Join(install, "runtime")
	goCache := filepath.Join(root, "cache", "go-build")
	tools := gocache.ToolCacheRoot(goCache)
	if err := os.MkdirAll(filepath.Join(install, "etc"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runtime, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tools, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := `{"runtime":` + `"` + runtime + `"` + `,"go_build_cache":` + `"` + goCache + `"` + `}`
	if err := os.WriteFile(filepath.Join(install, "etc", "runner.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	s.storageInstallDir = install
	s.storageMu.Lock()
	lr := s.localRunnerScopeLocked()
	s.storageMu.Unlock()
	if lr == nil || lr.toolCacheID != node.RunnerID(tools) || !lr.toolCacheContained {
		t.Fatalf("unexpected local runner scope: %+v", lr)
	}
	// Reporting the contained tool cache with CountedInAdmin: false must not double-count.
	now := clock.Now().UTC()
	if err := s.ingestStorage(p.StorageReport{
		ID:         lr.id,
		At:         now,
		AdminBytes: 1000,
		AdminState: p.StorageMeasured,
		Disk:       p.StorageDisk{State: p.StorageMeasured, TotalBytes: 10000, FreeBytes: 5000},
		Entries: []p.StorageEntry{
			{Label: p.StorageToolCacheLabel, Kind: p.StorageToolCache, Bytes: 400, State: p.StorageMeasured, CacheID: lr.toolCacheID},
		},
	}); err != nil {
		t.Fatal(err)
	}
	s.storageMu.Lock()
	sum := s.storageSummaryLocked(now)
	s.storageMu.Unlock()
	if sum.BuildCacheBytes != 0 || sum.TotalBytes != 1000 {
		t.Fatalf("contained tool cache double-counted: %+v", sum)
	}
}
