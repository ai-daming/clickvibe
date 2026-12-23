//go:build !windows

package node

import (
	"os"
	"syscall"
)

type residueInfo = syscall.Stat_t

func residueIdentity(_ string, info os.FileInfo) (*residueInfo, bool) {
	s, ok := info.Sys().(*syscall.Stat_t)
	return s, ok
}

func residueUser(_ string, info *residueInfo) bool { return info.Uid == uint32(os.Geteuid()) }

func sameOwnerDev(a, b *residueInfo) bool { return a.Uid == b.Uid && a.Dev == b.Dev }

func canGrantDirWrite(_ *os.File, info os.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Getuid())
}
