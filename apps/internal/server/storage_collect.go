package server

// Server-side install-scope collection (#597). The console shows the
// full managed scope, not only the runners' runtime trees: the Server's
// own data dir and every configured project path. The scope is derived
// exclusively from the trusted configuration (the same data_dir and
// project paths the process was started with) — HOME and install roots
// are never guessed, non-configured locations are never scanned. The
// proxy's own facts (etc/clickvibe-proxy.yaml, state/proxy/) are part of
// the excluded set. Collection runs asynchronously on its own context;
// a GET only reads the latest finished scope. Walks deduplicate nested
// roots (a project inside the data dir is excluded, counted in its
// parent) and hard links (a shared inode is counted once, at its first
// site), so neither the local runtime nor a shared cache is billed twice.

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// storageRootFact is one configured root of the managed scope.
type storageRootFact struct {
	Path  string
	Label string
	Kind  string // server_data | project
}

// storageDirFact is one displayed directory share. Labels are fixed
// display names (never paths); state and reason follow the shared
// storage vocabulary.
type storageDirFact struct {
	Label    string  `json:"label"`
	Kind     string  `json:"kind"`
	Bytes    int64   `json:"bytes"`
	State    string  `json:"state"`
	SharePct float64 `json:"share_pct,omitempty"`
	Reason   string  `json:"reason,omitempty"`
}

// serverStorageScope is one finished server-side collection.
type serverStorageScope struct {
	At         time.Time             `json:"at"`
	Stale      bool                  `json:"stale"`
	TotalBytes int64                 `json:"total_bytes"`
	State      string                `json:"state"`
	Dirs       []storageDirFact      `json:"dirs"`
	Inventory  *storageInventoryView `json:"-"`
	Failures   []storageFailureView  `json:"-"`
	// LocalLogAllocatedBytes belongs to this completed snapshot at At.
	// Nil means no complete physical reading. A measured zero is valid.
	// The collector publishes it once and trend consumers read it as immutable.
	LocalLogAllocatedBytes *int64 `json:"-"`
}

// setServerStorage publishes one finished scope.
func (s *Server) setServerStorage(sc *serverStorageScope) {
	s.storageMu.Lock()
	s.serverStorage = sc
	s.storageMu.Unlock()
}

// storageInstallRoots recognises the real configuration shape: a config
// file at <install>/etc/server.json defines the install root. Any other
// path — a bare server.json, another component's config, a relative
// path — defines nothing: HOME and any parent are never guessed.
func storageInstallRoots(configFile string) string {
	if filepath.Base(configFile) != "server.json" {
		return ""
	}
	etc := filepath.Dir(configFile)
	if filepath.Base(etc) != "etc" {
		return ""
	}
	return filepath.Dir(etc)
}

// storageRoots derives the scope from the process's own configuration:
// the data dir and every configured project path, plus — only when the
// process really started from an <install>/etc/server.json — the install
// directories bin, releases and preflight. state counts only when the
// data dir really is the install's state directory or lives under it
// (otherwise it belongs to no configured scope); repos is never scanned
// wholesale — only the configured project repositories inside it, which
// are already project roots. Identical paths appear exactly once. Outer
// roots sort first so nested projects can be excluded in one pass.
func (s *Server) storageRoots(install string) []storageRootFact {
	roots := []storageRootFact{{Path: s.root, Label: "server data", Kind: "server_data"}}
	names := make([]string, 0, len(s.projects))
	for name := range s.projects {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		roots = append(roots, storageRootFact{Path: s.projects[name].Path, Label: name, Kind: "project"})
	}
	if install != "" {
		for _, name := range []string{"bin", "releases", "preflight"} {
			roots = append(roots, storageRootFact{Path: filepath.Join(install, name), Label: name, Kind: "install"})
		}
		statePath := filepath.Join(install, "state")
		cleanRoot := filepath.Clean(s.root)
		if cleanRoot == statePath || strings.HasPrefix(cleanRoot, statePath+string(filepath.Separator)) {
			roots = append(roots, storageRootFact{Path: statePath, Label: "state", Kind: "install"})
		}
	}
	// Identical paths are shown and measured once.
	seen := map[string]bool{}
	dedup := roots[:0]
	for _, r := range roots {
		if seen[r.Path] {
			continue
		}
		seen[r.Path] = true
		dedup = append(dedup, r)
	}
	roots = dedup
	sort.SliceStable(roots, func(a, b int) bool {
		if d := depthOf(roots[a].Path) - depthOf(roots[b].Path); d != 0 {
			return d < 0
		}
		return roots[a].Path < roots[b].Path
	})
	return roots
}

func depthOf(path string) int { return strings.Count(path, string(filepath.Separator)) }

