//go:build darwin

package gocache

import (
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func cloneHomeFile(src *os.File, dst *os.Root, rel string, mode fs.FileMode) error {
	parent, err := dst.Open(filepath.Dir(rel))
	if err != nil {
		return err
	}
	if err := unix.Fclonefileat(int(src.Fd()), int(parent.Fd()), filepath.Base(rel), unix.CLONE_NOOWNERCOPY); err != nil {
		_ = parent.Close()
		return err
	}
	if err := dst.Chmod(rel, mode); err != nil {
		_ = parent.Close()
		return err
	}
	return parent.Close()
}
