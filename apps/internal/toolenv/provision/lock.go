// Per-release exclusive locks, agreed with the reclaim wave: the lock
// file sits next to the release directories as <version>.lock and is
// flock-held for exactly one preparation of that tool/version/os/arch.
// The reclaim wave skips a version whose lock is held, and may remove a
// leftover lock file only under the tool cache's exclusive lease, when no
// acquirer can be in flight.
package provision

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// releaseLock is one held per-release flock.
type releaseLock struct{ f *os.File }

// acquireReleaseLock takes the exclusive per-release lock, waiting up to
// wait but always honouring ctx cancellation.
func acquireReleaseLock(ctx context.Context, releaseDir string, spec toolenv.Spec, wait time.Duration) (*releaseLock, error) {
	deadline := time.Now().Add(wait)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	lockPath := lockPathFor(releaseDir, spec)
	f, err := openLockFile(lockPath)
	if err != nil {
		return nil, fmt.Errorf("acquire %s %s: open release lock %s: %w", spec.Tool, spec.Version, lockPath, err)
	}
	for {
		err = lockExclusive(f)
		if err == nil {
			return &releaseLock{f: f}, nil
		}
		if !errors.Is(err, errLockBusy) {
			f.Close()
			return nil, fmt.Errorf("acquire %s %s: lock release %s: %w", spec.Tool, spec.Version, lockPath, err)
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("acquire %s %s: release lock %s still held by another publisher after %s, aborting", spec.Tool, spec.Version, lockPath, wait)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf("acquire %s %s: waiting for release lock: %w", spec.Tool, spec.Version, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// lockPathFor names the per-release lock file for a release directory:
// it sits beside the release directories, in the same parent.
func lockPathFor(releaseDir string, spec toolenv.Spec) string {
	return filepath.Join(filepath.Dir(releaseDir), spec.Version+lockSuffix)
}

// Close releases the per-release lock. The lock file itself stays in
// place: removing it under a waiter would let a second holder appear.
func (l *releaseLock) Close() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	if err != nil {
		return fmt.Errorf("release per-release lock: %w", err)
	}
	return nil
}

// openLockFile creates or opens the lock file without ever following a
// symlink: the leaf directory is verified as a real directory, and the
// lock file itself is opened through an os.Root, so a swapped-in symlink
// can neither carry the lock outside the managed cache nor alias another
// file. Ancestor components between the cache root and this directory are
// checked by verifyRealDirPath in Acquire.
func openLockFile(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	if fi, err := os.Lstat(dir); err == nil {
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("lock directory %s is not a real directory, refusing", dir)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("inspect lock directory %s: %w", dir, err)
	}
	// Concurrent first publishers of one release race on creating the
	// same lock name through independent os.Root handles: on the darwin
	// baseline the freshly created name was observed as a transient
	// ENOENT (TestAcquireConcurrentSameVersionPublishesOnce failed
	// deterministically; a retry against a freshly opened root cleared
	// it in every observed run, which is not a documented kernel
	// guarantee).
	// Retry only while the lock directory remains a real directory; any
	// other error, or a directory that turned into something else, is
	// reported as-is.
	for attempt := 0; ; attempt++ {
		root, err := os.OpenRoot(dir)
		if errors.Is(err, fs.ErrNotExist) {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("prepare lock directory: %w", err)
			}
			if root, err = os.OpenRoot(dir); err != nil {
				return nil, fmt.Errorf("open lock directory %s: %w", dir, err)
			}
		} else if err != nil {
			return nil, fmt.Errorf("open lock directory %s: %w", dir, err)
		}
		f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE, 0o600)
		if err == nil {
			root.Close()
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return nil, err
			}
			if !fi.Mode().IsRegular() {
				f.Close()
				return nil, fmt.Errorf("release lock %s is not a regular file, refusing", path)
			}
			return f, nil
		}
		root.Close()
		if attempt >= 2 || !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if fi, lerr := os.Lstat(dir); lerr != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return nil, err
		}
	}
}
