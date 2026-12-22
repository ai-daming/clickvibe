// Package gocache owns the ClickVibe-managed Go build cache: one shared,
// regenerable cache that every team and check task of one installation
// reuses instead of the user's own ~/.cache/go-build. Resolution
// distinguishes an inherited GOCACHE — which keeps its original behaviour
// and is never adopted for cleanup — from a configured or install-default
// path, which is managed: aged and capacity-bound by the runner's sweep
// through a lease that active team processes hold, so a trim never
// overlaps a live build.
package gocache

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Marker is the ownership file inside a managed cache: only a cache whose
// marker is a regular, non-hard-linked file carrying exactly markerContent
// is trimmed or written, so a pre-existing foreign directory at the same
// path is never adopted or rewritten.
const Marker = "clickvibe-go-build.marker"

// markerContent is the exact, only accepted marker payload.
const markerContent = "clickvibe managed go build cache\n"

// errHardLinkedMarker marks the link-count anomaly on an ownership
// marker: a singly linked regular file is required, so a marker sharing
// its inode with anything else is refused — however exact its content
// and however staging-shaped the extra link. Only the fallback link
// publication on platforms without a no-replace rename can expose the
// state transiently, and only while a peer publisher is mid-flight.
var errHardLinkedMarker = errors.New("hard-linked ownership marker")

// LeaseName is the lock file shared between team leases and the trim.
const LeaseName = "lease.lock"

// Defaults: entries unused for 14 days are reclaimable; the capacity
// target is 10 GB. The capacity target actively drives reclaiming cold
// data from oldest to newest; entries Go touched within the last hour are
// protected (Go refreshes an entry's mtime on use with roughly one-hour
// precision), and whatever still exceeds the target is reported as
// protected occupancy.
const (
	DefaultRetainDays = 14
	DefaultCapacityMB = 10 * 1024
	goMtimePrecision  = time.Hour
	defaultSubdirRel  = ".local/clickvibe/cache/go-build"
)

// Layout is a resolved build cache: its absolute path and whether this
// installation manages it.
type Layout struct {
	Path    string
	Managed bool
}

// Options carries the retention and capacity parameters; zero fields keep
// the safe defaults.
type Options struct {
	Retain   time.Duration // entries unused longer than this are reclaimable
	Capacity int64         // byte target after reclaiming cold data
}

func (o Options) withDefaults() Options {
	if o.Retain <= 0 {
		o.Retain = DefaultRetainDays * 24 * time.Hour
	}
	if o.Capacity <= 0 {
		o.Capacity = int64(DefaultCapacityMB) << 20
	}
	return o
}

// Resolve picks the build cache: an explicit environment GOCACHE wins and
// stays unmanaged (its original behaviour is preserved and it is never
// adopted for cleanup); otherwise a configured absolute path is managed;
// otherwise the install default under the user's home is managed. Both
// the runner's trim and the team side use this one rule, so they can never
// disagree about which cache is managed.
func Resolve(envCache, cfgPath string) (Layout, error) {
	if envCache != "" {
		if !filepath.IsAbs(envCache) {
			return Layout{}, fmt.Errorf("GOCACHE %q is not an absolute path", envCache)
		}
		return Layout{Path: filepath.Clean(envCache)}, nil
	}
	if cfgPath != "" {
		if !filepath.IsAbs(cfgPath) {
			return Layout{}, fmt.Errorf("configured go build cache %q is not an absolute path", cfgPath)
		}
		return Layout{Path: filepath.Clean(cfgPath), Managed: true}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return Layout{}, fmt.Errorf("resolve home for the managed go build cache: %v", err)
	}
	return Layout{Path: filepath.Join(home, defaultSubdirRel), Managed: true}, nil
}

// Managed cache paths travel from the runner's Execute — the single funnel
// for resident claims, -once runs, hidden team children and merge-queue
// verifications — into the team through the context, so every flow of one
// installation resolves the same cache without touching the process
// environment.
type ctxKey struct{}

func WithCache(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, ctxKey{}, path)
}

// FromContext returns the managed cache path configured for this run, or
// "" when none was configured.
func FromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, _ := ctx.Value(ctxKey{}).(string)
	return p
}

