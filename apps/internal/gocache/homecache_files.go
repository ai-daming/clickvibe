package gocache

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Only download stores enter the baseline. XDG and macOS cache directories
// cover tools that use the platform convention without explicit registration.
var homeDownloadStores = []string{
	".cache",
	"Library/Caches",
	".gradle/caches/modules-2",
	".gradle/wrapper/dists",
	".m2/repository",
	".npm/_cacache",
	".cargo/registry",
	".yarn/berry/cache",
	".local/share/pnpm/store",
	"go/pkg/mod",
}

func snapshotHome(src, dst *os.Root) error {
	return transferHome(src, dst, ".", false)
}

func promoteHome(src, dst *os.Root) error {
	return transferHome(src, dst, ".", true)
}

func transferHome(src, dst *os.Root, rel string, promote bool) error {
	entries, err := fs.ReadDir(src.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(rel, name)
		if promote && !downloadPath(path, entry.IsDir()) {
			continue
		}
		if err := transferHomeEntry(src, dst, entry, path, promote); err != nil {
			return err
		}
	}
	return nil
}

func transferHomeEntry(src, dst *os.Root, entry fs.DirEntry, path string, promote bool) error {
	name := entry.Name()
	if entry.IsDir() {
		dir, err := openHomeChild(src, name)
		if err != nil {
			return err
		}
		defer dir.Close()
		if err := dst.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		child, err := openHomeChild(dst, name)
		if err != nil {
			return err
		}
		defer child.Close()
		return transferHome(dir, child, path, promote)
	}
	if !entry.Type().IsRegular() {
		if promote {
			return nil
		}
		return errHomeUnsafe
	}
	info, err := src.Lstat(name)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || !singleEntry(src, name, info) {
		if promote {
			return nil
		}
		return errHomeUnsafe
	}
	file, err := openHomeFile(src, name)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) || !singleEntry(src, name, opened) {
		return errHomeUnsafe
	}
	mode := fs.FileMode(0o600) | opened.Mode().Perm()&0o100
	if promote {
		if metadata, err := isHomeOverlayMetadata(file); metadata || err != nil {
			return err
		}
		previous, err := dst.Lstat(name)
		switch {
		case err == nil:
			if !previous.Mode().IsRegular() || !singleEntry(dst, name, previous) {
				return errHomeUnsafe
			}
			if !opened.ModTime().After(previous.ModTime()) {
				return nil
			}
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		return addHomeDownload(file, dst, name, opened, mode, previous != nil)
	}
	if err := cloneHomeFile(file, dst, name, mode); err != nil {
		return err
	}
	return dst.Chtimes(name, opened.ModTime(), opened.ModTime())
}

func openHomeChild(root *os.Root, name string) (*os.Root, error) {
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, errHomeUnsafe
	}
	child, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	after, err := child.Stat(".")
	if err != nil || !os.SameFile(before, after) {
		_ = child.Close()
		return nil, errHomeUnsafe
	}
	return child, nil
}

func downloadPath(path string, dir bool) bool {
	name := strings.ToLower(filepath.Base(path))
	switch name {
	case ".ssh", ".aws", ".gnupg", ".git", ".gitconfig", ".netrc", ".npmrc",
		"credentials", "credentials.json", "init.d", "init.gradle", "init.gradle.kts",
		"gradle.properties", "settings.xml", "settings-security.xml":
		return false
	}
	if strings.HasSuffix(name, ".lock") || strings.HasSuffix(name, ".lck") ||
		strings.HasSuffix(name, ".part") || strings.HasSuffix(name, ".tmp") ||
		strings.HasSuffix(name, ".lastupdated") {
		return false
	}
	path = filepath.ToSlash(path)
	for _, store := range homeDownloadStores {
		if path == store || strings.HasPrefix(path, store+"/") || dir && strings.HasPrefix(store, path+"/") {
			return true
		}
	}
	return false
}

func addHomeDownload(src *os.File, dst *os.Root, name string, info os.FileInfo, mode fs.FileMode, replace bool) error {
	out, err := os.CreateTemp(dst.Name(), ".cv-download-")
	if err != nil {
		return err
	}
	staged := filepath.Base(out.Name())
	defer dst.Remove(staged)
	_, copyErr := io.CopyN(out, src, info.Size())
	if err := errors.Join(copyErr, out.Chmod(mode), out.Close()); err != nil {
		return err
	}
	after, err := src.Stat()
	if err != nil {
		return err
	}
	if info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		return errHomeUnsafe
	}
	if err := dst.Chtimes(staged, info.ModTime(), info.ModTime()); err != nil {
		return err
	}
	if replace {
		// A trusted newer cache index can refer to artifacts downloaded by
		// this batch. Publish it atomically while retaining unmodified files.
		return dst.Rename(staged, name)
	}
	return installNoReplace(dst, staged, name)
}
