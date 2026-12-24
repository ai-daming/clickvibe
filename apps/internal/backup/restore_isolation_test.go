package backup

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// makeDirLink creates link as a directory link pointing at targetDir:
// a junction via cmd on Windows, a symlink elsewhere. It fails the test
// instead of skipping, and both paths stay strictly inside the test's
// temporary root.
func makeDirLink(t *testing.T, link, targetDir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		cmd := exec.Command("cmd", "/d", "/c", "mklink", "/J", link, targetDir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mklink /J %s -> %s: %v\n%s", link, targetDir, err, out)
		}
		return
	}
	if err := os.Symlink(targetDir, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, targetDir, err)
	}
}

// A restore target must not smuggle a subdirectory into a live source
// path via a directory link: with Overwrite the restore would follow
// the link and rewrite the installation the manifest was taken from.
// The restore must refuse up front, leave the source intact, and write
// nothing into the target — not even earlier entries like
// config/server.json.
func TestRestoreRefusesTargetLinkIntoSource(t *testing.T) {
	f := newFixture(t)
	f.run()

	updated := []byte(`{"id":"e1","x":2}` + "\n")
	write(t, filepath.Join(f.dataDir, "events", "e1.json"), updated, 0o644)

	target := filepath.Join(f.root, "restored")
	if err := os.MkdirAll(filepath.Join(target, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeDirLink(t, filepath.Join(target, "data", "events"), filepath.Join(f.dataDir, "events"))

	if _, err := Restore(f.dest, "latest", target, RestoreOptions{Overwrite: true}); err == nil {
		t.Fatalf("restore must refuse a target whose data/events links into the live source")
	}

	got, err := os.ReadFile(filepath.Join(f.dataDir, "events", "e1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(updated) {
		t.Fatalf("source e1.json was clobbered through the target link: %q", got)
	}
	if _, err := os.Stat(filepath.Join(target, "config", "server.json")); !os.IsNotExist(err) {
		t.Fatalf("config/server.json must not reach the refused target: %v", err)
	}
}

// A manifest entry whose Path escapes the restore root must be rejected
// before any target file is created, even though the manifest itself
// passes LoadManifest. On Unix a backslash is legal inside a file name,
// so `..\escape` restores successfully there; on Windows it is a parent
// traversal and is refused like ../escape and /absolute.
func TestRestoreRejectsEscapingManifestPath(t *testing.T) {
	type escapeCase struct {
		name   string
		path   string
		refuse bool
	}
	cases := []escapeCase{
		{name: "parent traversal", path: "../escape", refuse: true},
		{name: "absolute", path: "/absolute", refuse: true},
		{name: "drive absolute", path: "C:/foreign", refuse: true},
		{name: "backslash", path: `..\escape`, refuse: runtime.GOOS == "windows"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			m := f.run()

			tampered := *m
			tampered.Entries = append([]Entry(nil), m.Entries...)
			tampered.Entries[len(tampered.Entries)-1].Path = tc.path
			b, err := json.Marshal(&tampered)
			if err != nil {
				t.Fatal(err)
			}
			badPath := filepath.Join(f.root, "tampered", "manifest-bad.json")
			if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, badPath, b, 0o644)

			// Only the Path is illegal; the manifest must still load.
			if _, err := LoadManifest(badPath); err != nil {
				t.Fatalf("tampered manifest must pass LoadManifest: %v", err)
			}

			target := filepath.Join(f.root, "restored")
			_, restoreErr := Restore(f.dest, badPath, target, RestoreOptions{Overwrite: true})
			escaped := filepath.Join(f.root, "escape")

			if tc.refuse {
				if restoreErr == nil {
					t.Fatalf("restore must refuse an entry path escaping the target root")
				}
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatalf("refused target must not be created: %v", err)
				}
				if _, err := os.Stat(escaped); !os.IsNotExist(err) {
					t.Fatalf("escaping path materialised at %s: %v", escaped, err)
				}
				if _, err := os.Stat(filepath.Join(target, "config", "server.json")); !os.IsNotExist(err) {
					t.Fatalf("earlier entries must not be written when a later path is rejected: %v", err)
				}
				return
			}

			if restoreErr != nil {
				t.Fatalf("restore of a legal backslash name must succeed: %v", restoreErr)
			}
			if _, err := os.Stat(filepath.Join(target, tc.path)); err != nil {
				t.Fatalf("legal name %q must be preserved inside the target: %v", tc.path, err)
			}
		})
	}
}

// A target under the backup destination itself is not isolated: restore
// must refuse it with ErrOverlap, even via a link into the destination,
// and must not create the overlapping directory. A restore into a
// genuinely isolated directory still succeeds.
func TestRestoreRefusesTargetInsideDestination(t *testing.T) {
	f := newFixture(t)
	f.run()

	nested := filepath.Join(f.dest, "nested")
	if _, err := Restore(f.dest, "latest", nested, RestoreOptions{Overwrite: true}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("want ErrOverlap for a target under the destination, got %v", err)
	}
	if _, err := os.Stat(nested); !os.IsNotExist(err) {
		t.Fatalf("refused target must not be created: %v", err)
	}

	alias := filepath.Join(f.root, "alias")
	makeDirLink(t, alias, f.dest)
	throughLink := filepath.Join(alias, "fresh")
	if _, err := Restore(f.dest, "latest", throughLink, RestoreOptions{Overwrite: true}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("want ErrOverlap for a target under the destination via link, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.dest, "fresh")); !os.IsNotExist(err) {
		t.Fatalf("fresh must not be created under the destination: %v", err)
	}

	target := filepath.Join(f.root, "restored")
	f.restore("latest", target)
}

// Overwrite restore must replace an existing stale file with the
// backup's current contents.
func TestRestoreOverwritesExistingFile(t *testing.T) {
	f := newFixture(t)
	f.run()

	source := filepath.Join(f.dataDir, "events", "e1.json")
	want, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(f.root, "restored")
	f.restore("latest", target)

	stale := []byte(`{"id":"e1","stale":true}` + "\n")
	write(t, filepath.Join(target, "data", "events", "e1.json"), stale, 0o644)

	if _, err := Restore(f.dest, "latest", target, RestoreOptions{Overwrite: true}); err != nil {
		t.Fatal(err)
	}

	got, err := os.ReadFile(filepath.Join(target, "data", "events", "e1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("stale target content not overwritten: got %q, want %q", got, want)
	}
}
