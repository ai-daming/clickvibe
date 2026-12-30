package node

// Reclamation of claim trees whose Go module caches are read-only. The Go
// toolchain writes module caches as 0555 directories with 0444 files, so a
// plain RemoveAll cannot unlink their contents and an older sweep leaves
// the cache behind after deleting spool.lock — a directory the sweep then
// skips forever. Two pieces fix this: a claim is dismantled under its own
// spool lock with the lock unlinked last, so any removal failure leaves
// the lockable directory in place for a retry, and a strictly validated
// lockless residue path reclaims a tree that is nothing but read-only Go
// module caches by giving it its own spool lock first.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sweepResidue reclaims a lockless expired claim directory that is pure
// read-only Go module cache residue. The whole tree is validated before
// anything inside it is modified; anything that is not exactly that
// residue — foreign state, mixed content, writable look-alikes, links —
// is left exactly as it is, silently, and no spool lock is ever invented
// for it. Once the shape is confirmed the claim gets its own spool lock —
// created exclusively and flocked on the very same descriptor until the
// reclamation finishes, so a concurrent reclaimer that created the lock
// first is never robbed of it — and an interrupted reclamation is retried
// by the normal sweep mechanism instead of being re-derived from scratch.
// It returns the freed bytes measured before the removal, whether that
// measurement was complete, and whether the reclamation actually happened;
// freed is only meaningful when measured is true.
func sweepResidue(dir, label string, now time.Time, grace time.Duration, note func(string), noteFail func(string), remove func(string) error) (freed int64, measured, reclaimed bool) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return // foreign or vanished state, never touched
	}
	if now.Sub(info.ModTime()) < grace {
		return // inside the grace bound, whatever the shape
	}
	if !validateResidue(dir) {
		return
	}
	spool := filepath.Join(dir, "spool.lock")
	f, err := openSlotFile(spool, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		if !errors.Is(err, os.ErrExist) && !slotOpenBusy(err) {
			note(sweepNote(dir, label, "spool lock of %s: %v", label, err))
		}
		return // ErrExist: another reclaimer just created it and may hold it
	}
	if err := trySlotLock(f); err != nil {
		// Never remove the lock here: another process may hold it right now.
		f.Close()
		return
	}
	freedN, measured := treeSize(dir)
	if err := reclaimClaim(dir, remove, f); err != nil {
		f.Close()
		// A failed cleanup is a real failed reclamation: the round's
		// failure fact carries the bounded, redacted line.
		noteFail(sweepNote(dir, label, "reclaim %s: %v", label, err))
		return 0, false, false
	}
	f.Close()
	note(fmt.Sprintf("reclaimed %s", label))
	if !measured {
		return 0, false, true // reclaimed, but the freed amount stayed unknown
	}
	return freedN, true, true
}

// reclaimClaim removes a dead claim tree while its spool lock is held:
// every child except the lock itself is removed first, and the lock file
// and the claim directory are unlinked only once every child is gone.
// Each child is attempted independently: one undeletable path — a foreign
// user's directory the current account cannot remove — never blocks the
// removal of the remaining reclaimable space. When any child fails, the
// first failure is returned and the lock and directory stay in place, so
// the next sweep retries through the normal mechanism and nothing is
// removed without its lock.
func reclaimClaim(dir string, remove func(string) error, lock *os.File) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, e := range entries {
		if e.Name() == "spool.lock" {
			continue
		}
		if err := removeTree(filepath.Join(dir, e.Name()), remove); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return removeClaimDirectory(dir, lock)
}

// removeTree removes one child tree of a claim under its spool lock. The
// retry grants owner write and execute to directories only — regular files
// never need their own write bit to be unlinked, and no symlink is followed
// — so no file outside the tree is ever touched. The grant is best effort:
// one inaccessible path never stops the walk from restoring the others, and
// the retry frees everything it can. It is never called on the locked claim
// root itself, so its first plain attempt can never drop the spool lock. A
// failure stays retryable: nothing but directory permission bits inside
// this tree has changed.
func removeTree(root string, remove func(string) error) error {
	err := remove(root)
	if err == nil {
		return nil
	}
	_ = grantTreeDirWrite(root)
	if retryErr := remove(root); retryErr == nil {
		return nil
	}
	return err // the original cause is the diagnostic that matters
}

