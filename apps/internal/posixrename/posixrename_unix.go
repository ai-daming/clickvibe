//go:build !windows

// Package posixrename is the one replacement-rename mechanism shared by
// the server's atomic saves and the backup archiver. On Unix a single
// os.Rename already replaces atomically. On Windows a plain rename fails
// with "Access is denied" while any reader holds the destination open,
// even with FILE_SHARE_DELETE; the windows build therefore falls back to
// the NT POSIX-semantics rename (FILE_RENAME_INFO via
// SetFileInformationByHandle), which replaces such a destination
// atomically and still fails when an unrelated owner denies deletion.
// A read-only destination is never silently overwritten here; the
// backup archiver's explicit allowance is the only IgnoreReadonly path.
package posixrename

import "os"

// Replace renames src onto dst, replacing an existing dst atomically:
// the commit point of every atomic save.
func Replace(src, dst string) error {
	return os.Rename(src, dst)
}
