//go:build windows

package connector

import (
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

// nlinkOf reads the link count from the file's own handle via
// windows.GetFileInformationByHandle, so the test asserts on the exact
// Windows answer, never an assumption from another field.
func nlinkOf(t *testing.T, path string) int {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("打开文件查询链接数: %v", err)
	}
	defer f.Close()
	var byh windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &byh); err != nil {
		t.Fatalf("GetFileInformationByHandle: %v", err)
	}
	return int(byh.NumberOfLinks)
}