// validateManagedPath refuses a cache path that is the filesystem root or
// traverses any symlink other than the platform's standard root aliases
// (macOS /tmp and /var). Existing and missing components alike are
// checked, so nothing is ever written behind a link.
func validateManagedPath(p string) error {
	clean := filepath.Clean(p)
	if !filepath.IsAbs(clean) {
		return fmt.Errorf("cache path %q is not absolute", p)
	}
	if clean == string(filepath.Separator) {
		return errors.New("refusing the filesystem root as a cache path")
	}
	real, err := resolveAlias(clean)
	if err != nil {
		return err
	}
	// Walk from the root down: every existing component above the first
	// missing one is checked, so a missing leaf never hides an upper
	// symlink or non-directory.
	var comps []string
	for cur := real; cur != string(filepath.Separator); cur = filepath.Dir(cur) {
		comps = append(comps, cur)
	}
	for i := len(comps) - 1; i >= 0; i-- {
		cur := comps[i]
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // everything above has been fully checked
			}
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("cache path %s traverses the symlink %s", p, cur)
		}
		if !fi.IsDir() {
			return fmt.Errorf("cache path %s traverses the non-directory %s", p, cur)
		}
	}
	return nil
}

// owned validates the cache's ownership without writing anything: the
// marker must be a regular, singly linked file with exactly the expected
// content, reached without traversing any symlink.
func (l Layout) owned() error {
	if err := validateManagedPath(l.Path); err != nil {
		return err
	}
	fi, err := os.Lstat(l.Path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("go build cache %s is not a real directory", l.Path)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		return err
	}
	defer root.Close()
	return ownedMarker(root, l.Path)
}

// ownedMarker validates the ownership marker through one already-open
// root: the marker must be a regular, singly linked file carrying exactly
// the expected content, reached without traversing any symlink.
func ownedMarker(root *os.Root, path string) error {
	// The marker is validated before it is ever opened: os.Root follows
	// internal symlinks and a FIFO open would block, so the name is
	// Lstat'ed first and any link or special file is refused outright.
	fi, err := root.Lstat(Marker)
	if err != nil {
		return err // includes ErrNotExist: ownership unknown
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return fmt.Errorf("go build cache %s holds a non-regular ownership marker", path)
	}
	f, err := root.Open(Marker)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err = f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("go build cache %s holds a non-regular ownership marker", path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return fmt.Errorf("go build cache %s holds a %w", path, errHardLinkedMarker)
	}
	b, err := io.ReadAll(io.LimitReader(f, int64(len(markerContent))+1))
	if err != nil {
		return err
	}
	if len(b) < len(markerContent) {
		// The marker file is created before its content is written, so a
		// concurrent Ensure can observe a still-empty or partially written
		// marker. A shorter payload that is a prefix of the exact marker
		// content can only come from that in-flight publication (or a
		// foreign placeholder that still must not be adopted), so ownership
		// is reported as not yet established and the caller's existing
		// unmarked-cache handling decides. Any other shorter content stays
		// a foreign marker.
		if strings.HasPrefix(markerContent, string(b)) {
			return fs.ErrNotExist
		}
		return fmt.Errorf("go build cache %s holds a foreign ownership marker", path)
	}
	if string(b) != markerContent {
		return fmt.Errorf("go build cache %s holds a foreign ownership marker", path)
	}
	return nil
}

// Owned validates the cache's ownership read-only: the marker must be a
// regular, singly linked file carrying exactly this installation's content,
// reached without traversing any symlink. It never creates, adopts or
// writes anything, so an observer may use it to decide whether a cache is
// this installation's without affecting it.
func (l Layout) Owned() error { return l.owned() }

