package node

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// must fails the test on the first unexpected error: fixtures never
// silently skip a failed creation step.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// writableAtCleanup restores owner write on every directory under dir, so
// t.TempDir cleanup can remove read-only fixtures left by protection tests.
func writableAtCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			f, ferr := os.Open(path)
			if ferr != nil {
				return nil
			}
			fi, serr := f.Stat()
			if serr == nil {
				_ = f.Chmod(fi.Mode() | 0o200)
			}
			f.Close()
			return nil
		})
	})
}

// buildModule lays down one real read-only module version directory: the
// module directory is 0500, its files 0400, and nested source content sits
// several directories deep — src/pkg/file.go and a literal @ path — as a
// real Go module cache holds. withGoMod=false models an old cached module
// that predates go.mod files; its nested content still must be accepted.
func buildModule(t *testing.T, dir string, withGoMod bool) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o700))
	if withGoMod {
		must(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o400))
	}
	must(t, os.WriteFile(filepath.Join(dir, "LICENSE"), []byte("MIT"), 0o400))
	must(t, os.WriteFile(filepath.Join(dir, "src", "pkg", "file.go"), []byte("package pkg\n"), 0o400))
	must(t, os.MkdirAll(filepath.Join(dir, "testdata", "@fixture"), 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "testdata", "@fixture", "x"), []byte("fix\n"), 0o400))
	if withGoMod {
		// A go.mod inside module content is ordinary content, never
		// evidence of a module root.
		must(t, os.WriteFile(filepath.Join(dir, "src", "pkg", "go.mod"), []byte("module nested\n"), 0o400))
	}
	must(t, os.Chmod(dir, 0o500))
}

// buildCache lays down the shape a Go toolchain leaves in a module cache:
// representative module version directories under real path branches —
// intermediate non-version directories 0555, module directories 0500,
// files 0400 — including a prerelease +incompatible version, an
// escaped-uppercase path, and one old module without go.mod, while at
// least one other module root still holds go.mod.
func buildCache(t *testing.T, cache string) {
	t.Helper()
	add := func(rel string, withGoMod bool) {
		buildModule(t, filepath.Join(cache, filepath.FromSlash(rel)), withGoMod)
	}
	add("golang.org/x/tools@v0.1.2", true)
	add("github.com/foo/bar@v1.2.3-rc.1+incompatible", true)
	add("example.com/!upper@v0.5.0", true)
	add("example.com/old@v0.0.1", false) // predates go.mod files
	add("example.com/m5@v1.5.0", true)
	// Real caches keep the intermediate branches read-only too.
	must(t, os.Chmod(filepath.Join(cache, "golang.org", "x"), 0o0555))
	must(t, os.Chmod(filepath.Join(cache, "golang.org"), 0o0555))
	must(t, os.Chmod(cache, 0o0555))
}

// buildProdModule lays down one module version directory in the exact shape
// a real Go toolchain leaves: the module root is 0500, its source
// directories 0500, its files 0400, and one file is an executable 0511,
// like a cached binary payload.
func buildProdModule(t *testing.T, dir string, withGoMod bool) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Join(dir, "src", "pkg"), 0o700))
	if withGoMod {
		must(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n"), 0o400))
	}
	must(t, os.WriteFile(filepath.Join(dir, "LICENSE"), []byte("MIT"), 0o400))
	must(t, os.WriteFile(filepath.Join(dir, "src", "pkg", "file.go"), []byte("package pkg\n"), 0o400))
	must(t, os.WriteFile(filepath.Join(dir, "src", "pkg", "tool.sh"), []byte("#!/bin/sh\n"), 0o511))
	if withGoMod {
		must(t, os.WriteFile(filepath.Join(dir, "src", "pkg", "go.mod"), []byte("module nested\n"), 0o400))
	}
	must(t, os.Chmod(dir, 0o500))
	must(t, os.Chmod(filepath.Join(dir, "src"), 0o500))
	must(t, os.Chmod(filepath.Join(dir, "src", "pkg"), 0o500))
}