// walkScope holds the walkMeasured indirection the failure tests swap
// out, mirroring the node's own test hooks for un-triggerable I/O
// failures. Nil in production; accessed atomically.
var walkScope atomic.Pointer[func(string, map[[2]uint64]bool) (int64, error)]

func scopeWalk() func(string, map[[2]uint64]bool) (int64, error) {
	if f := walkScope.Load(); f != nil {
		return *f
	}
	return walkMeasured
}

// collectServerStorage measures the scope once. Errors degrade the
// affected directory to unknown with a fixed cause; other roots keep
// their measured numbers.
func collectServerStorage(roots []storageRootFact) *serverStorageScope {
	scope := &serverStorageScope{At: time.Now().UTC(), State: p.StorageMeasured, Dirs: []storageDirFact{}}
	seen := map[[2]uint64]bool{}
	anyMeasured := false
	for _, r := range roots {
		dir := storageDirFact{Label: r.Label, Kind: r.Kind}
		if isNestedIn(r, roots) {
			dir.State = p.StorageExcluded
			dir.Reason = "counted in enclosing scope"
			scope.Dirs = append(scope.Dirs, dir)
			continue
		}
		bytes, err := scopeWalk()(r.Path, seen)
		switch {
		case err == nil:
			dir.State = p.StorageMeasured
			dir.Bytes = bytes
			scope.TotalBytes += bytes
			anyMeasured = true
		case os.IsNotExist(err):
			dir.State = p.StorageUnknown
			dir.Reason = "missing"
		default:
			dir.State = p.StorageUnknown
			dir.Reason = "walk failed"
		}
		scope.Dirs = append(scope.Dirs, dir)
	}
	if !anyMeasured && len(scope.Dirs) > 0 {
		scope.State = p.StorageUnknown
	}
	if scope.TotalBytes > 0 {
		for i := range scope.Dirs {
			if scope.Dirs[i].State == p.StorageMeasured {
				scope.Dirs[i].SharePct = 100 * float64(scope.Dirs[i].Bytes) / float64(scope.TotalBytes)
			}
		}
	}
	return scope
}

// isNestedIn reports whether r sits inside an earlier (outer) root: its
// bytes are counted there already.
func isNestedIn(r storageRootFact, roots []storageRootFact) bool {
	for _, outer := range roots {
		if outer.Path == r.Path {
			continue
		}
		if depthOf(outer.Path) < depthOf(r.Path) && strings.HasPrefix(r.Path, outer.Path+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// walkMeasured walks one root, counting regular file bytes once per
// inode across the whole scope. The proxy's own facts — a proxy subtree
// under state/ and the proxy config under etc/ — are excluded. The first
// walk error is returned so the caller can degrade the directory.
func walkMeasured(root string, seen map[[2]uint64]bool) (int64, error) {
	var total int64
	var walkErr error
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if walkErr == nil {
				walkErr = err // a missing root itself is always a failure
			}
			return nil
		}
		name := d.Name()
		parent := filepath.Base(filepath.Dir(path))
		if d.IsDir() {
			if name == "proxy" && parent == "state" && path != root {
				return fs.SkipDir
			}
			return nil
		}
		if name == "clickvibe-proxy.yaml" && parent == "etc" {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if walkErr == nil {
				walkErr = err
			}
			return nil
		}
		dev, ino, ok := inodeOf(info)
		if ok {
			key := [2]uint64{dev, ino}
			if seen[key] {
				return nil // hard link: already counted at its first site
			}
			seen[key] = true
		}
		total += info.Size()
		return nil
	})
	if err != nil && walkErr == nil {
		walkErr = err
	}
	return total, walkErr
}

// inodeOf extracts the device and inode of a file on the supported
// platforms (macOS and Linux both expose syscall.Stat_t).
func inodeOf(info fs.FileInfo) (uint64, uint64, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true
}

// RunStorageCollector collects the install scope on its own cadence
// until the context ends. It never runs inside a request. configFile is
// the configuration the process actually started from: only the
// <install>/etc/server.json shape widens the scope with the standard
// install directories; anything else keeps the data dir and the
// configured projects, never a guessed HOME. Every finished collection
// also records today's trend sample.
func (s *Server) RunStorageCollector(ctx context.Context, configFile string) {
	install := storageInstallRoots(configFile)
	s.storageMu.Lock()
	s.storageInstallDir = install
	s.storageMu.Unlock()
	first := s.storageCollectFirstWait
	if first <= 0 {
		first = 30 * time.Second
	}
	interval := s.storageCollectInterval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	sample := func() {
		snapshot := s.collectDetailedStorage(ctx, install)
		if ctx.Err() != nil {
			return
		}
		s.setServerStorage(snapshot)
		s.recordStorageTrend()
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	select {
	case <-timer.C:
		sample()
	case <-ctx.Done():
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}
