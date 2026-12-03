package review

import (
	"bytes"
	"io/fs"
	"os"
	"path"
	"testing"
)

func TestEmbeddedProtocolParity(t *testing.T) {
	const embedded = "embedded/" + SkillDir
	source := os.DirFS("../../../../skills/" + SkillDir)
	seen := make(map[string]bool)
	err := fs.WalkDir(source, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		seen[name] = true
		original, err := fs.ReadFile(source, name)
		if err != nil {
			return err
		}
		copy, err := packagedSkills.ReadFile(path.Join(embedded, name))
		if err != nil || !bytes.Equal(original, copy) {
			t.Errorf("%s differs from the embedded reviewer protocol: %v; run scripts/sync-embedded-protocols.sh", name, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	err = fs.WalkDir(packagedSkills, embedded, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && !seen[name[len(embedded)+1:]] {
			t.Errorf("%s has no source file; run scripts/sync-embedded-protocols.sh", name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
