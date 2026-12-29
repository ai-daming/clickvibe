//go:build windows

package bootstrap

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// freeSpace reports the bytes available to the current user on the volume
// holding path, via GetDiskFreeSpaceEx. The avail value is quota-aware:
// it is the space this user's writes can actually consume.
func freeSpace(path string) (int64, error) {
	ptr, err := windows.UTF16PtrFromString(filepath.Clean(path))
	if err != nil {
		return 0, fmt.Errorf("resolve %s: %w", path, err)
	}
	var avail, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &avail, &total, &totalFree); err != nil {
		return 0, fmt.Errorf("GetDiskFreeSpaceEx %s: %w", path, err)
	}
	return int64(avail), nil
}
