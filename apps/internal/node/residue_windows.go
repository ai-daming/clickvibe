//go:build windows

package node

import (
	"os"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

type residueInfo struct {
	volume uint32
	Nlink  uint32
	owner  bool
}

// Every candidate must be the current user's, on the original volume.
func residueIdentity(path string, fi os.FileInfo) (*residueInfo, bool) {
	bi, err := storageFileInfo(path, fi)
	if err != nil {
		return nil, false
	}
	return &residueInfo{bi.VolumeSerialNumber, bi.NumberOfLinks, tempwrite.SameUserAt(path, fi)}, true
}
func residueUser(_ string, info *residueInfo) bool    { return info.owner }
func sameOwnerDev(a, b *residueInfo) bool             { return a.owner && b.owner && a.volume == b.volume }
func canGrantDirWrite(f *os.File, _ os.FileInfo) bool { return tempwrite.SameUserFile(f) }

// Windows reclaims through handle-based Root.RemoveAll, which ignores the
// read-only attribute; keep the existing owner-write check unchanged there.
func dirNeedsOwnerAccess(mode os.FileMode) bool       { return mode.Perm()&0o200 == 0 }
func dirWithOwnerAccess(mode os.FileMode) os.FileMode { return mode | 0o200 }
