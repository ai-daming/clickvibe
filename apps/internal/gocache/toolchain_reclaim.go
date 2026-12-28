package gocache

// Reclaim of published Go/Node toolchain releases under the shared managed
// tool cache (see toolcache.go and apps/internal/toolenv). The toolchain/
// top-level directory is deliberately not part of TrimTools' trimmable top
// dirs: a published toolchain is reclaimed only here, as an explicit,
// atomic, whole-release decision.
//
// Contract with the supply wave (apps/internal/toolenv/provision):
//   - a release lives at toolchain/<tool>/<os>-<arch>/<version> with a
//     valid clickvibe-tool.json manifest (toolenv.Validate);
//   - a per-release flock lives at <version>.lock next to the release;
//     it is never removed or locked here — the global exclusive lease
//     below already proves no acquirer or holder is concurrent;
//   - a prepare stages into a .staging-<version>-<pid>-<rand> sibling of
//     the release while holding the cache's shared lease; under the
//     exclusive lease taken here no prepare can be concurrent, so any
//     leftover staging directory is dead weight and is reclaimed;
//   - reclaim first renames a release atomically out of its reusable
//     version name to a .trash-<version>-<pid>-<rand> pending-delete
//     sibling, then removes that recursively; an interruption leaves a
//     .trash- residue that the next round cleans under the exclusive
//     lease, and the version name is already free for republishing;
//   - residue bytes (staging or pending-delete) are reported separately
//     and never enter the published-release capacity accounting;
//   - the supply wave sets the release directory's mtime to the publish
//     time and touches it on every successful reuse — that mtime is the
//     recency signal for this LRU.
//
// Only complete, valid release directories are recognized as reclaimable
// units: a directory whose manifest is missing, malformed, mismatched, or
// whose content contains a symlink that escapes the release (or any
// absolute symlink) is left untouched and noted. A valid release is
// removed as one atomic unit: relative symlinks inside the release are
// unlinked themselves (never followed), read-only files are unlinked
// after their parent directories are made writable, and every path is
// resolved through the cache's os.Root, so nothing can be removed outside
// the managed cache.

