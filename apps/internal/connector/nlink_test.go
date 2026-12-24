//go:build !windows

package connector

import (
	"os"
	"syscall"
	"testing"
)

// nlinkOf returns the exact link count of path, failing the test when it
// cannot be determined, so no assertion ever runs on an unknown identity.
func nlinkOf(t *testing.T, path string) int {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("查询链接数: %v", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: 文件信息不含链接数", path)
	}
	return int(st.Nlink)
}
