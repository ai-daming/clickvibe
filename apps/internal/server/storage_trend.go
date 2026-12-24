package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The unified global summary and the bounded seven-day trend (#597):
// one aggregation feeds the trend, the alerts and the view; a sample
// is never recorded from an invalid state and the window is today plus
// the previous six calendar days.

// storageSummary is the one unified aggregation used by the trend, the
// alerts and the view. AdminBytes is the fresh server scope total plus
// every fresh runner's admin bytes; BuildCacheBytes is the trend's
// dedicated cache metering — the max measured bytes per anonymous cache
// id, including caches a reporter proved already counted into its admin
// root; TotalBytes adds on top only the caches not already counted, so a
// cache is never billed twice. A runner configured on this
// very install — recognised by the same anonymous id rule from its
// etc/runner.json, never by a reported path — is not added on top of the
// server's own measurement, so a colocated runtime or cache inside the
// managed scope is never billed twice. Called with storageMu held.
func (s *Server) storageSummaryLocked(now time.Time) storageSummary {
	// Unknown stays explicit: a state with no measured evidence behind it
	// is reported as unknown, never as an empty string or a fake zero.
	sum := storageSummary{CacheState: p.StorageUnknown, DiskState: p.StorageUnknown}
	contributors := 0
	allMeasured := true
	// A known server root whose facts are stale or unknown is missing
	// from the total: the state can never claim a complete measurement.
	scopeKnown := false
	scopeCounted := false
	if s.serverStorage != nil {
		scopeKnown = true
		if now.Sub(s.serverStorage.At) <= storageStaleAfter && s.serverStorage.State != p.StorageUnknown {
			sum.AdminBytes += s.serverStorage.TotalBytes
			contributors++
			scopeCounted = true
			if s.serverStorage.State != p.StorageMeasured {
				allMeasured = false
			}
			// One failed directory beside valid ones keeps the scope's
			// bytes but not its completeness: the total undercounts that
			// directory, so the global state can never claim measured.
			// An optional missing root (preflight) is an honest missing
			// fact and does not degrade the measured bytes that exist.
			for _, d := range s.serverStorage.Dirs {
				if d.State == p.StorageUnknown && d.Reason != "missing" {
					allMeasured = false
				}
			}
		}
	}
	local := s.localRunnerScopeLocked()
	localReported := false
	cacheBytes := map[string]int64{}
	countedKeys := map[string]bool{}
	cacheMeasured := false
	cacheUnmeasured := false
	diskMeasured := false
	for _, rep := range s.storageReports {
		if rep.staleAt(now) {
			// A stale runner beside fresh ones is a known root missing
			// from this sample: the state can never claim a complete
			// measurement while its last facts are expired.
			allMeasured = false
			continue
		}
		if rep.Disk.State == p.StorageMeasured {
			diskMeasured = true
		}
		// The colocated runner's admin scope is inside the server's own
		// measured roots; adding it again would double the install. The
		// runner's own external dedicated cache is still counted below.
		isLocal := local != nil && rep.ID == local.id
		if isLocal {
			localReported = true
		}
		skipAdmin := isLocal && local.runtimeContained
		if !skipAdmin {
			sum.AdminBytes += rep.AdminBytes
			contributors++
			if rep.AdminState != p.StorageMeasured {
				allMeasured = false
			}
		}
		for _, e := range rep.Entries {
			if e.Kind != p.StorageGoBuildCache && e.Kind != p.StorageToolCache {
				continue
			}
			key := e.CacheID
			if key == "" {
				key = e.Label
			}
			if e.CountedInAdmin {
				// Some reporter proved this cache already inside an admin
				// root: the global total excludes it regardless of which
				// report arrived first, but the trend's dedicated cache
				// metering still measures it — the max real measurement
				// across the reports sharing the cache id.
				countedKeys[key] = true
				switch {
				case e.State == p.StorageMeasured:
					if e.Bytes > cacheBytes[key] {
						cacheBytes[key] = e.Bytes
					}
					cacheMeasured = true
				case e.Kind == p.StorageToolCache && e.State == p.StorageMissing:
					// The sibling tool cache is created lazily on first
					// use: an absent directory holds zero bytes and does
					// not make measured totals estimated.
				default:
					cacheUnmeasured = true
				}
				continue
			}
			if local != nil && ((local.cacheContained && e.CacheID == local.cacheID) || (local.toolCacheContained && e.CacheID == local.toolCacheID)) {
				continue // already inside the server's own measured scope
			}
			// Only a measured entry carries countable bytes; unknown or
			// estimated caches keep totals honest, while a not-yet-created
			// sibling tool cache is an optional zero-byte fact.
			switch {
			case e.State == p.StorageMeasured:
				if e.Bytes > cacheBytes[key] {
					cacheBytes[key] = e.Bytes
				}
				cacheMeasured = true
			case e.Kind == p.StorageToolCache && e.State == p.StorageMissing:
			default:
				cacheUnmeasured = true
			}
		}
	}
	// Known roots missing from the total keep the state honest: a fully
	// measured total needs every known contributor fresh and measured.
	if scopeKnown && !scopeCounted {
		allMeasured = false
	}
	if local != nil && !localReported {
		allMeasured = false
	}
	if cacheUnmeasured {
		allMeasured = false
	}
	// BuildCacheBytes is the trend's dedicated cache metering: the max
	// measured bytes per cache id across reporters, counted-in-admin ones
	// included. The global total adds only the caches that no reporter
	// proved already counted into an admin root, so nothing is billed
	// twice and the order the Go map happens to visit reports in decides
	// nothing.
	var countedCacheBytes int64
	for key, b := range cacheBytes {
		sum.BuildCacheBytes += b
		if countedKeys[key] {
			countedCacheBytes += b
		}
	}
	sum.TotalBytes = sum.AdminBytes + sum.BuildCacheBytes - countedCacheBytes
	if cacheMeasured {
		sum.CacheState = p.StorageMeasured
	}
	if diskMeasured {
		sum.DiskState = p.StorageMeasured
	}
	switch {
	case contributors == 0 && !cacheMeasured:
		sum.TotalState = p.StorageUnknown
	case allMeasured:
		sum.TotalState = p.StorageMeasured
	default:
		sum.TotalState = p.StorageEstimated
	}
	return sum
}

// trendBucket is the trend's UTC retention bucket: one sample per ten
// minutes, the last one written.
const trendBucket = 10 * time.Minute

// storageSummary is the mutex-taking form for callers outside the lock.
func (s *Server) storageSummary(now time.Time) storageSummary {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	return s.storageSummaryLocked(now)
}

// localRunnerScope is the anonymous identity of the runner configured on
// this install, if any: read from the install's etc/runner.json, its id
// computed by the same rule the Runner itself uses, and containment
// decided against this server's own roots. Paths never leave this
// struct. Called with storageMu held.
func (s *Server) localRunnerScopeLocked() *localRunnerScope {
	if s.storageInstallDir == "" || s.localRunnerLoaded {
		return s.localRunner
	}
	s.localRunnerLoaded = true
	data, ok := readFactFile(filepath.Join(s.storageInstallDir, "etc", "runner.json"))
	if !ok {
		return nil
	}
	var cfg struct {
		Runtime      string `json:"runtime"`
		GoBuildCache string `json:"go_build_cache"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil || cfg.Runtime == "" || !filepath.IsAbs(cfg.Runtime) {
		return nil
	}
	lr := &localRunnerScope{id: node.RunnerID(cfg.Runtime)}
	if cache := cfg.GoBuildCache; cache != "" && filepath.IsAbs(cache) {
		roots := s.storageRoots(s.storageInstallDir)
		lr.cacheID = node.RunnerID(cache)
		lr.cacheContained = containedIn(cache, roots)
		tools := gocache.ToolCacheRoot(cache)
		lr.toolCacheID = node.RunnerID(tools)
		lr.toolCacheContained = containedIn(tools, roots)
	}
	lr.runtimeContained = containedIn(cfg.Runtime, s.storageRoots(s.storageInstallDir))
	s.localRunner = lr
	return lr
}

// localRunnerScope is the anonymous identity of a runner configured on
// this install; the paths it was derived from never reach any view.
type localRunnerScope struct {
	id                 string
	cacheID            string
	toolCacheID        string
	runtimeContained   bool
	cacheContained     bool
	toolCacheContained bool
}

func containedIn(path string, roots []storageRootFact) bool {
	path = filepath.Clean(path)
	for _, r := range roots {
		root := filepath.Clean(r.Path)
		// Equal paths are contained too: a cache or runtime that IS one
		// of the measured roots is already counted there exactly.
		if root == path || strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// recordStorageTrendLocked appends one global sample from the unified
// summary — called after a runner report or the server's own install
// collection. A sample is never recorded from an invalid state: nothing
// valid collected means nothing to record, not a zero.
func (s *Server) recordStorageTrendLocked(now time.Time) error {
	sum := s.storageSummaryLocked(now)
	if sum.TotalState == p.StorageUnknown {
		return nil // no valid collection state, no invented sample
	}
	return s.appendTrendLocked(now, sum)
}

// recordStorageTrend is the collector-side entry point.
func (s *Server) recordStorageTrend() {
	s.storageMu.Lock()
	now := s.now()
	if e := s.recordStorageTrendLocked(now); e != nil {
		// A failed persistence keeps the in-memory answer; the collector
		// logs nothing user-facing here, the view shows the data it has.
		_ = e
	}
	err := s.recordStorageAllocatedLocked(now)
	s.storageMu.Unlock()

	diskFailures := s.observeStorageDataDisk(now.UTC())
	s.storageHistoryMu.Lock()
	s.storageHistoryState.disk = diskFailures
	s.storageHistoryState.trendWrite = nil
	if err != nil {
		s.storageHistoryState.trendWrite = &storageFailureView{
			At: now.UTC(), Scope: storageScopeRef{Source: "server"}, Kind: storageFailureWriteFailed,
			Reason: "实占趋势写入未确认", SafeAction: "核对 Server 数据盘容量与读取权限",
		}
	}
	s.storageHistoryMu.Unlock()
	s.retryStorageHistory()
}

// appendTrendLocked folds the whole current observation state — every
// non-stale runner plus the fresh server scope — into one global sample
// per report, prunes anything older than seven days or in the future and
// caps the count. Multiple runners are never stitched: their admin bytes
// and build caches are combined here, the cache deduplicated by its
// anonymous cache_id. The write is atomic through the shared tempwrite
// mechanism; a failed persistence keeps the memory answer and the error
// travels back to the Runner's bounded log.
func (s *Server) appendTrendLocked(now time.Time, sum storageSummary) error {
	s.loadTrendLocked()
	tp := trendPoint{
		At:              now.UTC().Truncate(time.Second),
		TotalBytes:      sum.TotalBytes,
		AdminBytes:      sum.AdminBytes,
		BuildCacheBytes: sum.BuildCacheBytes,
		CacheState:      sum.CacheState,
		DiskState:       sum.DiskState,
		TotalState:      sum.TotalState,
	}
	for _, rep := range s.storageReports {
		if rep.staleAt(now) {
			continue
		}
		if rep.Disk.State == p.StorageMeasured {
			if rep.Disk.TotalBytes > 0 {
				if v := 100 * float64(rep.Disk.TotalBytes-rep.Disk.FreeBytes) / float64(rep.Disk.TotalBytes); v > tp.DiskUsedPct {
					tp.DiskUsedPct = v
				}
			}
			if rep.Disk.InodesTotal > 0 {
				if v := 100 * float64(rep.Disk.InodesTotal-rep.Disk.InodesFree) / float64(rep.Disk.InodesTotal); v > tp.InodeUsedPct {
					tp.InodeUsedPct = v
				}
			}
		}
	}
	kept := make([]trendPoint, 0, len(s.storageTrend)+1)
	windowStart := storageDayStart(now).AddDate(0, 0, -6)
	for _, old := range s.storageTrend {
		if old.At.After(now) || old.At.Before(windowStart) {
			continue // only today and the previous six days are history
		}
		kept = append(kept, old)
	}
	kept = append(kept, tp)
	// One sample per UTC ten-minute bucket, the last written wins: three
	// or more runners reporting in staggered cadence must not evict the
	// last seven days, while samples ten minutes apart keep their own
	// buckets and both survive.
	bucketed := make([]trendPoint, 0, len(kept))
	bucketIdx := map[string]int{}
	for _, pt := range kept {
		bucket := pt.At.UTC().Truncate(trendBucket).Format("0601021504")
		if i, ok := bucketIdx[bucket]; ok {
			bucketed[i] = pt // same bucket: keep the later sample
			continue
		}
		bucketIdx[bucket] = len(bucketed)
		bucketed = append(bucketed, pt)
	}
	kept = bucketed
	if len(kept) > trendMaxPoints {
		kept = kept[len(kept)-trendMaxPoints:]
	}
	s.storageTrend = kept
	if e := os.MkdirAll(filepath.Join(s.root, "storage"), 0o700); e != nil {
		return errors.New("trend persistence failed") // no path, no raw error
	}
	// The storage parent must be a real directory chain: a symlinked
	// storage directory must never redirect the trend write outside the
	// data dir (system /tmp and /var aliases are resolved inside).
	if !plainDirChain(filepath.Join(s.root, "storage")) {
		return errors.New("trend persistence failed")
	}
	if err := s.atomicWrite(filepath.Join(s.root, "storage", "trend.json"), kept); err != nil {
		return errors.New("trend persistence failed") // no path, no raw error
	}
	return nil
}

// storageDayStart truncates one instant to the start of its UTC day —
// the trend's calendar window is computed in one fixed zone so samples
// from different runners land on the same days.
func storageDayStart(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC)
}