import (
	crand "crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// ToolchainTopDir is the tool cache top-level directory holding published
// toolchain releases: <toolchain top>/<tool>/<os>-<arch>/<version>.
const ToolchainTopDir = "toolchain"

// stagingPrefix marks a leftover prepare directory under <os>-<arch>/.
// It mirrors the supply wave's .staging-<version>-<pid>-<rand> convention.
const stagingPrefix = ".staging-"

// trashPrefix marks a pending-delete directory produced by this reclaim:
// a release is first atomically renamed (one rename within the same parent
// is atomic) out of its reusable version name to .trash-<version>-<pid>-<rand>,
// and only then removed recursively. If the process dies between the rename
// and the end of the recursive removal, the next round recognizes the
// .trash- residue under the exclusive lease (no user or prepare can be
// concurrent) and removes it wholesale; the version name was freed by the
// rename, so the supply wave can republish the same version immediately.
const trashPrefix = ".trash-"

// removeReleaseDir is a package variable so failure-path tests can inject
// a delete failure and exercise the interrupted-residue path.
var removeReleaseDir = removeReleaseDirFn

// TrimToolchains reclaims published toolchain releases under a managed
// tool cache, reusing the same ownership check, global exclusive lease and
// retention/capacity policy as TrimTools. Releases whose directory mtime
// (kept fresh by the supply wave on every reuse) is older than o.Retain
// are reclaimed first; then coldest-first until the toolchain total fits
// o.Capacity. A held lease (any live user or prepare) is a protective
// skip, not a failure.
func TrimToolchains(l Layout, o Options, now time.Time, note func(string)) (reclaimed int64, failed bool, lastErr error) {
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
		note(fmt.Sprintf("tool cache ownership unknown (%s), not trimming toolchains", oneLine(err)))
		return 0, false, nil
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		note(fmt.Sprintf("tool cache open: %s", oneLineErr(err)))
		return 0, true, err
	}
	defer root.Close()
	if err := ownedMarkerFor(root, l.Path, l.markerName(), l.markerBody()); err != nil {
		note(fmt.Sprintf("tool cache ownership unknown (%s), not trimming toolchains", oneLine(err)))
		return 0, false, nil
	}
	ex, err := leaseOn(root, leaseExclusive)
	if errors.Is(err, errLeaseBusy) {
		note("toolchain reclaim skipped: an active lease is held")
		return 0, false, nil
	}
	if err != nil {
		note(fmt.Sprintf("toolchain reclaim failed: %s", oneLine(err)))
		return 0, true, err
	}
	defer ex.Close()

	// The toolchain top itself must be a real directory inside the cache:
	// a symlink here would make ReadDir below follow it and scan (measure,
	// inventory) content outside the managed cache.
	if fi, serr := os.Lstat(filepath.Join(l.Path, ToolchainTopDir)); serr == nil && fi.Mode()&os.ModeSymlink != 0 {
		note(fmt.Sprintf("toolchain scan %s is a symlink, not trimming toolchains", ToolchainTopDir))
		return 0, false, nil
	}

	topEntries, err := os.ReadDir(filepath.Join(l.Path, ToolchainTopDir))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return 0, false, nil
		}
		note(fmt.Sprintf("toolchain scan %s: %s", ToolchainTopDir, oneLineErr(err)))
		return 0, true, err
	}

	type unit struct {
		rel   string // relative to l.Path
		size  int64
		mtime time.Time
	}
	var units []unit
	var total int64
	// Residue bytes freed by staging/pending-delete cleanup: never part
	// of the reclaimable inventory above, reported separately.
	var residual int64
	for _, te := range topEntries {
		if te.Type()&os.ModeSymlink != 0 || !te.IsDir() || !toolenv.Tool(te.Name()).Valid() {
			continue
		}
		toolPath := filepath.Join(l.Path, ToolchainTopDir, te.Name())
		platforms, perr := os.ReadDir(toolPath)
		if perr != nil {
			note(fmt.Sprintf("toolchain scan %s: %s", te.Name(), oneLineErr(perr)))
			failed = true
			continue
		}
		for _, pe := range platforms {
			if pe.Type()&os.ModeSymlink != 0 || !pe.IsDir() {
				continue
			}
			platPath := filepath.Join(toolPath, pe.Name())
			goos, goarch, ok := splitPlatformDir(pe.Name())
			if !ok {
				continue
			}
			versions, verr := os.ReadDir(platPath)
			if verr != nil {
				note(fmt.Sprintf("toolchain scan %s/%s: %s", te.Name(), pe.Name(), oneLineErr(verr)))
				failed = true
				continue
			}
			for _, ve := range versions {
				name := ve.Name()
				if strings.HasPrefix(name, stagingPrefix) || strings.HasPrefix(name, trashPrefix) {
					// Under the exclusive lease no prepare is concurrent and
					// no reclaim of this cache is concurrent: a leftover
					// staging or pending-delete directory is dead weight
					// left by an interrupted prepare or reclaim.
					if !ve.IsDir() || ve.Type()&os.ModeSymlink != 0 {
						continue
					}
					rel := filepath.Join(ToolchainTopDir, te.Name(), pe.Name(), name)
					freed, rerr := removeReleaseDir(root, l.Path, rel)
					if rerr != nil {
						note(fmt.Sprintf("toolchain reclaim %s: %s (kept for retry)", rel, oneLineErr(rerr)))
						failed = true
						lastErr = rerr
						continue
					}
					residual += freed
					note(fmt.Sprintf("toolchain reclaimed leftover residue %s", rel))
					continue
				}
				if ve.Type()&os.ModeSymlink != 0 || !ve.IsDir() {
					continue
				}
				spec := toolenv.Spec{Tool: toolenv.Tool(te.Name()), Version: name}
				if !spec.Valid() {
					continue
				}
				rel := filepath.Join(ToolchainTopDir, te.Name(), pe.Name(), name)
				releaseDir := filepath.Join(l.Path, rel)
				if err := toolenv.Validate(releaseDir, spec, goos, goarch); err != nil {
					// Not a complete published release: never treated as
					// reclaimable inventory, never touched.
					note(fmt.Sprintf("toolchain release %s not reclaimable (%s), left untouched", rel, oneLine(err)))
					continue
				}
				size, mtime, ok := measureRelease(l.Path, releaseDir)
				if !ok {
					note(fmt.Sprintf("toolchain release %s has unsafe content, left untouched", rel))
					continue
				}
				units = append(units, unit{rel: rel, size: size, mtime: mtime})
				total += size
			}
		}
	}

	sort.Slice(units, func(i, j int) bool {
		if units[i].mtime.Equal(units[j].mtime) {
			return units[i].rel < units[j].rel
		}
		return units[i].mtime.Before(units[j].mtime)
	})

	i := 0
	var removed int
	for ; i < len(units); i++ {
		u := units[i]
		if now.Sub(u.mtime) <= o.Retain {
			break
		}
		freed, rerr := reclaimRelease(root, l.Path, u.rel, note)
		if rerr != nil {
			note(fmt.Sprintf("toolchain reclaim %s: %s (kept for retry)", u.rel, oneLineErr(rerr)))
			failed = true
			lastErr = rerr
			continue
		}
		reclaimed += freed
		removed++
	}
	// Capacity accounting uses release bytes only; residue bytes are
	// reported separately so leftover staging/pending-delete cleanup
	// cannot distort the published-release capacity stats.
	remaining := total - reclaimed
	for ; i < len(units) && remaining > o.Capacity; i++ {
		u := units[i]
		if now.Sub(u.mtime) < goMtimePrecision {
			break
		}
		freed, rerr := reclaimRelease(root, l.Path, u.rel, note)
		if rerr != nil {
			note(fmt.Sprintf("toolchain reclaim %s: %s (kept for retry)", u.rel, oneLineErr(rerr)))
			failed = true
			lastErr = rerr
			continue
		}
		reclaimed += freed
		remaining -= freed
		removed++
	}

	// Prune empty <os>-<arch>/ and <tool>/ directories left behind, never
	// the toolchain/ top itself.
	pruneEmptyToolchainDirs(filepath.Join(l.Path, ToolchainTopDir))

	if removed > 0 || reclaimed > 0 || residual > 0 {
		note(fmt.Sprintf("toolchain reclaimed %d bytes across %d releases; %d bytes remain; %d residue bytes from leftovers", reclaimed, removed, remaining, residual))
	}
	return reclaimed + residual, failed, lastErr
}

