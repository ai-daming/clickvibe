//go:build linux

package gocache

import (
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

func cloneHomeFile(src *os.File, dst *os.Root, rel string, mode fs.FileMode) error {
	out, err := dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(src.Fd())); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(mode); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
