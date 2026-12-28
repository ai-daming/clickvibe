package gocache

// Shared managed tool cache: one sibling directory next to the Go build
// cache holding regenerable package/runtime caches (Go modules, npm, pip,
// Playwright browsers, pnpm, Yarn, Gradle and Maven). It reuses the Go
// build cache's ownership marker, symlink refusal, and flock lease rules
// so concurrent teams share it safely while the runner sweep trims only
// when no team or stray session is live.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ToolsMarker is the ownership file inside the shared managed tool cache.
const ToolsMarker = "clickvibe-tools-cache.marker"

const toolsMarkerContent = "clickvibe managed tool cache\n"

// ToolCacheSpec names one environment variable and its subdirectory under
// the managed tool cache root (or under a task's private TMPDIR on fallback).
type ToolCacheSpec struct {
	Env    string
	Subdir string
	// Shared marks variables whose target holds only regenerable downloads
	// and may safely live under the shared managed tool cache root. Variables
	// without Shared name per-identity tool homes that mix downloads with
	// init scripts, tool configuration, credentials and daemon/session state;
	// they must always resolve to a task-private path so one member's writes
	// never change another member's execution or review result.
	Shared bool
}

// ToolCacheSpecs is the single authoritative list of tool cache variables
// managed across tasks. pnpm 10 and 12 each honour their own metadata and
// store variables; Yarn Berry stores metadata under YARN_GLOBAL_FOLDER.
var ToolCacheSpecs = []ToolCacheSpec{
	{Env: "GOMODCACHE", Subdir: "go-mod", Shared: true},
	{Env: "npm_config_cache", Subdir: "npm", Shared: true},
	{Env: "npm_config_cache_dir", Subdir: "pnpm-cache", Shared: true},
	{Env: "npm_config_store_dir", Subdir: "pnpm", Shared: true},
	{Env: "PIP_CACHE_DIR", Subdir: "pip", Shared: true},
	{Env: "PLAYWRIGHT_BROWSERS_PATH", Subdir: "playwright", Shared: true},
	{Env: "PNPM_CONFIG_CACHE_DIR", Subdir: "pnpm-cache", Shared: true},
	{Env: "PNPM_CONFIG_STORE_DIR", Subdir: "pnpm", Shared: true},
	{Env: "YARN_GLOBAL_FOLDER", Subdir: "yarn", Shared: true},
	{Env: "YARN_CACHE_FOLDER", Subdir: filepath.Join("yarn", "cache"), Shared: true},
	// Gradle cannot redirect its download cache out of the user home, and
	// that home also holds init scripts, gradle.properties credentials and
	// the daemon registry: keep it task-private. Maven's local repository
	// is handled separately via MAVEN_OPTS and also stays task-private:
	// the install phase writes project-built artifacts into it next to the
	// downloads. MAVEN_USER_HOME itself holds settings.xml and security
	// credentials.
	{Env: "GRADLE_USER_HOME", Subdir: "gradle"},
	{Env: "MAVEN_USER_HOME", Subdir: "maven"},
}

// SharedToolCacheSpecs returns the specs whose targets hold only
// regenerable downloads and may live under the shared managed tool cache
// root. Identity-scoped tool homes (Gradle, Maven user homes) are excluded.
func SharedToolCacheSpecs() []ToolCacheSpec {
	var out []ToolCacheSpec
	for _, s := range ToolCacheSpecs {
		if s.Shared {
			out = append(out, s)
		}
	}
	return out
}

// MavenRepoSubdir holds the task-private local Maven repository pointed to
// by MAVEN_OPTS. The name is kept for the shared tool cache root too so old
// directories left there by earlier deliveries are still recognized as
// owned tool cache subdirectories and trimmed conservatively under the
// exclusive lease.
const MavenRepoSubdir = "maven-repo"

// toolCacheTopDirs lists the direct subdirectories owned under the tool
// cache root. Any other file or directory is left untouched by TrimTools.
var toolCacheTopDirs = map[string]bool{
	"go-mod":     true,
	"npm":        true,
	"pnpm-cache": true,
	"pnpm":       true,
	"pip":        true,
	"playwright": true,
	"yarn":       true,
	"gradle":     true,
	"maven":      true,
	"maven-repo": true,
}

// ToolCacheRoot derives the shared tool cache root from the resolved
// managed Go build cache path. Standard .../go-build layouts place the
// tool cache at the sibling .../tools; custom names use <path>-tools so
// unrelated directories next to a custom cache path are never adopted.
func ToolCacheRoot(goBuildCachePath string) string {
	clean := filepath.Clean(goBuildCachePath)
	dir := filepath.Dir(clean)
	if filepath.Base(clean) == "go-build" && dir != string(filepath.Separator) && dir != "." {
		return filepath.Join(dir, "tools")
	}
	return clean + "-tools"
}

