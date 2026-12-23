//go:build windows

package team

import (
	"os"
	"path/filepath"
	"testing"
)

// testArtifactSpecial creates a non-regular file at path for rejection tests.
func testArtifactSpecial(path string) error {
	return os.Mkdir(path, 0o700)
}

// testArtifactLink makes link reach the external target on Windows. A
// relative target is resolved against the link's own directory; an absolute
// target is used as-is. A directory target becomes a junction at link and the
// returned artifact name is the link itself; a file target becomes a junction
// to the target's directory and the returned name addresses the file through
// it.
func testArtifactLink(t *testing.T, target, link string) string {
	t.Helper()
	realTarget := target
	if !filepath.IsAbs(target) {
		realTarget = filepath.Join(filepath.Dir(link), target)
	}
	info, err := os.Stat(realTarget)
	if err != nil {
		t.Fatalf("stat junction target %s: %v", realTarget, err)
	}
	if info.IsDir() {
		makeJunction(t, link, realTarget)
		return filepath.Base(link)
	}
	makeJunction(t, link, filepath.Dir(realTarget))
	return filepath.Base(link) + "/" + filepath.Base(realTarget)
}
