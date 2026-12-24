//go:build windows

package posixrename

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestReplaceOpenDestination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "live.json")
	if err := os.WriteFile(dst, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// Hold the destination open with FILE_SHARE_DELETE, as any bounded
	// observer of a live fact file does.
	p, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	src := filepath.Join(dir, "next.json")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Replace(src, dst); err != nil {
		t.Fatalf("replace over an open destination: %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new" {
		t.Fatalf("replacement not live: %q %v", data, err)
	}
}

func TestReplaceDeniesDeleteFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "live.json")
	if err := os.WriteFile(dst, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// os.Open takes no FILE_SHARE_DELETE: an unrelated owner that denies
	// delete keeps its file, and the replacement must fail without
	// touching the original.
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	src := filepath.Join(dir, "next.json")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Replace(src, dst); err == nil {
		t.Fatal("a replacement over an owner that denies delete must fail")
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "old" {
		t.Fatalf("original must survive a failed replacement: %q %v", data, err)
	}
}

func TestReplaceIgnoreReadonly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "readonly.json")
	if err := os.WriteFile(dst, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dst, 0400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0600) })
	src := filepath.Join(dir, "next.json")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	// Without the archiver's allowance a read-only target is never
	// replaced; with it, the replacement lands and the flag stays set
	// on nothing: the replaced name no longer refers to the old inode.
	if err := Replace(src, dst); err == nil {
		t.Fatal("Replace must never overwrite a read-only destination")
	}
	if err := ReplaceIgnoreReadonly(src, dst); err != nil {
		t.Fatalf("archiver replace over read-only destination: %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new" {
		t.Fatalf("archiver replacement not live: %q %v", data, err)
	}
}

func TestReplaceMissingSourceErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := Replace(filepath.Join(dir, "absent"), filepath.Join(dir, "x"))
	if err == nil || !strings.Contains(err.Error(), "rename") {
		t.Fatalf("missing source must surface a rename failure: %v", err)
	}
}