// moduleDirRe matches a real Go module directory name: a module path
// (already case-escaped with !, so it never contains uppercase letters or
// further restrictions beyond @) ending in a dotted semantic version —
// major.minor.patch at least, as every version the Go toolchain caches
// carries — an optional prerelease suffix and an optional +incompatible
// marker; pseudo-version directories like x@v0.0.0-20240101000000-abcdef
// match through their prerelease part. Any other @-carrying name is
// arbitrary text and is never accepted.
var moduleDirRe = regexp.MustCompile(`^[^@]+@v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+incompatible)?$`)

// memberName bounds the tmp member names the residue path accepts: the
// team host's own role ids, the built-in "@checks" scratch id, and every
// identifier the protocol deems safe — nothing else, so no arbitrary
// claim or role name and no "@any"-style look-alike is accepted.
func memberName(id string) bool {
	return id == "lead" || id == "review" || id == "@checks" || p.ValidID(id)
}

// cacheName reports whether name is a module cache directory a claim's
// member can hold.
func cacheName(name string) bool {
	return name == "go-mod" || name == "gomodcache"
}

// validateResidue reports whether dir is exactly the residue an
// interrupted reclamation can leave: the claim root holds only tmp, tmp
// holds only plain member directories, and each member holds only module
// caches — every entry the current user's, on one device, with no links
// and no foreign kinds. The whole tree is read before any modification,
// so a rejection leaves every subtree exactly as it was.
func validateResidue(dir string) bool {
	rootSt, err := lstatDir(dir)
	if err != nil {
		return false
	}
	// The residue is only ever the current user's own dead claim; a root
	// owned by anyone else — another account, or root itself — is foreign
	// state and is rejected before anything else is even looked at.
	if !residueUser(dir, rootSt) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "tmp" || !entries[0].IsDir() {
		return false
	}
	tmp := filepath.Join(dir, "tmp")
	tmpSt, err := lstatDir(tmp)
	if err != nil || !sameOwnerDev(tmpSt, rootSt) {
		return false
	}
	members, err := os.ReadDir(tmp)
	if err != nil || len(members) == 0 {
		return false
	}
	for _, m := range members {
		if !m.IsDir() || !memberName(m.Name()) {
			return false
		}
		mdir := filepath.Join(tmp, m.Name())
		mst, err := lstatDir(mdir)
		if err != nil || !sameOwnerDev(mst, rootSt) {
			return false
		}
		caches, err := os.ReadDir(mdir)
		if err != nil || len(caches) == 0 {
			return false
		}
		for _, c := range caches {
			if !c.IsDir() || !cacheName(c.Name()) {
				return false
			}
			if !readOnlyCache(filepath.Join(mdir, c.Name()), rootSt) {
				return false
			}
		}
	}
	return true
}

// readOnlyCache validates one module cache tree, the cache directory
// itself included: every branch below it must end in real read-only
// module@version directories with ordinary content, regular files live
// only inside such directories, every entry belongs to the current user
// with no symlinks and no multiply-linked files, and at least one version
// directory in the cache directly holds a go.mod — an old module without
// one is fine, a whole cache without any evidence is not.
func readOnlyCache(cache string, root *residueInfo) bool {
	st, err := lstatDir(cache)
	if err != nil || !sameOwnerDev(st, root) {
		return false
	}
	evidence, ok := checkCacheDir(cache, root, false)
	return ok && evidence
}