// buildProdCache lays down a module cache in the exact shape the Go
// toolchain leaves in a real cache root: the cache directory itself and
// every module path prefix directory are writable 0700 — the toolchain
// keeps writing new modules into the same cache — while each module
// version root is read-only 0500 and its content is 0500/0400/0511. The
// read-only restriction is on @vX.Y.Z module roots only, never on the
// cache root or the path prefixes above them.
func buildProdCache(t *testing.T, cache string) {
	t.Helper()
	add := func(rel string, withGoMod bool) {
		buildProdModule(t, filepath.Join(cache, filepath.FromSlash(rel)), withGoMod)
	}
	add("golang.org/x/tools@v0.1.2", true)
	add("github.com/foo/bar@v1.2.3-rc.1+incompatible", true)
	must(t, os.Chmod(cache, 0o0700))
	must(t, os.Chmod(filepath.Join(cache, "golang.org"), 0o0700))
	must(t, os.Chmod(filepath.Join(cache, "golang.org", "x"), 0o0700))
	must(t, os.Chmod(filepath.Join(cache, "github.com"), 0o0700))
	must(t, os.Chmod(filepath.Join(cache, "github.com", "foo"), 0o0700))
}

// residueClaim builds the lockless residue an interrupted reclamation
// leaves: an expired 48-hex claim directory holding only
// tmp/<members>/{go-mod,gomodcache} read-only module caches, no spool.lock.
func residueClaim(t *testing.T) (runtime, dir string, c Config) {
	t.Helper()
	runtime = t.TempDir()
	dir = filepath.Join(runtime, strings.Repeat("cd", 24))
	tmp := filepath.Join(dir, "tmp")
	buildCache(t, filepath.Join(tmp, "review", "go-mod"))
	buildCache(t, filepath.Join(tmp, "review", "gomodcache"))
	buildCache(t, filepath.Join(tmp, "console", "go-mod"))
	buildCache(t, filepath.Join(tmp, "lead", "go-mod"))
	writableAtCleanup(t, dir)
	ageDir(t, dir, 2*time.Hour)
	return runtime, dir, Config{Runtime: runtime}
}

// modeSnapshot records the mode of every entry under dir, so a test can
// prove an untouched subtree stayed exactly as it was.
func modeSnapshot(t *testing.T, dir string) map[string]fs.FileMode {
	t.Helper()
	out := map[string]fs.FileMode{}
	must(t, filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		out[rel] = fi.Mode()
		return nil
	}))
	return out
}

func assertModesUnchanged(t *testing.T, dir string, want map[string]fs.FileMode) {
	t.Helper()
	got := modeSnapshot(t, dir)
	if len(got) != len(want) {
		t.Fatalf("subtree changed: %d entries, want %d", len(got), len(want))
	}
	for rel, mode := range want {
		if got[rel] != mode {
			t.Fatalf("%s mode changed to %v, want %v", rel, got[rel], mode)
		}
	}
}

