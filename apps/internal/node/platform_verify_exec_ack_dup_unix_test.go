//go:build unix

package node

import (
	"os"
	"syscall"
)

// dupTestWriter retains one extra reference to a pipe writer so a test can
// stand in for a surviving descendant holding the launch acknowledgement
// pipe open (unix: a real fd dup).
func dupTestWriter(f *os.File) (*os.File, error) {
	fd, err := syscall.Dup(int(f.Fd()))
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "retained-writer"), nil
}