// ToolsLayout returns the managed Layout for the shared tool cache derived
// from an already-resolved Go build cache path.
func ToolsLayout(goBuildCachePath string) Layout {
	return Layout{
		Path:          ToolCacheRoot(goBuildCachePath),
		Managed:       true,
		marker:        ToolsMarker,
		markerContent: toolsMarkerContent,
	}
}

// ResolveTools resolves the runner's managed tool cache layout from the
// configured Go build cache path (ignoring any inherited GOCACHE so
// protecting a personal Go build cache does not disable shared tool cache
// management).
func ResolveTools(cfgGoBuildCache string) (Layout, error) {
	goLayout, err := Resolve("", cfgGoBuildCache)
	if err != nil {
		return Layout{}, err
	}
	return ToolsLayout(goLayout.Path), nil
}

// ToolTopSubdir returns the top-level subdirectory name inside the tool
// cache root for a ToolCacheSpec subdir (e.g. "yarn/cache" -> "yarn").
func ToolTopSubdir(subdir string) string {
	clean := filepath.Clean(subdir)
	if i := strings.IndexByte(clean, filepath.Separator); i >= 0 {
		return clean[:i]
	}
	return clean
}

// TrimTools reclaims expired and cold entries under a managed tool cache
// root under its exclusive lease. protectedTop names top-level tool cache
// subdirectories that must be skipped (for example when an inherited
// environment variable claims that cache). Browser installs under
// playwright/ and Go module @version directories under go-mod/ are
// removed as atomic units so partial deletions never break a cached
// installation. Hard-linked files and symlinks are never followed or
// removed.
func TrimTools(l Layout, o Options, now time.Time, protectedTop map[string]bool, note func(string)) (reclaimed int64, failed bool, lastErr error) {
	if note == nil {
		note = func(string) {}
	}
	if !l.Managed {
		return 0, false, nil
	}
	o = o.withDefaults()
	if _, err := os.Lstat(l.Path); errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err := validateManagedPath(l.Path); err != nil {
		note(fmt.Sprintf("tool cache ownership unknown (%s), not trimming", oneLine(err)))
		return 0, false, nil
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		note(fmt.Sprintf("tool cache open: %s", oneLineErr(err)))
		return 0, true, err
	}
	defer root.Close()
	if err := ownedMarkerFor(root, l.Path, l.markerName(), l.markerBody()); err != nil {
		note(fmt.Sprintf("tool cache ownership unknown (%s), not trimming", oneLine(err)))
		return 0, false, nil
	}
	ex, err := leaseOn(root, leaseExclusive)
	if errors.Is(err, errLeaseBusy) {
		note("tool cache trim skipped: an active lease is held")
		return 0, false, nil
	}
	if err != nil {
		note(fmt.Sprintf("tool cache trim failed: %s", oneLine(err)))
		return 0, true, err
	}
	defer ex.Close()

	topEntries, err := os.ReadDir(l.Path)
	if err != nil {
		note(fmt.Sprintf("tool cache read: %s", oneLineErr(err)))
		return 0, true, err
	}
	type unit struct {
		rel   string // relative to l.Path
		size  int64
		mtime time.Time
		isDir bool
		top   string
	}
	var units []unit
	var total int64
	for _, te := range topEntries {
		name := te.Name()
		if !toolCacheTopDirs[name] || protectedTop[name] {
			continue
		}
		if te.Type()&os.ModeSymlink != 0 || !te.IsDir() {
			continue
		}
		topPath := filepath.Join(l.Path, name)
		switch name {
		case "playwright":
			children, rerr := os.ReadDir(topPath)
			if rerr != nil {
				note(fmt.Sprintf("tool cache walk %s: %s", name, oneLineErr(rerr)))
				continue
			}
			for _, ch := range children {
				if ch.Type()&os.ModeSymlink != 0 {
					continue
				}
				rel := filepath.Join(name, ch.Name())
				if ch.IsDir() {
					sz, mt, ok := measureAtomicUnit(root, l.Path, rel)
					if !ok {
						continue
					}
					units = append(units, unit{rel: rel, size: sz, mtime: mt, isDir: true, top: name})
					total += sz
					continue
				}
				if !ch.Type().IsRegular() {
					continue
				}
				info, ierr := ch.Info()
				if ierr != nil || !singleEntry(root, rel, info) {
					continue
				}
				units = append(units, unit{rel: rel, size: info.Size(), mtime: info.ModTime(), top: name})
				total += info.Size()
			}
		case "go-mod":
			werr := filepath.WalkDir(topPath, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil {
					note(fmt.Sprintf("tool cache walk %s: %s", name, oneLineErr(werr)))
					return nil
				}
				if p == topPath {
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				rel, rerr := filepath.Rel(l.Path, p)
				if rerr != nil {
					return nil
				}
				inDownload := rel == filepath.Join("go-mod", "cache") || strings.HasPrefix(rel, filepath.Join("go-mod", "cache")+string(filepath.Separator))
				if d.IsDir() {
					if !inDownload && strings.Contains(d.Name(), "@") {
						sz, mt, ok := measureAtomicUnit(root, l.Path, rel)
						if ok {
							units = append(units, unit{rel: rel, size: sz, mtime: mt, isDir: true, top: name})
							total += sz
						}
						return fs.SkipDir
					}
					return nil
				}
				if !d.Type().IsRegular() || strings.HasSuffix(d.Name(), ".lock") {
					return nil
				}
				info, ierr := d.Info()
				if ierr != nil || !singleEntry(root, rel, info) {
					return nil
				}
				units = append(units, unit{rel: rel, size: info.Size(), mtime: info.ModTime(), top: name})
				total += info.Size()
				return nil
			})
			if werr != nil {
				note(fmt.Sprintf("tool cache walk %s: %s", name, oneLineErr(werr)))
			}
		default:
			werr := filepath.WalkDir(topPath, func(p string, d fs.DirEntry, werr error) error {
				if werr != nil {
					note(fmt.Sprintf("tool cache walk %s: %s", name, oneLineErr(werr)))
					return nil
				}
				if d.Type()&os.ModeSymlink != 0 {
					if d.IsDir() {
						return fs.SkipDir
					}
					return nil
				}
				if d.IsDir() || !d.Type().IsRegular() || strings.HasSuffix(d.Name(), ".lock") {
					return nil
				}
				info, ierr := d.Info()
				if ierr != nil {
					return nil
				}
				rel, rerr := filepath.Rel(l.Path, p)
				if rerr != nil || !singleEntry(root, rel, info) {
					return nil
				}
				units = append(units, unit{rel: rel, size: info.Size(), mtime: info.ModTime(), top: name})
				total += info.Size()
				return nil
			})
			if werr != nil {
				note(fmt.Sprintf("tool cache walk %s: %s", name, oneLineErr(werr)))
			}
		}
	}

	sort.Slice(units, func(i, j int) bool {
		if units[i].mtime.Equal(units[j].mtime) {
			return units[i].rel < units[j].rel
		}
		return units[i].mtime.Before(units[j].mtime)
	})

	touchedTops := map[string]bool{}
	var removed int
	var lastFailure error
	removeUnit := func(u unit) {
		touchedTops[u.top] = true
		restore := ensureParentWritable(root, l.Path, u.rel, u.top)
		defer restore()
		if u.isDir {
			freed, rerr := removeUnitDir(root, l.Path, u.rel)
			reclaimed += freed
			if rerr != nil {
				note(fmt.Sprintf("tool cache reclaim %s: %s (kept for retry)", u.rel, oneLineErr(rerr)))
				failed = true
				lastFailure = rerr
				return
			}
			removed++
			return
		}
		if rerr := root.Remove(u.rel); rerr != nil {
			note(fmt.Sprintf("tool cache reclaim %s: %s (kept for retry)", u.rel, oneLineErr(rerr)))
			failed = true
			lastFailure = rerr
			return
		}
		reclaimed += u.size
		removed++
	}

	i := 0
	for ; i < len(units); i++ {
		u := units[i]
		if now.Sub(u.mtime) <= o.Retain {
			break
		}
		removeUnit(u)
	}
	remaining := total - reclaimed
	for ; i < len(units) && remaining > o.Capacity; i++ {
		u := units[i]
		if now.Sub(u.mtime) < goMtimePrecision {
			break
		}
		before := reclaimed
		removeUnit(u)
		remaining -= reclaimed - before
	}
	// Clean up empty directories left below the top-level tool subdirs.
	for top := range touchedTops {
		pruneEmptySubdirs(root, l.Path, top)
	}
	if removed > 0 || failed || reclaimed > 0 {
		note(fmt.Sprintf("tool cache reclaimed %d bytes from %d entries; %d bytes remain", reclaimed, removed, remaining))
	}
	if remaining > o.Capacity {
		if failed {
			note(fmt.Sprintf("tool cache still holds %d bytes above the %d byte target; failed reclaims keep their entries for retry", remaining, o.Capacity))
		} else {
			note(fmt.Sprintf("tool cache still holds %d bytes above the %d byte target; the remaining entries are recent and protected", remaining, o.Capacity))
		}
	}
	return reclaimed, failed, lastFailure
}