// TestSweepReclaimsReadOnlyClaimTree: a dead claim whose Go module cache
// holds read-only directories is fully reclaimed — the read-only
// subdirectories must not block removal, and the spool lock goes last.
func TestSweepReclaimsReadOnlyClaimTree(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("ab", 24), 2*time.Hour)
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	ageDir(t, dir, 2*time.Hour)

	notes := runSweep(t, runtime)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("read-only claim tree survived the sweep: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepReclaimsLocklessReadOnlyResidue: the residue an interrupted
// reclamation leaves — an expired claim directory with no spool.lock whose
// whole tree is only tmp/<members>/{go-mod,gomodcache} read-only module
// caches of the current user — is reclaimed by the same periodic sweep.
func TestSweepReclaimsLocklessReadOnlyResidue(t *testing.T) {
	_, dir, c := residueClaim(t)

	notes := runSweep(t, c.Runtime)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("lockless read-only residue survived the sweep: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepReclaimsChecksMemberCache: a member named @checks — the built-in
// check scratch id the team host mints — is a legal member of the residue
// shape and its cache is reclaimed like any other member's.
func TestSweepReclaimsChecksMemberCache(t *testing.T) {
	runtime := t.TempDir()
	dir := filepath.Join(runtime, strings.Repeat("cd", 24))
	buildCache(t, filepath.Join(dir, "tmp", "@checks", "go-mod"))
	writableAtCleanup(t, dir)
	ageDir(t, dir, 2*time.Hour)

	notes := runSweep(t, runtime)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("@checks member cache survived the sweep: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepKeepsForeignResidue: a lockless directory that is not exactly
// pure read-only module cache residue keeps everything untouched — no
// partial removal, no invented spool lock, no note — and a linked outside
// file keeps its content, its mode and exactly its own number of names.
func TestSweepKeepsForeignResidue(t *testing.T) {
	build := func(t *testing.T, mutate func(t *testing.T, dir, runtime string)) string {
		t.Helper()
		runtime, dir, _ := residueClaim(t)
		if mutate != nil {
			mutate(t, dir, runtime)
		}
		ageDir(t, dir, 2*time.Hour)
		return runtime
	}
	external := func(t *testing.T, runtime string) string {
		t.Helper()
		path := filepath.Join(runtime, "external.txt")
		must(t, os.WriteFile(path, []byte("shared"), 0o600))
		return path
	}
	cases := []struct {
		name     string
		hardlink bool // the case links an outside file into the claim
		symlink  bool // the case symlinks an outside file into the claim
		mutate   func(t *testing.T, dir, runtime string)
	}{
		{"file outside any module", false, false, func(t *testing.T, dir, _ string) {
			must(t, os.Chmod(filepath.Join(dir, "tmp", "console", "go-mod"), 0o755))
			must(t, os.WriteFile(filepath.Join(dir, "tmp", "console", "go-mod", "stray.txt"), []byte("x"), 0o400))
			must(t, os.Chmod(filepath.Join(dir, "tmp", "console", "go-mod"), 0o555))
		}},
		{"non-version branch ending in a file", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			d := filepath.Join(cache, "docs")
			must(t, os.MkdirAll(d, 0o700))
			must(t, os.WriteFile(filepath.Join(d, "readme"), []byte("x"), 0o400))
			must(t, os.Chmod(cache, 0o555))
		}},
		{"empty path", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			must(t, os.MkdirAll(filepath.Join(cache, "empty"), 0o700))
			must(t, os.Chmod(cache, 0o555))
		}},
		{"writable pseudo module", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			fake := filepath.Join(cache, "evil@v9.9.9")
			must(t, os.MkdirAll(fake, 0o755))
			must(t, os.WriteFile(filepath.Join(fake, "go.mod"), []byte("module evil\n"), 0o600))
			must(t, os.Chmod(cache, 0o555))
		}},
		{"short version only major", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			must(t, os.MkdirAll(filepath.Join(cache, "example.com"), 0o755))
			d := filepath.Join(cache, "example.com", "short@v1")
			must(t, os.MkdirAll(d, 0o700))
			must(t, os.WriteFile(filepath.Join(d, "go.mod"), []byte("module short\n"), 0o400))
			must(t, os.Chmod(d, 0o500))
			must(t, os.Chmod(cache, 0o555))
		}},
		{"short version major.minor", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			must(t, os.MkdirAll(filepath.Join(cache, "example.com"), 0o755))
			d := filepath.Join(cache, "example.com", "half@v1.2")
			must(t, os.MkdirAll(d, 0o700))
			must(t, os.WriteFile(filepath.Join(d, "go.mod"), []byte("module half\n"), 0o400))
			must(t, os.Chmod(d, 0o500))
			must(t, os.Chmod(cache, 0o555))
		}},
		{"no go.mod evidence in a cache", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			must(t, filepath.WalkDir(cache, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.Name() != "go.mod" {
					return err
				}
				parent := filepath.Dir(path)
				must(t, os.Chmod(parent, 0o700))
				must(t, os.Remove(path))
				must(t, os.Chmod(parent, 0o500))
				return fs.SkipDir
			}))
		}},
		{"nested go.mod only is no evidence", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			// Every module root loses its go.mod; the nested src/pkg/go.mod
			// copies must not rescue the cache.
			must(t, filepath.WalkDir(cache, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				fi, ierr := d.Info()
				if ierr != nil || !fi.Mode().IsRegular() || d.Name() != "go.mod" {
					return nil
				}
				if strings.HasSuffix(filepath.ToSlash(path), "/src/pkg/go.mod") {
					return nil
				}
				parent := filepath.Dir(path)
				must(t, os.Chmod(parent, 0o700))
				must(t, os.Remove(path))
				must(t, os.Chmod(parent, 0o500))
				return nil
			}))
		}},
		// A directory in a module path prefix carries an @ that is neither a
		// legal read-only module version root nor ordinary prefix text: the
		// directory pretends to be a path branch while actually smuggling a
		// nested module tree under a name a real toolchain never writes.
		{"invalid @ name in the path prefix", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			weird := filepath.Join(cache, "foo@bar")
			must(t, os.MkdirAll(weird, 0o700))
			buildModule(t, filepath.Join(weird, "example.com/nested@v1.0.0"), true)
			must(t, os.Chmod(cache, 0o555))
		}},
		// A writable @v1.2.3 directory must never be mistaken for an ordinary
		// path branch, even when its content looks like a perfectly shaped
		// read-only module: a real module version root is always read-only,
		// so a writable one is foreign state wearing a module's name.
		{"writable @v1.2.3 prefix impersonation", false, false, func(t *testing.T, dir, _ string) {
			cache := filepath.Join(dir, "tmp", "console", "go-mod")
			must(t, os.Chmod(cache, 0o755))
			fake := filepath.Join(cache, "example.com", "pkg@v1.2.3")
			must(t, os.MkdirAll(fake, 0o755))
			buildModule(t, filepath.Join(fake, "example.com/inside@v2.0.0"), true)
			must(t, os.Chmod(cache, 0o555))
		}},
		{"symlink inside a module", false, true, func(t *testing.T, dir, runtime string) {
			ext := external(t, runtime)
			mod := filepath.Join(dir, "tmp", "review", "go-mod", "golang.org", "x", "tools@v0.1.2")
			must(t, os.Chmod(mod, 0o700))
			must(t, storageTestLink(t, ext, filepath.Join(mod, "link")))
			must(t, os.Chmod(mod, 0o500))
		}},
		{"hardlink to a file outside the claim", true, false, func(t *testing.T, dir, runtime string) {
			ext := external(t, runtime)
			mod := filepath.Join(dir, "tmp", "lead", "go-mod", "example.com", "m5@v1.5.0")
			must(t, os.Chmod(mod, 0o700))
			must(t, os.Link(ext, filepath.Join(mod, "EXTRA")))
			must(t, os.Chmod(mod, 0o500))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runtime := build(t, tc.mutate)
			dir := filepath.Join(runtime, strings.Repeat("cd", 24))
			intact := modeSnapshot(t, filepath.Join(dir, "tmp", "console", "go-mod"))

			notes := runSweep(t, runtime)

			if _, err := os.Lstat(dir); err != nil {
				t.Fatalf("foreign residue was removed: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "spool.lock")); !os.IsNotExist(err) {
				t.Fatalf("a spool lock was invented for foreign residue: %v", err)
			}
			assertModesUnchanged(t, filepath.Join(dir, "tmp", "console", "go-mod"), intact)
			ext := filepath.Join(runtime, "external.txt")
			if !tc.hardlink && !tc.symlink {
				if _, err := os.Lstat(ext); !os.IsNotExist(err) {
					t.Fatalf("an outside file exists in a non-link case: %v", err)
				}
				if n := failNotes(notes); len(n) > 0 {
					t.Fatalf("foreign residue must stay silent, got notes: %v", n)
				}
				return
			}
			fi, err := os.Lstat(ext)
			if err != nil {
				t.Fatalf("the outside file was touched by the sweep: %v", err)
			}
			data, rerr := os.ReadFile(ext)
			if rerr != nil || string(data) != "shared" {
				t.Fatalf("external link target content changed: %v", rerr)
			}
			if fi.Mode().Perm() != storagePrivateFileMode {
				t.Fatalf("external link target mode changed: %v", fi.Mode())
			}
			_, links, err := storageIdentity(ext, fi)
			must(t, err)
			want := 1
			if tc.hardlink {
				want = 2
			}
			if links != want {
				t.Fatalf("external file nlink=%d, want %d", links, want)
			}
			if n := failNotes(notes); len(n) > 0 {
				t.Fatalf("foreign residue must stay silent, got notes: %v", n)
			}
		})
	}
}

