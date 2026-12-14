package protocol

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"testing"
)

// TestEmbeddedProtocolParity keeps the packaged intake protocols identical to
// their sources. The daemon reads the Issue contract and the grill skill from
// these copies, so a stale one would make it judge Issues by an older contract
// while the documents describe the new one. A difference is fixed by running
// scripts/sync-embedded-protocols.sh, never by editing the embedded copy.
func TestEmbeddedProtocolParity(t *testing.T) {
	original, err := os.ReadFile("../../../../../docs/issue-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	packaged, err := packagedProtocols.ReadFile("embedded/issue-contract.md")
	if err != nil || !bytes.Equal(original, packaged) {
		t.Errorf("issue-contract.md differs from the embedded intake protocol: %v; run scripts/sync-embedded-protocols.sh", err)
	}

	const embedded = "embedded/clickvibe-grill"
	source := os.DirFS("../../../../../skills/clickvibe-grill")
	seen := make(map[string]bool)
	err = fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		seen[name] = true
		original, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}
		packaged, err := packagedProtocols.ReadFile(path.Join(embedded, name))
		if err != nil || !bytes.Equal(original, packaged) {
			t.Errorf("%s differs from the embedded grill protocol: %v; run scripts/sync-embedded-protocols.sh", name, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = fs.WalkDir(packagedProtocols, embedded, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !seen[name[len(embedded)+1:]] {
			t.Errorf("%s has no source file; run scripts/sync-embedded-protocols.sh", name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