// measureAtomicUnit walks a directory unit without following symlinks and
// returns its total regular-file bytes and newest mtime. If the unit
// contains a symlink, hard-linked file, or unreadable entry, ok is false
// so the unit is skipped safely.
func measureAtomicUnit(root *os.Root, rootPath, rel string) (size int64, newest time.Time, ok bool) {
	dir := filepath.Join(rootPath, rel)
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, time.Time{}, false
	}
	newest = info.ModTime()
	unsafe := false
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			unsafe = true
			return fs.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			unsafe = true
			return fs.SkipAll
		}
		fi, ferr := d.Info()
		if ferr != nil {
			unsafe = true
			return fs.SkipAll
		}
		if fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
		if d.IsDir() {
			return nil
		}
		r, rerr := filepath.Rel(rootPath, p)
		if rerr != nil || !d.Type().IsRegular() || !singleEntry(root, r, fi) {
			unsafe = true
			return fs.SkipAll
		}
		size += fi.Size()
		return nil
	})
	if err != nil || unsafe {
		return 0, time.Time{}, false
	}
	return size, newest, true
}

// removeUnitDir removes a validated directory unit through root, granting
// owner write permission on read-only subdirectories (as Go's module cache
// leaves 0555 dirs) without following symlinks.
func removeUnitDir(root *os.Root, rootPath, rel string) (freed int64, err error) {
	if !filepath.IsLocal(rel) {
		return 0, fmt.Errorf("refusing to remove outside tool cache root")
	}
	abs := filepath.Join(rootPath, rel)
	var dirs []string
	var files []struct {
		rel  string
		size int64
	}
	werr := filepath.WalkDir(abs, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink inside %s", rel)
		}
		r, rerr := filepath.Rel(rootPath, p)
		if rerr != nil || !filepath.IsLocal(r) {
			return fmt.Errorf("path escaped tool cache root")
		}
		if d.IsDir() {
			dirs = append(dirs, r)
			return nil
		}
		fi, ferr := d.Info()
		if ferr != nil {
			return ferr
		}
		files = append(files, struct {
			rel  string
			size int64
		}{rel: r, size: fi.Size()})
		return nil
	})
	if werr != nil {
		return 0, werr
	}
	// Make directories writable before unlinking read-only module files.
	for _, d := range dirs {
		fi, serr := root.Lstat(d)
		if serr == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().Perm()&0o200 == 0 {
			_ = os.Chmod(filepath.Join(rootPath, d), fi.Mode().Perm()|0o200)
		}
	}
	for _, f := range files {
		if rerr := root.Remove(f.rel); rerr != nil {
			return freed, rerr
		}
		freed += f.size
	}
	// Remove directories bottom-up.
	for i := len(dirs) - 1; i >= 0; i-- {
		if rerr := root.Remove(dirs[i]); rerr != nil {
			return freed, rerr
		}
	}
	return freed, nil
}

