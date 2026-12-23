//go:build !windows

package tempwrite

import (
	"os"
	"syscall"
)

// createMarker exclusively creates the marker file; the caller writes
// the directory's own name and locks it with lockMarker.
func createMarker(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
}

// claimMarker opens the marker for reclaim. O_NONBLOCK so a marker
// replaced by a FIFO can never wedge the scan.
func claimMarker(path string) (*os.File, error) {
	return openMarkerRO(path)
}

// openMarkerRO opens the marker read-only for MarkMatches.
func openMarkerRO(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// lockMarker takes the non-blocking exclusive flock; the kernel holds
// it until the descriptor closes.
func lockMarker(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

// isLockErr reports whether err means the marker is held by another
// writer.
func isLockErr(err error) bool {
	return false // flock contention surfaces through lockMarker, never through open
}
