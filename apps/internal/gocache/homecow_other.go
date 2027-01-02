//go:build !linux && !darwin

package gocache

import (
	"io/fs"
	"os"
	"syscall"
)

func cloneHomeFile(src *os.File, dst *os.Root, rel string, mode fs.FileMode) error {
	return syscall.ENOTSUP
}

func openHomeFile(src *os.Root, name string) (*os.File, error) {
	return nil, syscall.ENOTSUP
}