// TestSweepKeepsResidueMixedRoot: a lockless directory whose root holds
// anything besides tmp — a pending event file, or any other content — is
// foreign state, kept untouched with no invented spool lock and no note.
func TestSweepKeepsResidueMixedRoot(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, dir string)
	}{
		{"writable member name @any", func(t *testing.T, dir string) {
			buildCache(t, filepath.Join(dir, "tmp", "@any", "go-mod"))
		}},
		{"pending event at the root", func(t *testing.T, dir string) {
			must(t, os.WriteFile(filepath.Join(dir, "pending-1.json"), []byte("{}"), 0o600))
		}},
		{"other content at the root", func(t *testing.T, dir string) {
			must(t, os.WriteFile(filepath.Join(dir, "result.json"), []byte("{}"), 0o600))
		}},
		{"empty member directory", func(t *testing.T, dir string) {
			must(t, os.Mkdir(filepath.Join(dir, "tmp", "worker"), 0o700))
		}},
		{"member with no cache directory", func(t *testing.T, dir string) {
			must(t, os.MkdirAll(filepath.Join(dir, "tmp", "worker", "wt"), 0o700))
		}},
		{"extra directory beside tmp", func(t *testing.T, dir string) {
			must(t, os.MkdirAll(filepath.Join(dir, "wt"), 0o700))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, dir, c := residueClaim(t)
			tc.mutate(t, dir)
			ageDir(t, dir, 2*time.Hour)

			notes := runSweep(t, c.Runtime)

			if _, err := os.Lstat(dir); err != nil {
				t.Fatalf("mixed residue was removed: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, "spool.lock")); !os.IsNotExist(err) {
				t.Fatalf("a spool lock was invented for mixed residue: %v", err)
			}
			if n := failNotes(notes); len(n) > 0 {
				t.Fatalf("mixed residue must stay silent, got notes: %v", n)
			}
		})
	}
}

