//go:build darwin

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVerifyReadGrants proves the acceptance command's explicit read grants
// (#1016): a tool installed under the personal home grants exactly its
// installation, authorized controlled-PATH directories under the home are
// granted read-only, and nothing outside the home and nothing home-wide is
// granted.
func TestVerifyReadGrants(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no personal home on this host: %v", err)
	}
	if got := verifyReadGrants("/usr/bin/make"); got != nil {
		t.Fatalf("tool and PATH outside home: grants = %v", got)
	}

	root, err := os.MkdirTemp(home, "cv-verify-grant-test-")
	if err != nil {
		t.Skipf("cannot create a sample directory under the real home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	bin := filepath.Join(root, "bin")
	cache := filepath.Join(root, "authorized-cache")
	for _, d := range []string{bin, cache} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(bin, "gradle")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got := verifyReadGrants(exe)
	// ToolHomeReadGrants: the executable's bin directory plus the
	// installation prefix — nothing else, not even an authorized cache
	// directory beside it (ambient directories are never granted).
	if len(got) != 2 || got[0] != bin || got[1] != root {
		t.Fatalf("grants = %v, want [%v %v]", got, bin, root)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, home+"\n") || strings.Contains(joined, exe) {
		t.Fatalf("grant is not bounded to installations and authorized dirs: %v", got)
	}
}

// TestVerifySandboxArgvCarriesReadGrants is the Darwin acceptance argv
// shape for platform verification: the workspace and the attempt scratch
// root stay writable and the grants arrive as explicit R parameters
// (#1016).
func TestVerifySandboxArgvCarriesReadGrants(t *testing.T) {
	work := t.TempDir()
	scratch := t.TempDir()
	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	boxed, err := verifySandboxArgv([]string{"/usr/bin/true"}, work, []string{scratch}, []string{cache})
	if err != nil {
		t.Skipf("filesystem isolation unavailable on this host: %v", err)
	}
	joined := strings.Join(boxed, "\n")
	if !strings.Contains(joined, scratch) {
		t.Fatalf("scratch root lost from the writable set:\n%s", joined)
	}
	if !strings.Contains(joined, "R0="+cache) {
		t.Fatalf("explicit read grant missing from the argv:\n%s", joined)
	}
}