// Ensure creates a managed cache and its ownership marker. An existing
// directory is only adopted when it already carries this installation's
// exact marker: a foreign or unmarked directory — however empty — is
// never taken over, and no marker is written into one. An unmanaged
// layout is a no-op.
func (l Layout) Ensure() error {
	if !l.Managed {
		return nil
	}
	if err := validateManagedPath(l.Path); err != nil {
		return err
	}
	// The leaf directory is created with a plain Mkdir, not MkdirAll:
	// Mkdir is atomic, so a concurrent creator's directory is never
	// mistaken for one this Ensure made — it is adopted as pre-existing
	// and refused unless it already carries the marker.
	_, err := os.Lstat(l.Path)
	created := false
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
			return fmt.Errorf("create go build cache %s: %w", l.Path, err)
		}
		mkdirErr := os.Mkdir(l.Path, 0o700)
		if mkdirErr != nil && !errors.Is(mkdirErr, fs.ErrExist) {
			return fmt.Errorf("create go build cache %s: %w", l.Path, mkdirErr)
		}
		created = mkdirErr == nil
		// Re-validate: the directories just created must be real, not a
		// race through a swapped-in symlink.
		if err := validateManagedPath(l.Path); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	switch ownErr := l.owned(); {
	case ownErr == nil:
		return nil
	case errors.Is(ownErr, fs.ErrNotExist):
		if !created {
			// A concurrent Ensure of this installation may have created
			// the directory a moment ago and not yet written its marker.
			// Re-check briefly before refusing: a foreign directory just
			// fails a little later, a racing peer converges immediately.
			if err := waitOwnedMarked(l); err == nil {
				return nil
			}
			return fmt.Errorf("go build cache %s exists without this installation's marker; not adopting it", l.Path)
		}
		root, rerr := os.OpenRoot(l.Path)
		if rerr != nil {
			return rerr
		}
		defer root.Close()
		return publishMarker(root, l.Path)
	default:
		return ownErr
	}
}

// markerTempPrefix is the staging-name prefix a marker is published
// through: each publisher stages under its own exclusively created name,
// so two publishers never share — and can never truncate or be redirected
// through — the same staging file.
const markerTempPrefix = Marker + ".publish-"

// publishMarker installs the ownership marker without ever replacing an
// existing entry. The exact content is written to a staging file that only
// this publisher created (O_CREAT|O_EXCL, so a pre-existing staging name —
// a symlink, a hard link, anything — is refused, never followed or
// truncated). Where the platform has an atomic no-replace move (Linux
// renameat2 RENAME_NOREPLACE, macOS renamex_np RENAME_EXCL) the staging
// file is moved onto Marker with it: the marker appears fully formed with
// exactly one link or not at all, so no interleaving can expose an empty,
// partial or two-linked marker, and an interrupted publisher leaves at
// most a harmless staging file. Elsewhere the staging file is linked onto
// Marker, which also refuses to replace any existing entry; the momentary
// two-link state that path can expose is handled by the adoption grace in
// publishMarkerWith. On EEXIST the existing marker is
// verified: this installation's own marker (a racing publisher's) is
// success, anything else is the foreign-marker failure. The verification
// tolerates the momentary extra link a concurrent link-path publisher
// leaves between its link and its staging removal; anything persisting
// past a short grace period is a real anomaly and is refused. The staging
// file is always removed again; on the rename path it is already gone by
// then.
func publishMarker(root *os.Root, path string) error {
	if noReplaceSupported {
		// The production publication never injects a seam: the no-replace
		// move and the staging removal both go through the cache root that
		// validated the path, and the move itself is anchored to the
		// directory descriptor opened with O_NOFOLLOW.
		return publishMarkerWith(root, path, func(staging, marker string) error {
			dirfd, err := openCacheDir(path)
			if err != nil {
				return fmt.Errorf("mark go build cache %s: %w", path, err)
			}
			defer unix.Close(dirfd)
			return renameNoReplace(dirfd, staging, marker)
		})
	}
	return publishMarkerWith(root, path, root.Link)
}

func publishMarkerWith(root *os.Root, path string, install func(oldname, newname string) error) error {
	staging, err := stageMarkerContent(root, path)
	if err != nil {
		return err
	}
	defer root.Remove(staging) // on the link path this drops the marker back to one link
	for attempt := 0; ; attempt++ {
		err := install(staging, Marker)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("mark go build cache %s: %w", path, err)
		}
		// Marker already exists: adopt only a verified, exactly matching
		// marker; a transient extra link from a peer publisher's own
		// staging is retried briefly, any persistent anomaly is refused.
		switch verr := verifyMarkerForAdoption(root, path); {
		case verr == nil:
			return nil
		case errors.Is(verr, fs.ErrNotExist) && attempt < 10:
			// Removed again between the link failure and the check (a
			// peer's staging lifecycle): try the link once more.
			time.Sleep(5 * time.Millisecond)
		default:
			return fmt.Errorf("mark go build cache %s: %w", path, verr)
		}
	}
}