// reclaimRelease atomically moves the release out of its reusable version
// name (one rename within the same platform directory), then removes the
// pending-delete copy recursively. Any error leaves a recoverable state:
// before the rename the release is untouched; after it the residue carries
// trashPrefix and the next round cleans it under the exclusive lease.
func reclaimRelease(root *os.Root, rootPath, rel string, note func(string)) (int64, error) {
	trashRel := filepath.Join(filepath.Dir(rel), fmt.Sprintf("%s%s-%d-%s", trashPrefix, filepath.Base(rel), os.Getpid(), trashToken()))
	if err := root.Rename(rel, trashRel); err != nil {
		return 0, err
	}
	note(fmt.Sprintf("toolchain release %s moved to %s for pending delete", rel, trashRel))
	return removeReleaseDir(root, rootPath, trashRel)
}

// trashToken returns a short random hex suffix so residues from separate
// interrupted rounds never collide on one name.
func trashToken() string {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		return "000000"
	}
	return hex.EncodeToString(b[:])
}

// splitPlatformDir parses "<goos>-<goarch>". Neither GOOS nor GOARCH
// contains a hyphen, so the first hyphen splits the pair. A name that
// does not parse as two plausible identifiers is not a platform directory
// and is skipped; the manifest check in toolenv.Validate pins the exact
// pair, so an arbitrary directory name can never pass as a release.
func splitPlatformDir(name string) (goos, goarch string, ok bool) {
	i := strings.IndexByte(name, '-')
	if i <= 0 || i == len(name)-1 {
		return "", "", false
	}
	goos, goarch = name[:i], name[i+1:]
	if !platformToken(goos) || !platformToken(goarch) {
		return "", "", false
	}
	return goos, goarch, true
}

