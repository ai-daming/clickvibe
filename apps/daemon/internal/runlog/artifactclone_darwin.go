//go:build darwin

package runlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// darwinMaxPathLen is MAXPATHLEN of the darwin kernel, the bound of one
// F_GETPATH result.
const darwinMaxPathLen = 1024

// cloneArtifact fast-path of one retention on darwin: clonefile(2) makes an
// APFS copy-on-write clone of the whole source at the temp path, so a
// GB-scale sparse source stays sparse on the log volume and the bytes are
// faithful without streaming. The clone binds itself to the recorded size
// and mode before returning nil, so a success means the temp file is the
// complete publication candidate. Every refusal — a non-APFS volume, a
// destination on another volume, an unresolvable source path — wraps
// errArtifactCloneUnavailable and the caller falls back to the streaming
// copy. clonefile(2) creates its destination atomically or not at all, so a
// refused attempt never leaves the temp file behind.
func cloneArtifact(scope *os.Root, root, tmpRel string, src *os.File, size int64) error {
	srcPath, err := darwinFdPath(int(src.Fd()))
	if err != nil {
		return fmt.Errorf("%w: %s", errArtifactCloneUnavailable, artifactCauseLine(err.Error()))
	}
	if err := unix.Clonefile(srcPath, filepath.Join(root, tmpRel), 0); err != nil {
		return fmt.Errorf("%w: %s", errArtifactCloneUnavailable, artifactCauseLine(err.Error()))
	}
	dst, err := scope.OpenFile(tmpRel, os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("runlog: open cloned artifact temp file: %w", err)
	}
	if err := finalizeArtifactCopy(dst, src, size); err != nil {
		_ = dst.Close()
		return err
	}
	if chmodErr := dst.Chmod(0o600); chmodErr != nil {
		_ = dst.Close()
		return chmodErr
	}
	if syncErr := errors.Join(dst.Sync(), dst.Close()); syncErr != nil {
		return fmt.Errorf("runlog: persist cloned artifact temp file: %w", syncErr)
	}
	return nil
}

// darwinFdPath resolves the kernel path of one open file descriptor with
// fcntl(F_GETPATH). The clone syscall takes paths, not descriptors, so the
// path of the already-opened and already-validated source descriptor is the
// only identity clonefile can consume.
func darwinFdPath(fd int) (string, error) {
	var buf [darwinMaxPathLen]byte
	_, _, errno := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), uintptr(unix.F_GETPATH), uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return "", errno
	}
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i]), nil
		}
	}
	return "", syscall.EINVAL
}