// stageMarkerContent writes the exact marker payload to a staging file
// this publisher exclusively created and returns its name.
func stageMarkerContent(root *os.Root, path string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("mark go build cache %s: %w", path, err)
	}
	staging := markerTempPrefix + hex.EncodeToString(raw[:])
	f, err := root.OpenFile(staging, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", fmt.Errorf("mark go build cache %s: %w", path, err)
	}
	if _, err = f.Write([]byte(markerContent)); err != nil {
		f.Close()
		_ = root.Remove(staging)
		return "", fmt.Errorf("mark go build cache %s: %w", path, err)
	}
	if err = f.Close(); err != nil {
		_ = root.Remove(staging)
		return "", fmt.Errorf("mark go build cache %s: %w", path, err)
	}
	return staging, nil
}

// verifyMarkerForAdoption verifies an already-present marker through the
// strict ownership check, retrying briefly while the only anomaly is a
// hard link: a concurrent publisher leaves the freshly linked marker
// two-linked for the moment between its link and its staging removal, and
// that transient state must not fail an adopting peer. Any state that
// persists past the grace period — a genuine hard link, foreign content,
// a wrong shape — is returned as-is.
func verifyMarkerForAdoption(root *os.Root, path string) error {
	var last error
	for i := 0; i < 25; i++ {
		last = ownedMarker(root, path)
		if last == nil || !errors.Is(last, errHardLinkedMarker) {
			return last
		}
		time.Sleep(5 * time.Millisecond)
	}
	return last
}

// waitOwnedMarked re-checks ownership for a bounded moment: a concurrent
// Ensure's marker write lands within microseconds, so a short poll closes
// the creation race without ever blocking on a foreign directory.
func waitOwnedMarked(l Layout) error {
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		if err := l.owned(); err == nil {
			return nil
		}
	}
	return errors.New("cache stayed unmarked")
}

// Lease is a held flock on the cache's lease file. The team process holds
// it shared for its lifetime; the fd keeps close-on-exec, because
// stripping that flag would leak the lock into every future child of the
// whole process. The lock therefore guards at process granularity: while
// any team process of this installation is alive, the trim cannot run.
type Lease struct{ f *os.File }

// errLeaseBusy marks lock contention: another holder owns the lease right
// now. Any other error is an I/O failure, reported with a redacted cause.
var errLeaseBusy = errors.New("lease busy")

// SharedLease acquires a shared lease on an already-ensured cache.
func (l Layout) SharedLease() (*Lease, error) {
	return acquireLease(l, syscall.LOCK_SH)
}

func acquireLease(l Layout, how int) (*Lease, error) {
	// The managed path itself is re-validated: a root swapped for a
	// symlink must never gain a lease — the lock would be created in
	// whatever the link points at, outside the managed cache.
	if err := validateManagedPath(l.Path); err != nil {
		return nil, fmt.Errorf("open lease: %w", err)
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		return nil, fmt.Errorf("open lease: %w", err)
	}
	defer root.Close()
	return leaseOn(root, how)
}

// leaseOn acquires the lease through one already-open root: the lease
// file travels through that root and is validated before it is opened: a
// symlinked, special or multiply linked lease.lock is refused outright —
// opening through a link chain could lock or even create a file outside
// the managed cache, and a FIFO open could block. Nothing here waits:
// every step fails fast or is LOCK_NB.
func leaseOn(root *os.Root, how int) (*Lease, error) {
	fi, err := root.Lstat(LeaseName)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("stat lease: %w", err)
	}
	if err == nil {
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("lease is not a regular file, refusing")
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
			return nil, fmt.Errorf("lease is hard-linked, refusing")
		}
	}
	f, err := root.OpenFile(LeaseName, os.O_RDWR, 0o600)
	if errors.Is(err, fs.ErrNotExist) {
		f, err = root.OpenFile(LeaseName, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	}
	if err != nil {
		return nil, fmt.Errorf("open lease: %w", err)
	}
	defer func() {
		if f != nil {
			f.Close()
		}
	}()
	// Re-check through the open descriptor: the file may have been swapped
	// between the Lstat and the open.
	fi, err = f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat lease: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("lease is not a regular file, refusing")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		return nil, fmt.Errorf("lease is hard-linked, refusing")
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLeaseBusy
		}
		return nil, fmt.Errorf("lock lease: %w", err)
	}
	// Close-on-exec stays set: the Go runtime already set it and clearing
	// it would leak this lock fd into every future child of the process.
	lease := &Lease{f: f}
	f = nil
	return lease, nil
}

