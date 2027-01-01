//go:build windows

package team

// Windows writable-grant preflight: before a container is prepared, every
// authorized path is checked without following reparse points and every
// ordinary file under it must have exactly one directory entry. A directory
// junction, a mount point or a hard link would let a grant reach an object
// outside the approved scope, so it is refused before anything starts.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// verifyWritableTrees validates all ordinary entries beneath every
// authorized writable root. Overlapping roots are checked once, by the
// outermost accepted root, so a large cache is not scanned repeatedly.
func verifyWritableTrees(ctx context.Context, roots []string) error {
	ordered := append([]string(nil), roots...)
	sort.SliceStable(ordered, func(i, j int) bool { return len(ordered[i]) < len(ordered[j]) })
	var accepted []string
	for _, root := range ordered {
		if err := ctx.Err(); err != nil {
			return err
		}
		root = filepath.Clean(root)
		covered := false
		for _, parent := range accepted {
			if mxcInsideDir(root, parent) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		if err := walkWritableTree(ctx, root); err != nil {
			return err
		}
		accepted = append(accepted, root)
	}
	return nil
}

// checkWritableRootComponents inspects every existing component of root from
// its volume down, using the original path string: GetFileAttributes reports
// a reparse point itself instead of following it, and an ancestor junction
// is refused before any descendant is considered. Empty, relative and
// control-character inputs are left for sandboxPaths to reject without
// touching any Windows API here.
func checkWritableRootComponents(ctx context.Context, root string) error {
	if root == "" || !filepath.IsAbs(root) {
		return nil
	}
	for i := 0; i < len(root); i++ {
		if root[i] < 0x20 || root[i] == 0x7f {
			return nil
		}
	}
	clean := filepath.Clean(root)
	if filepath.VolumeName(clean) == "" {
		return nil
	}
	return checkPathComponents(ctx, "writable path", clean)
}

// checkPathComponents is the single authoritative Windows component walk:
// it inspects every existing component of path from its volume down without
// following reparse points. GetFileAttributes reports a reparse point itself
// instead of following it, so a symlink, junction or mount point in the path
// or any ancestor is refused before anything follows it, and any lookup
// failure fails closed. subject prefixes every diagnostic ("writable path"
// for the grant preflight, "sandbox path" for the alias expansion) so each
// caller keeps its own wording. Cancellation is honored between components.
func checkPathComponents(ctx context.Context, subject, path string) error {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return fmt.Errorf("%s %q has no volume", subject, path)
	}
	sep := string(filepath.Separator)
	cur := vol + sep
	if err := checkPathComponent(ctx, subject, cur); err != nil {
		return err
	}
	rest := strings.TrimPrefix(path[len(vol):], sep)
	for _, part := range strings.Split(rest, sep) {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		if err := checkPathComponent(ctx, subject, cur); err != nil {
			return err
		}
	}
	return nil
}

// checkPathComponent inspects one path component without following reparse
// points; any lookup error fails closed.
func checkPathComponent(ctx context.Context, subject, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("%s %s: %w", subject, path, err)
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		return fmt.Errorf("%s %s: %w", subject, path, err)
	}
	if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("%s %s resolves through symlink or reparse point", subject, path)
	}
	return nil
}

// walkWritableTree traverses root without following reparse points. Every
// entry is checked for reparse and every ordinary file is opened for
// attributes only and closed immediately.
func walkWritableTree(ctx context.Context, root string) error {
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		info, err := d.Info()
		if err != nil {
			return fmt.Errorf("inspect writable entry %s: %w", path, err)
		}
		if writableIsReparse(info) {
			if info.IsDir() {
				return fmt.Errorf("writable directory %s resolves through symlink or reparse point", path)
			}
			return fmt.Errorf("writable file %s resolves through symlink or reparse point", path)
		}
		if info.IsDir() {
			return nil
		}
		return checkWritableFile(path)
	})
	if err != nil {
		return err
	}
	return ctx.Err()
}

func writableIsReparse(info os.FileInfo) bool {
	if info.Mode()&fs.ModeSymlink != 0 {
		return true
	}
	data, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// checkWritableFile opens path for attributes only, keeping reparse
// traversal disabled, and requires a non-reparse regular file with exactly
// one link. The handle is closed as soon as the metadata has been read.
func checkWritableFile(path string) error {
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("inspect writable file %s: %w", path, err)
	}
	h, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return fmt.Errorf("inspect writable file %s: %w", path, err)
	}
	var data windows.ByHandleFileInformation
	infoErr := windows.GetFileInformationByHandle(h, &data)
	windows.CloseHandle(h)
	if infoErr != nil {
		return fmt.Errorf("inspect writable file %s: %w", path, infoErr)
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("writable file %s resolves through symlink or reparse point", path)
	}
	if data.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
		return errors.New("writable entry " + path + " is a directory")
	}
	if data.NumberOfLinks != 1 {
		return fmt.Errorf("writable file %s has an existing hard link", path)
	}
	return nil
}
