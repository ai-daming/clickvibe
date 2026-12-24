//go:build !windows

package server

// Shared test helpers for platform-specific filesystem facts. The Unix
// side keeps the original syscall semantics unchanged: a FIFO is planted
// directly and the physical allocation and device id come from stat(2).

import (
	"os"
	"syscall"
	"testing"
)

// makeSpecialFile plants a named pipe (FIFO) at path: the non-regular
// file stand-in the special-file refusal paths are tested against.
func makeSpecialFile(path string, mode uint32) error {
	return syscall.Mkfifo(path, mode)
}

// expectedAllocated returns the physical disk allocation of path
// (st_blocks * 512), exactly what the collectors measure.
func expectedAllocated(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Sys().(*syscall.Stat_t).Blocks * 512
}

// tierDev returns the st_dev of a path, or 0 when unknown, so tests can
// find a genuinely different volume for the release gate.
func tierDev(path string) uint64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(s.Dev)
	}
	return 0
}