// ensureParentWritable grants owner write permission on rel's parent
// directory (when strictly within top and not a symlink) so read-only Go
// module cache entries can be unlinked, and returns a function that
// restores the parent's original mode if it still exists.
func ensureParentWritable(root *os.Root, rootPath, rel, top string) func() {
	parent := filepath.Dir(rel)
	if !filepath.IsLocal(parent) || parent == "." {
		return func() {}
	}
	if parent != top && !strings.HasPrefix(parent, top+string(filepath.Separator)) {
		return func() {}
	}
	fi, err := root.Lstat(parent)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return func() {}
	}
	orig := fi.Mode().Perm()
	if orig&0o200 != 0 {
		return func() {}
	}
	abs := filepath.Join(rootPath, parent)
	if err := os.Chmod(abs, orig|0o200); err != nil {
		return func() {}
	}
	return func() {
		if fi2, err := root.Lstat(parent); err == nil && fi2.IsDir() && fi2.Mode()&os.ModeSymlink == 0 {
			_ = os.Chmod(abs, orig)
		}
	}
}

// pruneEmptySubdirs removes empty subdirectories strictly below top (never
// removing top itself).
func pruneEmptySubdirs(root *os.Root, rootPath, top string) {
	topAbs := filepath.Join(rootPath, top)
	var dirs []string
	_ = filepath.WalkDir(topAbs, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == topAbs || d.Type()&os.ModeSymlink != 0 || !d.IsDir() {
			return nil
		}
		if rel, rerr := filepath.Rel(rootPath, p); rerr == nil && filepath.IsLocal(rel) {
			dirs = append(dirs, rel)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		restore := ensureParentWritable(root, rootPath, dirs[i], top)
		_ = root.Remove(dirs[i])
		restore()
	}
}
