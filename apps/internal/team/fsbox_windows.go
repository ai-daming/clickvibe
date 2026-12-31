//go:build windows

package team

import (
	"context"
	"fmt"

	"golang.org/x/sys/windows"
)

// expandSandboxAlias canonicalizes a sandbox path on Windows before the
// shared symlink comparison. NTFS 8.3 short names (C:\Users\XIAOXI~1\...)
// name the same real directory as their long form and must not be mistaken
// for a symlink, so the path is checked component by component with the
// authoritative checkPathComponents walk (every component is inspected
// against the raw attributes without following reparse points, and any
// lookup failure fails closed) and then expanded to its canonical long name
// via GetLongPathName before the shared comparison.
func expandSandboxAlias(clean string) (string, error) {
	if err := checkPathComponents(context.Background(), "sandbox path", clean); err != nil {
		return "", err
	}
	return windowsLongPath(clean)
}

// windowsLongPath expands any remaining 8.3 short components to their long
// names via GetLongPathName. GetLongPathName reports the required buffer
// size differently between the probe call (a NULL buffer returns the
// required length) and an insufficient-buffer retry (the return value is
// the required size including the terminating null, which the x/sys wrapper
// does not surface as an error because the return value is nonzero), so the
// length reported by one call cannot be trusted for the next: the buffer is
// grown and the call retried a bounded number of times, a trailing NUL is
// trimmed, and any remaining anomaly fails closed.
func windowsLongPath(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", fmt.Errorf("sandbox path %s: %w", p, err)
	}
	buf := make([]uint16, windows.MAX_PATH)
	for range 8 {
		n, err := windows.GetLongPathName(ptr, &buf[0], uint32(len(buf)))
		if err != nil {
			return "", fmt.Errorf("sandbox path %s: %w", p, err)
		}
		if n == 0 {
			return "", fmt.Errorf("sandbox path %s: empty long path", p)
		}
		if n <= uint32(len(buf)) {
			// Trim the terminating NUL the insufficient-buffer return
			// convention may leave inside the copied range.
			for n > 0 && buf[n-1] == 0 {
				n--
			}
			if n == 0 {
				return "", fmt.Errorf("sandbox path %s: empty long path", p)
			}
			return windows.UTF16ToString(buf[:n]), nil
		}
		// Insufficient buffer: the reported size includes the terminating
		// null, so grow by one more than reported and retry.
		buf = make([]uint16, n+1)
	}
	return "", fmt.Errorf("sandbox path %s: long path length never settled between calls", p)
}
