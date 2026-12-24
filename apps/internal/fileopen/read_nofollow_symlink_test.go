//go:build !windows

package fileopen

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// 仅在非 Windows 平台运行：Windows 创建符号链接需要权限或开发者模式，
// 末级符号链接的拒绝行为在 Windows 上由单独的测试覆盖。
func TestReadNoFollowRejectsFinalSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o644); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}
	f, err := ReadNoFollow(link)
	if err == nil {
		f.Close()
		t.Fatalf("ReadNoFollow(%q) succeeded, want error for final symlink", link)
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("ReadNoFollow(%q) err = %v, want ELOOP", link, err)
	}
}
