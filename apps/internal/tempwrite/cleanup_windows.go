//go:build windows

package tempwrite

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// finishCleanup is the Windows tail of CleanupWith: the marker is
// deleted through the very lock handle that proved ownership — the
// lock's share mode keeps the file from being unlinked by any other
// handle — and the directory is deleted through a handle opened for
// DELETE only after the path is confirmed to still resolve to the very
// directory this cleanup opened. Each pending deletion is committed when
// the corresponding handle closes. No path-based blind removal after the
// lock is released, and every failure is reduced to a redacted category.
func finishCleanup(tmp string, root *os.Root, info fs.FileInfo, lock *os.File, remove func(*os.Root, string) error) error {
	// An injected remove stays on the same path for the failure tests.
	// The production path is removeMarker, a no-op on Windows: the
	// marker is deleted below through the very lock handle that proved
	// ownership, so no path-based unlink races the held handle. A
	// missing entry or an injected sharing violation is absorbed; any
	// other failure is redacted.
	if err := remove(root, MarkerName); err != nil &&
		!errors.Is(err, fs.ErrNotExist) &&
		!errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return redact(err)
	}
	// A fresh identity is read through the anchored root before it is
	// closed: the root handle does not share DELETE, so the directory
	// could never be removed through it.
	mid, err := root.Stat(".")
	if err != nil {
		return redact(err)
	}
	if !os.SameFile(info, mid) {
		return fail("changed")
	}
	if err := root.Close(); err != nil {
		return redact(err)
	}
	// Open the directory itself for deletion: DELETE plus attribute
	// reads, sharing only read and write; the backup-semantics and
	// reparse-point flags keep a swapped-in link from being followed.
	pathp, err := windows.UTF16PtrFromString(tmp)
	if err != nil {
		return redact(err)
	}
	h, err := windows.CreateFile(pathp,
		windows.DELETE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return redact(err)
	}
	f := os.NewFile(uintptr(h), tmp)
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return redact(err)
	}
	// The directory must still be the very object this cleanup opened;
	// any replacement keeps everything as it is.
	if !os.SameFile(mid, stat) {
		return fail("changed")
	}
	disposition := byte(1)
	if err := windows.SetFileInformationByHandle(windows.Handle(lock.Fd()),
		windows.FileDispositionInfo, &disposition, 1); err != nil {
		return redact(err)
	}
	if err := lock.Close(); err != nil {
		return redact(err)
	}
	if err := windows.SetFileInformationByHandle(windows.Handle(f.Fd()),
		windows.FileDispositionInfo, &disposition, 1); err != nil {
		return redact(err)
	}
	return nil
}

// removeMarker is a no-op on Windows: finishCleanup deletes the marker
// through the lock handle itself, so no path-based unlink is needed.
// Injected failure callbacks in tests stay effective.
func removeMarker(root *os.Root) error {
	return nil
}