func platformToken(s string) bool {
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

// measureRelease walks a release directory without following symlinks and
// returns its regular-file byte total and the release directory's own
// mtime (the supply wave's LRU signal). A symlink inside the release is
// tolerated only when its target is relative and stays inside the release
// directory; an absolute or escaping symlink marks the whole release
// unsafe, so it is never measured or reclaimed.
func measureRelease(rootPath, releaseDir string) (size int64, mtime time.Time, ok bool) {
	info, err := os.Lstat(releaseDir)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return 0, time.Time{}, false
	}
	mtime = info.ModTime()
	unsafe := false
	err = filepath.WalkDir(releaseDir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			unsafe = true
			return fs.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			if !releaseLocalSymlink(releaseDir, p) {
				unsafe = true
				return fs.SkipAll
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			unsafe = true
			return fs.SkipAll
		}
		fi, ferr := d.Info()
		if ferr != nil {
			unsafe = true
			return fs.SkipAll
		}
		size += fi.Size()
		return nil
	})
	if err != nil || unsafe {
		return 0, time.Time{}, false
	}
	return size, mtime, true
}

// releaseLocalSymlink reports whether the symlink at path (inside
// releaseDir) has a relative target that lexically stays inside
// releaseDir. The link is never followed.
func releaseLocalSymlink(releaseDir, path string) bool {
	target, err := os.Readlink(path)
	if err != nil || filepath.IsAbs(target) {
		return false
	}
	dir := filepath.Dir(path)
	resolved := filepath.Clean(filepath.Join(dir, target))
	rel, err := filepath.Rel(releaseDir, resolved)
	if err != nil || !filepath.IsLocal(rel) || rel == ".." {
		return false
	}
	return true
}

// removeReleaseDir removes a whole release (or leftover staging)
// directory as one atomic unit through the cache root. Relative symlinks
// inside are unlinked themselves, never followed; read-only directories
// are made writable before their contents are unlinked; every removal
// path is re-checked to stay inside the managed cache root. A partially
// removed release keeps its error so a later round can retry; consumers
// never see a half release because the exclusive lease proves no user is
// concurrent.
func removeReleaseDirFn(root *os.Root, rootPath, rel string) (freed int64, err error) {
	if !filepath.IsLocal(rel) {
		return 0, fmt.Errorf("refusing to remove outside tool cache root")
	}
	abs := filepath.Join(rootPath, rel)
	var dirs []string
	var leaves []struct {
		rel   string
		size  int64
		isSym bool
	}
	werr := filepath.WalkDir(abs, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		r, rerr := filepath.Rel(rootPath, p)
		if rerr != nil || !filepath.IsLocal(r) {
			return fmt.Errorf("path escaped tool cache root")
		}
		if d.Type()&os.ModeSymlink != 0 {
			leaves = append(leaves, struct {
				rel   string
				size  int64
				isSym bool
			}{rel: r, isSym: true})
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, r)
			return nil
		}
		fi, ferr := d.Info()
		if ferr != nil {
			return ferr
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("refusing non-regular entry %s", rel)
		}
		leaves = append(leaves, struct {
			rel   string
			size  int64
			isSym bool
		}{rel: r, size: fi.Size()})
		return nil
	})
	if werr != nil {
		return 0, werr
	}
	// Make directories writable before unlinking read-only content.
	for _, d := range dirs {
		fi, serr := root.Lstat(d)
		if serr == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 && fi.Mode().Perm()&0o200 == 0 {
			_ = os.Chmod(filepath.Join(rootPath, d), fi.Mode().Perm()|0o200)
		}
	}
	for _, f := range leaves {
		if rerr := root.Remove(f.rel); rerr != nil {
			return freed, rerr
		}
		freed += f.size
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if rerr := root.Remove(dirs[i]); rerr != nil {
			return freed, rerr
		}
	}
	return freed, nil
}

// pruneEmptyToolchainDirs removes empty directories strictly below the
// toolchain top: empty <tool>/<os>-<arch>/ leftovers after the last
// version of a platform or tool was reclaimed. The toolchain top itself,
// its <tool> children and never a symlink are removed only when empty.
func pruneEmptyToolchainDirs(top string) {
	entries, err := os.ReadDir(top)
	if err != nil {
		return
	}
	for _, te := range entries {
		if te.Type()&os.ModeSymlink != 0 || !te.IsDir() {
			continue
		}
		toolPath := filepath.Join(top, te.Name())
		platforms, err := os.ReadDir(toolPath)
		if err != nil {
			continue
		}
		for _, pe := range platforms {
			if pe.Type()&os.ModeSymlink != 0 || !pe.IsDir() {
				continue
			}
			platPath := filepath.Join(toolPath, pe.Name())
			_ = os.Remove(platPath) // succeeds only when empty
		}
		_ = os.Remove(toolPath) // succeeds only when empty
	}
}
