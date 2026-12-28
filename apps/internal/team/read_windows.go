//go:build windows

package team

import (
	"os"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
	"golang.org/x/sys/windows"
)

// nonblockFlag is the no-op on Windows: opening a named pipe there does not
// block the way a Unix FIFO open does, so nothing needs clearing. The
// regular-file check after the open still rejects non-regular files.
const nonblockFlag = 0

// openReadNoFollow opens path for reading without traversing the final path
// element if it is a reparse point (the Windows analogue of O_NOFOLLOW and
// O_NONBLOCK on Unix). The caller closes the file.
func openReadNoFollow(path string) (*os.File, error) {
	return fileopen.ReadNoFollow(path)
}

func checkEvidenceSingleLink(f *os.File, _ os.FileInfo) bool {
	var info windows.ByHandleFileInformation
	err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info)
	return err == nil && info.NumberOfLinks == 1
}
