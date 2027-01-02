//go:build linux

package gocache

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

var ErrHomeOverlayBusy = errors.New("project HOME overlay upper lease: private layer is in use")

// HomeOverlay holds the cache and project reader leases until the last
// command using the lower directory exits. Its upper is a private HOME.
type HomeOverlay struct {
	snapshot *ProjectHome
	reader   *Lease
	upper    *os.File
	work     string
}

func PrepareHomeOverlay(cachePath, project, home string, protected ...string) (*HomeOverlay, error) {
	h, err := openProjectHome(cachePath, project, home, protected)
	if err != nil {
		return nil, err
	}
	o := &HomeOverlay{snapshot: h}
	if err := o.prepare(home); err != nil {
		o.Close()
		return nil, err
	}
	h.touch()
	return o, nil
}

func (o *HomeOverlay) prepare(home string) error {
	var err error
	o.reader, err = leaseOn(o.snapshot.project, leaseShared)
	if err != nil {
		return homeCacheError("overlay lower lease", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return homeCacheError("overlay upper", err)
	}
	if err := validateManagedPath(home); err != nil {
		return homeCacheError("overlay upper", err)
	}
	o.snapshot.home, err = os.OpenRoot(home)
	if err != nil {
		return homeCacheError("overlay upper", err)
	}
	o.upper, err = o.snapshot.home.Open(".")
	if err != nil {
		return homeCacheError("overlay upper", err)
	}
	// Never mount the same writable layer in two namespaces at once.
	// Lock the directory inode so the sandbox cannot unlink the lock.
	if err := lockLease(o.upper, leaseExclusive); err != nil {
		if errors.Is(err, errLeaseBusy) {
			return ErrHomeOverlayBusy
		}
		return homeCacheError("overlay upper lease", err)
	}
	o.work, err = os.MkdirTemp(filepath.Dir(home), ".cv-home-work-")
	if err != nil {
		return homeCacheError("overlay work", err)
	}
	return nil
}

func (o *HomeOverlay) Paths() (lower, upper, work string) {
	return o.snapshot.baseline.Name(), o.snapshot.home.Name(), o.work
}

// Promote is called by trusted checks after every sandbox has exited.
func (o *HomeOverlay) Promote() error {
	o.ReleaseLower()
	return o.snapshot.Promote()
}

// ReleaseLower drops the reader lease after the overlay is no longer needed,
// including when the sandbox falls back to the private upper alone.
func (o *HomeOverlay) ReleaseLower() {
	if o.reader != nil {
		_ = o.reader.Close()
		o.reader = nil
	}
}

func (o *HomeOverlay) Close() {
	o.ReleaseLower()
	if o.work != "" {
		// Overlayfs leaves an empty mode-000 directory inside workdir.
		_ = os.Remove(filepath.Join(o.work, "work"))
		_ = os.RemoveAll(o.work)
		o.work = ""
	}
	if o.upper != nil {
		_ = o.upper.Close()
		o.upper = nil
	}
	o.snapshot.Close()
}

// Non-root overlayfs uses user.overlay.*. A regular whiteout or metacopy
// record is kernel metadata, so its bytes are not a reusable download.
func isHomeOverlayMetadata(f *os.File) (bool, error) {
	for _, attr := range []string{"user.overlay.whiteout", "user.overlay.metacopy"} {
		_, err := unix.Fgetxattr(int(f.Fd()), attr, nil)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, unix.ENODATA), errors.Is(err, unix.ENOTSUP):
		default:
			return false, err
		}
	}
	return false, nil
}
