//go:build !windows

package team

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func mkFifo(path string) error {
	return syscall.Mkfifo(path, 0o644)
}

// testArtifactSpecial creates a non-regular file at path for rejection tests.
func testArtifactSpecial(path string) error {
	return mkFifo(path)
}

// testArtifactLink creates a symlink at link pointing at target and returns
// the artifact name under which the query must reject it.
func testArtifactLink(t *testing.T, target, link string) string {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return filepath.Base(link)
}