func (l *Lease) Close() error {
	// The lock file itself is never removed: a second holder must not be
	// created by deleting the lock from under a blocked acquirer.
	return l.f.Close()
}

// isHex reports whether s is exactly n lowercase hexadecimal digits.
func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
}

// goEntryName reports whether name is a real Go build cache entry name
// under shard: exactly 64 lowercase hex digits whose first two match the
// shard, suffixed "-a" (a regular file) or "-d" (a directory holding
// exactly one executable file).
func goEntryName(shard, name string) bool {
	if len(name) != 66 || name[64] != '-' || (name[65] != 'a' && name[65] != 'd') {
		return false
	}
	return name[:2] == shard && isHex(name[:64])
}

// goDirName reports whether name is a real Go "-d" entry directory: a
// directory entry is only ever suffixed "-d" — a directory with a "-a"
// suffix is an unknown shape, never an executable cache, and is left
// untouched.
func goDirName(shard, name string) bool {
	return goEntryName(shard, name) && name[65] == 'd'
}

// entryObjectName names the single executable a "-d" entry directory
// holds: the entry's own name without its "-d" suffix.
func entryObjectName(name string) string { return name[:64] }

// isGoShard reports whether s is one of Go's two-hex shard directories
// 00..ff.
func isGoShard(s string) bool {
	return len(s) == 2 && isHex(s)
}

// Trim reclaims the managed cache's expired entries once: everything
// unused beyond the retention is removed regardless of capacity; when the
// remainder still exceeds the capacity target, cold entries — oldest
// first, never those Go touched within the last hour — are reclaimed
// until the total fits. It reports one line per skip, failure and summary
// through note; the reclaimed byte total counts only entries actually
// removed, so a partial round can be retried truthfully. Symlinks are
// never followed and never removed; objects that do not match the real Go
// cache layout stay untouched.
// amount. It returns the reclaimed bytes, whether the round hit a real
// failure, and the failure's own cause. Protective skips — a foreign or
// unmarked cache, a held lease, a missing directory — are not failures:
// they return no failure and the caller retries them next round. Existing
// callers may ignore the results.
func Trim(l Layout, o Options, now time.Time, note func(string)) (reclaimed int64, failed bool, lastErr error) {
	// The production trim never injects a remove seam: every deletion goes
	// through the same os.Root that validated the marker and the lease, so
	// nothing can escape the managed cache.
	return trimWith(l, o, now, note, nil)
}