// TestSweepResidueFreshWaits: a lockless residue inside the grace bound is
// never touched, whatever its shape.
func TestSweepResidueFreshWaits(t *testing.T) {
	_, dir, c := residueClaim(t)
	now := time.Now()
	must(t, os.Chtimes(dir, now, now))

	notes := runSweep(t, c.Runtime)
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("fresh residue was removed: %v", err)
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepKeepsHeldLock: a held spool lock — a live team's life sign —
// blocks the cleanup entirely, with no pending events involved.
func TestSweepKeepsHeldLock(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("9f", 24), 2*time.Hour)
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	ageDir(t, dir, 2*time.Hour)
	held, err := Lock(filepath.Join(dir, "spool.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	mod := filepath.Join(dir, "tmp", "lead", "go-mod", "golang.org", "x", "tools@v0.1.2")
	intact := modeSnapshot(t, mod)

	notes := runSweep(t, runtime)

	if _, serr := os.Lstat(dir); serr != nil {
		t.Fatalf("claim with a held lock was reclaimed: %v", serr)
	}
	if _, serr := os.Lstat(filepath.Join(dir, "spool.lock")); serr != nil {
		t.Fatalf("spool lock vanished: %v", serr)
	}
	assertModesUnchanged(t, mod, intact)
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepKeepsPendingEvents: unarchived pending events keep the claim
// directory for the drain even though the spool lock is free. The heavy
// execution-only scratch around them — including read-only module caches
// this user owns — is released immediately, under the claim's own spool
// lock.
func TestSweepKeepsPendingEvents(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("7c", 24), 2*time.Hour)
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	must(t, os.WriteFile(filepath.Join(dir, "pending-1.json"), []byte("{}"), 0o600))
	ageDir(t, dir, 2*time.Hour)

	notes := runSweep(t, runtime)

	if _, serr := os.Lstat(dir); serr != nil {
		t.Fatalf("claim with pending events was reclaimed: %v", serr)
	}
	if _, serr := os.Lstat(filepath.Join(dir, "spool.lock")); serr != nil {
		t.Fatalf("spool lock vanished: %v", serr)
	}
	if _, serr := os.Lstat(filepath.Join(dir, "pending-1.json")); serr != nil {
		t.Fatalf("pending event vanished: %v", serr)
	}
	if _, serr := os.Lstat(filepath.Join(dir, "tmp")); !os.IsNotExist(serr) {
		t.Fatalf("heavy execution scratch must be released with pending present: %v", serr)
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepResidueRetriesAfterInterruption: a confirmed residue whose
// earlier reclamation was interrupted mid-way — the invented spool lock is
// still there, one cache is already gone — is reclaimed by a later sweep
// through the normal mechanism.
func TestSweepResidueRetriesAfterInterruption(t *testing.T) {
	_, dir, c := residueClaim(t)
	f, err := os.OpenFile(filepath.Join(dir, "spool.lock"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	lead := filepath.Join(dir, "tmp", "lead")
	must(t, filepath.WalkDir(lead, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return os.Chmod(path, 0o700)
	}))
	must(t, os.RemoveAll(lead))
	ageDir(t, dir, 2*time.Hour)

	notes := runSweep(t, c.Runtime)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("interrupted residue was not retried: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// TestSweepKeepsSpoolOnFailure: when one child removal fails, the sweep
// keeps the claim's own spool lock — the very file it opened for the
// reclamation — so nothing is lost and a later sweep retries through the
// normal mechanism. A plain RemoveAll over the claim directory would have
// deleted the lock before hitting the read-only caches.
func TestSweepKeepsSpoolOnFailure(t *testing.T) {
	runtime := t.TempDir()
	dir := oldClaim(t, runtime, strings.Repeat("bf", 24), 2*time.Hour)
	buildCache(t, filepath.Join(dir, "tmp", "lead", "go-mod"))
	writableAtCleanup(t, dir)
	ageDir(t, dir, 2*time.Hour)
	spool := filepath.Join(dir, "spool.lock")
	before, err := os.Stat(spool)
	if err != nil {
		t.Fatal(err)
	}
	beforeID, _, err := storageIdentity(spool, before)
	must(t, err)

	remove := func(p string) error {
		if strings.HasSuffix(p, "wt") {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.EPERM}
		}
		return os.RemoveAll(p)
	}
	var notes []string
	sweepRuntimeWith(Config{Runtime: runtime}, time.Now(), func(msg string) { notes = append(notes, msg) }, remove)

	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("claim was removed despite the injected failure: %v (notes: %v)", err, notes)
	}
	after, err := os.Stat(spool)
	if err != nil {
		t.Fatalf("the spool lock was dropped by the failed reclamation: %v (notes: %v)", err, notes)
	}
	afterID, _, err := storageIdentity(spool, after)
	must(t, err)
	if beforeID == "" || afterID != beforeID {
		t.Fatal("the spool lock was recreated instead of preserved")
	}
	claim := filepath.Base(dir)
	found := false
	for _, n := range notes {
		if strings.Contains(n, claim) {
			t.Fatalf("note discloses the claim: %s", n)
		}
		if strings.Contains(n, "claim#") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no redacted failure note reported: %v", notes)
	}

	notes = runSweepAt(t, Config{Runtime: runtime}, time.Now().Add(2*time.Hour))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("failed reclamation was not retried: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes on retry: %v", n)
	}
}

// TestSweepResidueFailureRetriesViaSpool: a confirmed lockless residue
// whose reclamation hits one injected removal failure first invents its
// own spool lock — so the next sweep takes the normal mechanism — and is
// fully reclaimed once the failure is gone. The injected remover lives
// only in the call: no shared variable is touched.
func TestSweepResidueFailureRetriesViaSpool(t *testing.T) {
	_, dir, c := residueClaim(t)
	spool := filepath.Join(dir, "spool.lock")

	remove := func(p string) error {
		if strings.HasSuffix(p, "tmp") {
			return &os.PathError{Op: "remove", Path: p, Err: syscall.EPERM}
		}
		return os.RemoveAll(p)
	}
	notes := runSweepWith(t, c, time.Now(), remove)

	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("residue was removed despite the injected failure: %v (notes: %v)", err, notes)
	}
	if _, err := os.Lstat(spool); err != nil {
		t.Fatalf("the confirmed residue did not invent its spool lock: %v (notes: %v)", err, notes)
	}

	notes = runSweepAt(t, c, time.Now().Add(2*time.Hour))
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("residue was not reclaimed on retry: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes on retry: %v", n)
	}
}

// TestSweepResidueLockRaceKeepsLock: a residue whose spool lock was just
// created but is held by another reclaimer is left with its lock in place
// — the sweep never deletes a lock file another process may hold.
func TestSweepResidueLockRaceKeepsLock(t *testing.T) {
	_, dir, c := residueClaim(t)
	spool := filepath.Join(dir, "spool.lock")
	// Simulate the concurrent reclaimer: it created the lock and holds it.
	other, err := openSlotFile(spool, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := trySlotLock(other); err != nil {
		t.Fatal(err)
	}

	notes := runSweep(t, c.Runtime)

	if _, err := os.Lstat(spool); err != nil {
		t.Fatalf("the held spool lock was deleted by the sweep: %v (notes: %v)", err, notes)
	}
	if _, err := os.Lstat(dir); err != nil {
		t.Fatalf("residue under a held lock was reclaimed: %v (notes: %v)", err, notes)
	}
	other.Close()
}

// TestSweepReclaimsProductionShapeCache: a cache shaped exactly like a
// real Go toolchain cache — a writable 0700 cache root and writable 0700
// module path prefixes, with the read-only restriction on @vX.Y.Z module
// roots (0500), their source directories (0500), files (0400) and one
// executable (0511) — is reclaimed. Requiring the cache root itself to be
// read-only would reject the caches the product actually runs against.
func TestSweepReclaimsProductionShapeCache(t *testing.T) {
	_, dir, c := residueClaim(t)
	// Replace the compat-shaped lead cache with the production shape: a
	// writable 0700 cache root and writable 0700 path prefixes.
	lead := filepath.Join(dir, "tmp", "lead")
	must(t, filepath.WalkDir(lead, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		return os.Chmod(path, 0o700)
	}))
	must(t, os.RemoveAll(lead))
	buildProdCache(t, filepath.Join(lead, "go-mod"))
	ageDir(t, dir, 2*time.Hour)

	notes := runSweep(t, c.Runtime)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("production-shaped cache survived the sweep: %v (notes: %v)", err, failNotes(notes))
	}
	if n := failNotes(notes); len(n) > 0 {
		t.Fatalf("unexpected failure notes: %v", n)
	}
}

// runSweep runs one sweep over runtime with the default grace and returns
// the collected notes.
func runSweep(t *testing.T, runtime string) []string {
	t.Helper()
	return runSweepAt(t, Config{Runtime: runtime}, time.Now())
}

// runSweepAt runs one sweep with an injectable clock, so tests can pass a
// grace bound deterministically.
func runSweepAt(t *testing.T, c Config, now time.Time) []string {
	t.Helper()
	var notes []string
	sweepRuntime(c, now, func(msg string) { notes = append(notes, msg) })
	return notes
}

// runSweepWith runs one sweep with an injectable clock and an injectable
// tree remover, so a failure path is exercised without touching any
// shared variable.
func runSweepWith(t *testing.T, c Config, now time.Time, remove func(string) error) []string {
	t.Helper()
	if remove == nil {
		t.Fatal("runSweepWith needs an injected remover")
	}
	var notes []string
	sweepRuntimeWith(c, now, func(msg string) { notes = append(notes, msg) }, remove)
	return notes
}
