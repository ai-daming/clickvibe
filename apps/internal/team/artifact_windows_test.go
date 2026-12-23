//go:build windows

package team

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"

	"golang.org/x/sys/windows"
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

// testAuthPermissions records the DACL SDDL string of path for before/after
// comparison, verifying the file is a regular file owned by the current user
// with a non-empty DACL.
func testAuthPermissions(t *testing.T, path string) string {
	t.Helper()
	f, err := openReadNoFollow(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatal("expected auth.json to be a regular file")
	}
	if !tempwrite.SameUserFile(f) {
		t.Fatal("expected auth.json owned by the current user")
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetSecurityInfo DACL failed: %v", err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatalf("DACL retrieval failed: %v", err)
	}
	if acl == nil {
		t.Fatal("expected non-empty DACL on auth.json")
	}
	sddl := sd.String()
	if sddl == "" {
		t.Fatal("expected non-empty DACL SDDL string on auth.json")
	}
	return sddl
}
