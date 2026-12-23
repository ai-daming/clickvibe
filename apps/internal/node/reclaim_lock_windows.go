//go:build windows

package node

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
	"golang.org/x/sys/windows"
)

// The open is the nonblocking lock on Windows. Never recreate a spool
// lost since Lstat, or touch evidence guarded by a shared or foreign file.
func lockSweepSpool(path string) (*os.File, error) {
	f, err := openSlotFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!owned(path, info) || !tempwrite.SameUserFile(f)) {
		err = errors.New("unverifiable spool lock identity")
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func openSweepProbe(path string) (*os.File, error) { return lockSweepSpool(path) }

// Root.RemoveAll unlinks by handle and ignores the read-only attribute
// on NTFS. A direct os.Remove may clear that shared attribute for every
// hard link, including a retained Git object outside this claim.
func removeClaimTree(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(filepath.Base(path))
}

// openSlotFile denies delete sharing for the lifetime of this handle.
// Deleting by handle cannot unlink a replacement at the same name.
func removeHeldLock(path string, lock *os.File) error {
	info, err := lock.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) || !owned(path, info) {
		return errors.New("lock identity changed during reclamation")
	}
	if err := markForDeletion(lock); err != nil {
		return err
	}
	// The directory can only be removed once the lock deletion is complete.
	return lock.Close()
}

// Acquire delete access to the claim directory while the spool is still
// locked. If another handle prevents removal, the next sweep still finds
// the original lock and can retry. Unlink both names through their handles.
func removeClaimDirectory(dir string, lock *os.File) error {
	name, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, windows.DELETE|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	directory := os.NewFile(uintptr(h), dir)
	defer directory.Close()
	info, err := directory.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("claim directory changed during reclamation")
	}
	if err := removeHeldLock(filepath.Join(dir, "spool.lock"), lock); err != nil {
		return err
	}
	return markForDeletion(directory)
}

func markForDeletion(lock *os.File) error {
	var flags uint32 = windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS
	err := windows.SetFileInformationByHandle(windows.Handle(lock.Fd()), windows.FileDispositionInfoEx, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)))
	runtime.KeepAlive(lock)
	return err
}