// checkCacheDir validates one directory level of a cache and reports
// whether some version directory below it directly holds a go.mod.
// inModule says regular files may live at this level — only inside a
// module version directory.
func checkCacheDir(dir string, root *residueInfo, inModule bool) (evidence, ok bool) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return false, false // an empty path is no cache, no module, nothing
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		fi, err := os.Lstat(path)
		if err != nil {
			return false, false // an unreadable entry is never skipped
		}
		if !fi.Mode().IsRegular() && !fi.Mode().IsDir() {
			return false, false // symlink or other foreign kind
		}
		s, okStat := residueIdentity(path, fi)
		if !okStat || !sameOwnerDev(s, root) {
			return false, false // foreign owner or device
		}
		if fi.Mode().IsRegular() {
			if !inModule {
				return false, false // a file outside any module directory
			}
			if s.Nlink != 1 {
				return false, false // shared with something outside this tree
			}
			continue // a nested go.mod is content, never evidence
		}
		// A directory outside a module is module content only when its name
		// is a real read-only version; anything else is an intermediate
		// branch leading down to such directories. Inside a module every
		// directory is content, at any depth. inModule is carried down
		// unchanged: once inside a module, nested directories never forget
		// it, and only the module root level — where inModule was still
		// false — can turn a go.mod into evidence.
		// Outside a module, any name carrying an @ is module-shaped text and
		// must be exactly a read-only version directory: a writable
		// @vX.Y.Z root impersonating an ordinary path branch — even with a
		// perfectly shaped read-only module nested inside — or any other @
		// name a real toolchain never writes is foreign state.
		if !inModule && strings.Contains(e.Name(), "@") {
			if !moduleDirRe.MatchString(e.Name()) || fi.Mode().Perm()&0o222 != 0 {
				return false, false
			}
		}
		isModule := !inModule && moduleDirRe.MatchString(e.Name()) && fi.Mode().Perm()&0o222 == 0
		if isModule {
			// Only a go.mod directly at the module root is evidence; a
			// missing one is an old module and fine, any other read error
			// rejects the cache.
			mfi, merr := os.Lstat(filepath.Join(path, "go.mod"))
			if merr != nil && !errors.Is(merr, fs.ErrNotExist) {
				return false, false
			}
			if merr == nil && mfi.Mode().IsRegular() {
				evidence = true
			}
		}
		childEvidence, childOK := checkCacheDir(path, root, inModule || isModule)
		if !childOK {
			return false, false
		}
		if childEvidence {
			evidence = true
		}
	}
	return evidence, true
}

// lstatDir lstats path and requires a directory, returning its stat.
func lstatDir(path string) (*residueInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() {
		return nil, errors.New("not a directory")
	}
	s, ok := residueIdentity(path, fi)
	if !ok {
		return nil, errors.New("stat unsupported")
	}
	return s, nil
}

// grantTreeDirWrite adds owner write and execute to every directory under
// root. The walk never follows symlinks, and each chmod targets the opened
// directory only after re-confirming it is the exact inode the walk listed,
// still a directory, still the current user's, and actually missing the
// bits. One inaccessible path is skipped so the rest of the tree is still
// granted; the first such failure is returned after the walk finishes.
// Regular files are never chmod'ed.
func grantTreeDirWrite(root string) error {
	var firstErr error
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return nil // keep walking the siblings this process can restore
		}
		if !d.IsDir() { // symlinks list as non-directories and are skipped
			return nil
		}
		if grantErr := grantOwnerWrite(path, d); grantErr != nil && firstErr == nil {
			firstErr = grantErr
		}
		return nil
	})
	return firstErr
}

func grantOwnerWrite(path string, listed fs.DirEntry) error {
	fi, err := listed.Info()
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	now, err := f.Stat()
	if err != nil {
		return err
	}
	// The opened descriptor must be the exact directory the walk listed:
	// a name swapped for a symlink or another file is never chmod'ed.
	if !os.SameFile(now, fi) {
		return errors.New("directory changed under the reclamation")
	}
	if !now.Mode().IsDir() || !dirNeedsOwnerAccess(now.Mode()) {
		return nil
	}
	if !canGrantDirWrite(f, now) {
		return nil // never widen a directory this process does not own
	}
	return f.Chmod(dirWithOwnerAccess(now.Mode()))
}
