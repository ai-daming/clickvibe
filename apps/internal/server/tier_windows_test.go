//go:build windows

package server

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWindowsTierDestination verifies the tier destination containment on
// Windows: a destination inside the server data directory — including one
// that differs only by letter case — is refused, while a parent of the
// root and a sibling that merely shares its name as a string prefix are
// outside it and accepted.
func TestWindowsTierDestination(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ServerData")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	s := &Server{root: root}
	t.Cleanup(func() { tierServers.Delete(cleanOf(s.root)) })

	for _, dest := range []string{
		root,
		filepath.Join(root, "issuearchive", "offload"),
		filepath.Join(base, "serverdata"),
		filepath.Join(base, "serverdata", "nested"),
	} {
		if err := s.TierSetDestination(dest); err == nil {
			t.Fatalf("TierSetDestination accepted in-root destination %s", dest)
		}
	}

	for _, dest := range []string{base, root + "-tier"} {
		if err := s.TierSetDestination(dest); err != nil {
			t.Fatalf("TierSetDestination rejected outside destination %s: %v", dest, err)
		}
		if got := s.tierDest; got != filepath.Clean(dest) {
			t.Errorf("tierDest = %s, want %s", got, filepath.Clean(dest))
		}
	}
}
