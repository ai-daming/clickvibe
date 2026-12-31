//go:build windows

package team

import (
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// expandSandboxAlias canonicalizes a sandbox path on Windows before the
// shared symlink comparison. NTFS 8.3 short names (C:\Users\XIAOXI~1\...)
// name the same real directory as their long form and must not be mistaken
// for a symlink, so the path is expanded to its canonical long form and
// every component from the volume root down is checked against the raw
// attributes: GetFileAttributes reports a reparse point itself instead of
// following it, so a genuine symlink, junction or mount point in the path
// or any ancestor is rejected here, before anything follows it. Attribute
// lookup failures fail closed.
func expandSandboxAlias(clean string) (string, error) {
	vol := filepath.VolumeName(clean)
	if vol == "" {
		return "", fmt.Errorf("sandbox path %q has no volume", clean)
	}
	sep := string(filepath.Separator)
	cur := vol + sep
	if err := sandboxComponentAttrs(cur); err != nil {
		return "", err
	}
	rest := strings.TrimPrefix(clean[len(vol):], sep)
	for _, part := range strings.Split(rest, sep) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := sandboxComponentAttrs(cur); err != nil {
			return "", err
		}
	}
	return windowsLongPath(clean)
}

// sandboxComponentAttrs inspects one path component without following
// reparse points. Any lookup error fails closed; a reparse point is
// reported with the same refusal wording the writable-tree checks use.
func sandboxComponentAttrs(path string) error {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("resolve sandbox path %s: %w", path, err)
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return fmt.Errorf("resolve sandbox path %s: %w", path, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("sandbox path %s resolves through symlink or reparse point", path)
	}
	return nil
}

// windowsLongPath expands any remaining 8.3 short components to their long
// names via GetLongPathName. It reports the canonical long path for an
// existing non-reparse path; a lookup failure fails closed.
func windowsLongPath(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox path %s: %w", p, err)
	}
	n, err := windows.GetLongPathName(ptr, nil, 0)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox path %s: %w", p, err)
	}
	if n == 0 {
		return "", fmt.Errorf("resolve sandbox path %s: empty long path", p)
	}
	buf := make([]uint16, n)
	n, err = windows.GetLongPathName(ptr, &buf[0], uint32(len(buf)))
	if err != nil {
		return "", fmt.Errorf("resolve sandbox path %s: %w", p, err)
	}
	if n > uint32(len(buf)) {
		return "", fmt.Errorf("resolve sandbox path %s: long path changed length between calls", p)
	}
	return windows.UTF16ToString(buf[:n]), nil
}