func trimWith(l Layout, o Options, now time.Time, note func(string), remove func(string) error) (reclaimed int64, failed bool, lastErr error) {
	if note == nil {
		note = func(string) {}
	}
	if !l.Managed {
		return 0, false, nil
	}
	o = o.withDefaults()
	// Ownership first, without writing anything: a trim never creates a
	// lease file at a place of unknown ownership. A cache that does not
	// exist at all is skipped silently — the team side creates and marks
	// it first; an existing directory without a readable, exact marker is
	// an ownership-unknown case ops must be able to locate.
	if _, err := os.Lstat(l.Path); errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	// One root serves the whole trim: validate the path, verify the
	// marker, take the exclusive lease and remove entries — all through
	// the same open root, so a root swapped for a link mid-way is never
	// adopted and no second OpenRoot can land somewhere else.
	if err := validateManagedPath(l.Path); err != nil {
		note(fmt.Sprintf("go build cache ownership unknown (%s), not trimming", oneLine(err)))
		return 0, false, nil
	}
	root, err := os.OpenRoot(l.Path)
	if err != nil {
		note(fmt.Sprintf("go build cache open: %s", oneLineErr(err)))
		return 0, true, err
	}
	defer root.Close()
	if err := ownedMarker(root, l.Path); err != nil {
		note(fmt.Sprintf("go build cache ownership unknown (%s), not trimming", oneLine(err)))
		return 0, false, nil
	}
	// Lease priority: a shared lease held by any active team beats both
	// the age and the capacity rules. Contention is a skip, retried by the
	// next sweep; an I/O failure is reported with its redacted cause.
	ex, err := leaseOn(root, syscall.LOCK_EX)
	if errors.Is(err, errLeaseBusy) {
		note("go build cache trim skipped: an active lease is held")
		return 0, false, nil
	}
	if err != nil {
		note(fmt.Sprintf("go build cache trim failed: %s", oneLine(err)))
		return 0, true, err
	}
	defer ex.Close()

	// Every removal goes through this same os.Root: a path can never
	// resolve outside the cache root, whatever substitution or race a
	// removed entry's name carries. An injected remove seam still has to
	// resolve inside the root.
	remover := func(p string) error {
		rel, err := filepath.Rel(l.Path, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("refusing to remove outside the cache root")
		}
		return root.Remove(rel)
	}
	if remove != nil {
		remover = remove
	}

	type entry struct {
		path  string
		size  int64
		mtime time.Time
		isDir bool
	}
	var entries []entry
	var total int64
	err = filepath.WalkDir(l.Path, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			note(fmt.Sprintf("go build cache walk %s: %s", filepath.Base(p), oneLineErr(werr)))
			return nil // keep going: a partial round is a retried round
		}
		if p == l.Path {
			return nil
		}
		// Only real directories directly under the cache root are Go's
		// shards; anything else — a symlinked shard included — is not
		// traversed.
		if d.IsDir() && filepath.Dir(p) == l.Path {
			if !isGoShard(d.Name()) {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			shard := filepath.Base(filepath.Dir(p))
			// A "-d" entry directory holds exactly one executable; the
			// entry's identity lives in the directory itself. A "-a"
			// suffix belongs to regular files only: a directory with one
			// is an unknown shape and stays untouched.
			if goDirName(shard, d.Name()) && filepath.Dir(filepath.Dir(p)) == l.Path {
				if info, err := d.Info(); err == nil {
					entries = append(entries, entry{path: p, size: dDirSize(p), mtime: info.ModTime(), isDir: true})
					total += entries[len(entries)-1].size
				}
				return fs.SkipDir // the -d content is one unit, not walked
			}
			return fs.SkipDir // unknown directory shape: preserved untouched
		}
		if !d.Type().IsRegular() {
			return nil // links and specials are never followed or removed
		}
		shard := filepath.Base(filepath.Dir(p))
		if !isGoShard(shard) || !goEntryName(shard, d.Name()) || d.Type().IsDir() {
			return nil // ownership bookkeeping and unknown objects stay
		}
		info, err := d.Info()
		if err != nil {
			note(fmt.Sprintf("go build cache stat %s: %s", filepath.Base(p), oneLineErr(err)))
			return nil
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
			return nil // a hard link may share bytes with unknown data outside: never removed
		}
		entries = append(entries, entry{path: p, size: info.Size(), mtime: info.ModTime()})
		total += info.Size()
		return nil
	})
	if err != nil {
		note(fmt.Sprintf("go build cache walk: %s", oneLineErr(err)))
		return reclaimed, true, err
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].mtime.Equal(entries[j].mtime) {
			return entries[i].path < entries[j].path
		}
		return entries[i].mtime.Before(entries[j].mtime)
	})
	var removed int
	var lastFailure error
	removeEntry := func(e entry) {
		if e.isDir {
			// Remove the single executable first, then the directory: the
			// inner object must be a regular, singly linked, executable
			// file named like the entry itself, or a program name whose
			// streamed SHA256 equals the entry's OutputID — a symlink, a
			// hard link, a missing exec bit, a mismatching program file or
			// any extra object marks the entry malformed and it stays
			// untouched for the next round. The directory is listed and
			// the file is read through the same root that validated the
			// marker, so a swapped-in link is never followed.
			relDir, relErr := filepath.Rel(l.Path, e.path)
			if relErr != nil || !filepath.IsLocal(relDir) {
				failed = true
				lastFailure = fmt.Errorf("malformed -d entry %s", filepath.Base(e.path))
				return
			}
			df, err := root.Open(relDir)
			if err != nil {
				note(fmt.Sprintf("go build cache reclaim %s: %s (kept for retry)", filepath.Base(e.path), oneLineErr(err)))
				failed = true
				lastFailure = err
				return
			}
			inner, rerr := df.ReadDir(-1)
			df.Close()
			if rerr != nil || len(inner) != 1 {
				failed = true
				if rerr != nil {
					lastFailure = rerr
				} else {
					lastFailure = fmt.Errorf("malformed -d entry %s", filepath.Base(e.path))
				}
				return
			}
			entryName := filepath.Base(e.path)
			hash := entryObjectName(entryName)
			regular := inner[0].Type().IsRegular()
			ok := false
			var innerInfo fs.FileInfo
			if regular {
				innerInfo, err = inner[0].Info()
				if err == nil && innerInfo.Mode().IsRegular() && innerInfo.Mode().Perm()&0o111 != 0 {
					linked := true
					if st, sok := innerInfo.Sys().(*syscall.Stat_t); sok {
						linked = st.Nlink == 1
					}
					if linked {
						if inner[0].Name() == hash {
							ok = true
						} else if verifyDEntryOutputID(root, filepath.Join(relDir, inner[0].Name()), hash) {
							// Go's PutExecutable copies the built output
							// under the program's own name: a non-hash
							// inner name belongs to this entry only when
							// its bytes hash to the entry's OutputID.
							ok = true
						}
					}
				}
			}
			if !ok {
				failed = true
				lastFailure = fmt.Errorf("malformed -d entry %s", filepath.Base(e.path))
				return
			}
			innerPath := filepath.Join(e.path, inner[0].Name())
			if err := remover(innerPath); err != nil {
				note(fmt.Sprintf("go build cache reclaim %s: %s (kept for retry)", filepath.Base(innerPath), oneLineErr(err)))
				failed = true
				lastFailure = err
				return
			}
			// The executable's bytes are already gone: count them now, so
			// a failed directory removal still reports the truth.
			reclaimed += e.size
			if err := remover(e.path); err != nil {
				msg := strings.ReplaceAll(oneLineErr(err), e.path, filepath.Base(e.path))
				note(fmt.Sprintf("go build cache reclaim %s: %s (kept for retry)", filepath.Base(e.path), msg))
				failed = true
				lastFailure = err
				return
			}
			removed++
			return
		}
		if err := remover(e.path); err != nil {
			msg := strings.ReplaceAll(oneLineErr(err), e.path, filepath.Base(e.path))
			note(fmt.Sprintf("go build cache reclaim %s: %s (kept for retry)", filepath.Base(e.path), msg))
			failed = true
			lastFailure = err
			return
		}
		reclaimed += e.size
		removed++
	}
	// Retention first: entries expired strictly beyond the retention go
	// regardless of the capacity target — an entry unused exactly the
	// retention duration is not yet expired.
	i := 0
	for ; i < len(entries); i++ {
		e := entries[i]
		if now.Sub(e.mtime) <= o.Retain {
			break // sorted cold-first: the rest is younger
		}
		removeEntry(e)
	}
	// Capacity: while the remaining total is above the target, reclaim the
	// coldest entries too — but never one Go touched within the last hour,
	// because Go refreshes entry mtimes on use with roughly one-hour
	// precision and a running build's hot entries must survive.
	remaining := total - reclaimed
	for ; i < len(entries) && remaining > o.Capacity; i++ {
		e := entries[i]
		if now.Sub(e.mtime) < goMtimePrecision {
			break // everything newer is protected
		}
		before := reclaimed
		removeEntry(e)
		remaining -= reclaimed - before
	}
	if removed > 0 || failed || reclaimed > 0 {
		note(fmt.Sprintf("go build cache reclaimed %d bytes from %d entries; %d bytes remain", reclaimed, removed, remaining))
	}
	if remaining > o.Capacity {
		if failed {
			note(fmt.Sprintf("go build cache still holds %d bytes above the %d byte target; failed reclaims keep their entries for retry", remaining, o.Capacity))
		} else {
			note(fmt.Sprintf("go build cache still holds %d bytes above the %d byte target; the remaining entries are recent and protected", remaining, o.Capacity))
		}
	}
	return reclaimed, failed, lastFailure
}

// verifyDEntryOutputID streams the named file inside root and reports
// whether its SHA256 equals the hex OutputID: the file is read through the
// same root that performs the removal, so a swapped-in symlink is never
// followed and the bytes can never come from outside the cache.
func verifyDEntryOutputID(root *os.Root, rel, outputID string) bool {
	f, err := root.Open(rel)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == outputID
}

// dDirSize returns the size of a "-d" entry directory's single file; a
// malformed -d directory counts as zero — it is never reclaimed anyway.
func dDirSize(dir string) int64 {
	inner, err := os.ReadDir(dir)
	if err != nil || len(inner) != 1 {
		return 0
	}
	info, err := inner[0].Info()
	if err != nil {
		return 0
	}
	return info.Size()
}

func oneLineErr(err error) string {
	return strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\n", " "), "\r", " ")
}

func oneLine(err error) string {
	return oneLineErr(err)
}
