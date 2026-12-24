//go:build windows

package backup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestVolumeGUIDValidation unit-checks the volume extraction used for
// the same-volume verdict: only a well-formed \\?\volume{guid} prefix
// is accepted; drive letters, UNC paths, malformed GUIDs and anything
// else must yield "" so callers fail closed on unknown volumes.
func TestVolumeGUIDValidation(t *testing.T) {
	got := volumeGUID(`\\?\volume{01234567-89ab-cdef-0123-456789abcdef}\data\backup`)
	if got != `\\?\volume{01234567-89ab-cdef-0123-456789abcdef}` {
		t.Fatalf("volume extraction wrong: %q", got)
	}
	if v := volumeGUID(`\\?\volume{01234567-89ab-cdef-0123-456789abcdef}`); v == "" {
		t.Fatalf("bare volume must still yield the volume")
	}
	for _, bad := range []string{
		`c:\data\backup`,
		`\\server\share\backup`,
		`\\?\unc\server\share\backup`,
		`\\?\volume{not-a-guid}\data`,
		`\\?\volume{01234567-89ab-cdef-0123-456789abcdef`,
		`\\?\volume\data`,
		`data\backup`,
	} {
		if v := volumeGUID(bad); v != "" {
			t.Fatalf("non-GUID volume form %q must be rejected, got %q", bad, v)
		}
	}
}

// TestRestoreIsolationCaseAliases pins path-identity isolation on
// Windows: a target written with different case is the same live
// directory, and a not-yet-created tail inside a source must be refused
// too — neither may be judged by naive string comparison.
func TestRestoreIsolationCaseAliases(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	for _, target := range []string{
		strings.ToUpper(f.dataDir),
		strings.ToLower(f.project),
		filepath.Join(f.project, "Nested", "Restore"),
		filepath.Join(strings.ToLower(f.dataDir), "alias"),
	} {
		if _, err := Restore(f.dest, m.ID, target, RestoreOptions{Overwrite: true}); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Fatalf("restore into %s must refuse overlap, got %v", target, err)
		}
	}
	// A sibling directory with unusual case spelling is a different
	// directory and must stay allowed.
	if _, err := Restore(f.dest, m.ID, filepath.Join(strings.ToUpper(f.root), "RESTORED"), RestoreOptions{}); err != nil {
		t.Fatalf("isolated restore with case-variant path must succeed: %v", err)
	}
}

// TestRenameReplaceReadOnlyTarget pins the acceptance point for
// corrupted read-only objects: the replacement is atomic, the fresh
// verified copy wins, and a failed replacement keeps the complete
// read-only original in place — the old file is never deleted first.
func TestRenameReplaceReadOnlyTarget(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "obj")
	write(t, dst, []byte("old-bytes"), 0o444)
	tmp := filepath.Join(dir, "tmp-obj")
	write(t, tmp, []byte("new-bytes"), 0o444)

	if err := renameReplace(tmp, dst); err != nil {
		t.Fatalf("read-only replacement failed: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "new-bytes" {
		t.Fatalf("replacement did not land: %v %q", err, got)
	}
	info, err := os.Stat(dst)
	if err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("replacement must carry the new object mode: %v %v", info, err)
	}

	// A failed replacement (missing source) must leave the intact
	// read-only original untouched.
	if err := renameReplace(filepath.Join(dir, "missing"), dst); err == nil {
		t.Fatalf("replacement without source must fail")
	}
	got, err = os.ReadFile(dst)
	if err != nil || string(got) != "new-bytes" {
		t.Fatalf("failed replacement damaged the original: %v %q", err, got)
	}
}

// TestRenameReplaceKeepsHardlinkSiblings pins the rule that replacing a
// file must not change attributes or content of other links to the
// replaced file: only the replaced name gets the new object.
func TestRenameReplaceKeepsHardlinkSiblings(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "link-a")
	b := filepath.Join(dir, "link-b")
	write(t, a, []byte("shared-bytes"), 0o444)
	if err := os.Link(a, b); err != nil {
		t.Fatalf("hard link unavailable: %v", err)
	}
	tmp := filepath.Join(dir, "tmp")
	write(t, tmp, []byte("fresh-bytes"), 0o444)
	if err := renameReplace(tmp, a); err != nil {
		t.Fatalf("replace failed: %v", err)
	}
	gotA, _ := os.ReadFile(a)
	gotB, err := os.ReadFile(b)
	if err != nil || string(gotB) != "shared-bytes" {
		t.Fatalf("sibling hard link must keep the old content: %v %q", err, gotB)
	}
	if string(gotA) != "fresh-bytes" {
		t.Fatalf("replaced name must carry the new content: %q", gotA)
	}
	infoB, err := os.Stat(b)
	if err != nil || infoB.Mode().Perm() != 0o444 {
		t.Fatalf("sibling hard link attributes must be untouched: %v %v", infoB, err)
	}
}

// TestRestoreOverwritesReadOnlyFile pins overwrite restore on Windows:
// a stale read-only file in the target is rewritten from the verified
// object without deleting it first.
func TestRestoreOverwritesReadOnlyFile(t *testing.T) {
	f := newFixture(t)
	m := f.run()
	target := filepath.Join(f.root, "target")
	f.restore(m.ID, target)

	stale := filepath.Join(target, "data", "events", "e1.json")
	if err := os.Chmod(stale, 0o666); err != nil {
		t.Fatal(err)
	}
	write(t, stale, []byte("stale"), 0o444)

	if _, err := Restore(f.dest, m.ID, target, RestoreOptions{Overwrite: true}); err != nil {
		t.Fatalf("overwrite restore over read-only file failed: %v", err)
	}
	got, err := os.ReadFile(stale)
	if err != nil || string(got) != "{\"id\":\"e1\"}\n" {
		t.Fatalf("read-only file not rewritten from the object: %v %q", err, got)
	}
}

// TestCorruptReadOnlyObjectRepairedFromSource reruns a backup whose
// stored object is corrupt and read-only; the repair must replace it
// atomically instead of failing on the read-only destination file.
func TestCorruptReadOnlyObjectRepairedFromSource(t *testing.T) {
	f := newFixture(t)
	f.run()
	m, _, err := LatestManifest(f.dest)
	if err != nil {
		t.Fatal(err)
	}
	victim := objectPath(f.dest, m.Entries[0].Digest)
	if err := os.Chmod(victim, 0o666); err != nil {
		t.Fatal(err)
	}
	// write() sets the read-only attribute after writing, which a plain
	// os.WriteFile would not do on an existing file.
	write(t, victim, []byte("garbage"), 0o444)
	if info, err := os.Stat(victim); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("victim must exist and be read-only: %v %v", info, err)
	}
	if bad, err := (Store{Root: f.dest}).Verify(); err != nil || len(bad) != 1 {
		t.Fatalf("verify must report the corruption: %v %v", bad, err)
	}
	f.run()
	if bad, err := (Store{Root: f.dest}).Verify(); err != nil || len(bad) != 0 {
		t.Fatalf("rerun did not repair the read-only object: %v %v", bad, err)
	}
	target := filepath.Join(f.root, "restored")
	f.restore("latest", target)
}
