package execprep

// Locked npm restoration planner tests. Pure-decision tests run the
// planner against hand-built checkout fixtures. The real-npm tests use a
// controlled local HTTP registry (no live registry access) so the planner's
// restore contract, ignored-hook invariant, foreign-platform optional
// subset, source-unavailable failure and exact-candidate recovery are
// exercised end to end with bounded command contexts.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

const testIntegrity = "sha512-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="

func npmEntry(t *testing.T, worktree, dir string, argv ...string) ([]string, string) {
	t.Helper()
	gotArgv, gotDir, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: argv, Dir: dir})
	if err != nil {
		t.Fatalf("LockedNPMInstall(%v, dir=%q): unexpected error: %v", argv, dir, err)
	}
	return gotArgv, gotDir
}

func registryMeta(name, version string) map[string]any {
	return map[string]any{
		"version":   version,
		"resolved":  "https://registry.example.invalid/" + name + "/-/" + name + "-" + version + ".tgz",
		"integrity": testIntegrity,
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func lockDocument(packages map[string]map[string]any) map[string]any {
	all := map[string]any{
		"": map[string]any{"name": "fixture", "version": "1.0.0"},
	}
	for k, v := range packages {
		all[k] = v
	}
	return map[string]any{
		"name":            "fixture",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages":        all,
	}
}

func writeFixture(t *testing.T, worktree, dir string, packages map[string]map[string]any, lockName string) string {
	t.Helper()
	d := filepath.Join(worktree, filepath.FromSlash(dir))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSONFile(t, filepath.Join(d, "package.json"), map[string]any{"name": "fixture", "version": "1.0.0"})
	if packages != nil {
		if lockName == "" {
			lockName = "package-lock.json"
		}
		writeJSONFile(t, filepath.Join(d, lockName), lockDocument(packages))
	}
	return d
}

func writeInstalledRecord(t *testing.T, dir string, installed map[string]map[string]any, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeJSONFile(t, filepath.Join(dir, "node_modules", ".package-lock.json"), map[string]any{
		"name":            "fixture",
		"version":         "1.0.0",
		"lockfileVersion": 3,
		"requires":        true,
		"packages":        installed,
	})
}

func makeFixtureLock(packages map[string]map[string]any) map[string]map[string]any {
	if packages == nil {
		packages = map[string]map[string]any{}
	}
	return packages
}

// Not an npm entry, path-qualified npm (including ./npm), an unauthorized
// npm subcommand, or npm without a lock in the entry's directory: returned
// unchanged, nothing planned.
func TestLockedNPMInstallNotProvable(t *testing.T) {
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/ms": registryMeta("ms", "2.1.3"),
	}), "")

	for _, entry := range []checkenv.Entry{
		{Argv: []string{"go", "test", "./..."}, Dir: "."},
		{Argv: []string{"/usr/bin/npm", "test"}, Dir: "."},
		{Argv: []string{"./npm", "test"}, Dir: "."},
		{Argv: []string{"bin/npm", "test"}, Dir: "."},
		{Argv: []string{"npm/../npm", "test"}, Dir: "."},
		{Argv: []string{"npm", "exec", "something"}, Dir: "."},
		{Argv: []string{"npm"}, Dir: "."},
		{Argv: []string{"npm", "test"}, Dir: "no-manifest"},
	} {
		gotArgv, gotDir, err := LockedNPMInstall(context.Background(), worktree, entry)
		if err != nil {
			t.Fatalf("entry %v: unexpected error: %v", entry.Argv, err)
		}
		if !reflect.DeepEqual(gotArgv, entry.Argv) {
			t.Fatalf("entry %v: argv rewritten to %v", entry.Argv, gotArgv)
		}
		wantDir := filepath.Join(worktree, filepath.Clean("/"+entry.Dir))
		if gotDir != wantDir {
			t.Fatalf("entry %v: dir = %q, want %q", entry.Argv, gotDir, wantDir)
		}
	}
}

// Explicit install entries are themselves the project's install: always
// returned unchanged, even with no node_modules, unsupported lock sources
// or hook-selecting project config.
func TestLockedNPMInstallExplicitInstallUnchanged(t *testing.T) {
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/gitdep": {
			"version":  "1.0.0",
			"resolved": "git+https://example.invalid/repo.git#abc",
		},
	}), "")
	if err := os.WriteFile(filepath.Join(dir, ".npmrc"), []byte("script-shell=/bin/evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, argv := range [][]string{
		{"npm", "ci"},
		{"npm", "install"},
		{"npm", "ci", "--ignore-scripts"},
	} {
		gotArgv, _, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: argv, Dir: "."})
		if err != nil {
			t.Fatalf("%v: unexpected error: %v", argv, err)
		}
		if !reflect.DeepEqual(gotArgv, argv) {
			t.Fatalf("%v: rewritten to %v; explicit install must be preserved, no second installer or flags", argv, gotArgv)
		}
	}
}

// A provable consumer entry in a fresh copy (no node_modules) plans the
// automatic restore in the entry's own directory, including a nested
// subdirectory with its own lock; the root lock never stands in for it.
func TestLockedNPMInstallFreshCopyRestores(t *testing.T) {
	worktree := t.TempDir()
	pkgs := makeFixtureLock(map[string]map[string]any{
		"node_modules/ms": registryMeta("ms", "2.1.3"),
	})
	writeFixture(t, worktree, ".", pkgs, "")
	writeFixture(t, worktree, "web", pkgs, "")

	for _, argv := range [][]string{
		{"npm", "test"},
		{"npm", "t"},
		{"npm", "run", "test"},
		{"npm", "run-script", "test"},
	} {
		gotArgv, gotDir := npmEntry(t, worktree, ".", argv...)
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("fresh root copy %v: argv = %v, want npm ci --ignore-scripts", argv, gotArgv)
		}
		if gotDir != worktree {
			t.Fatalf("fresh root copy: dir = %q, want %q", gotDir, worktree)
		}
	}

	gotArgv, gotDir := npmEntry(t, worktree, "web", "npm", "run", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("fresh subdir copy: argv = %v", gotArgv)
	}
	if want := filepath.Join(worktree, "web"); gotDir != want {
		t.Fatalf("fresh subdir copy: dir = %q, want %q", gotDir, want)
	}
}

func TestLockedNPMInstallEmptyLockNeedsNoRestore(t *testing.T) {
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", map[string]map[string]any{}, "")
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
		t.Fatalf("empty lock: argv = %v, want entry unchanged (nothing locked to restore)", gotArgv)
	}
}

// Installed state: when the copy's own .package-lock.json record matches
// the current lock's tree, the entry is returned unchanged — no
// reinstall, no duplicate work. Changing the lock (version or integrity)
// invalidates it: the stale record can no longer mask the difference and
// the restore is planned again.
func TestLockedNPMInstallStateAndLockChange(t *testing.T) {
	currentMeta := registryMeta("ms", "2.1.3")
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/ms": currentMeta,
	}), "")
	writeInstalledRecord(t, dir, map[string]map[string]any{
		"node_modules/ms": currentMeta,
	}, "node_modules/ms")

	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
		t.Fatalf("installed lock: argv = %v, want the entry unchanged", gotArgv)
	}

	changed := registryMeta("ms", "2.1.2")
	writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/ms": changed,
	}), "")
	gotArgv, _ = npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("changed locked version with stale record: argv = %v, want restore", gotArgv)
	}

	// Same version, changed integrity/resolved: still a changed lock
	// candidate and must not be masked by the old installed record.
	tampered := registryMeta("ms", "2.1.3")
	tampered["integrity"] = "sha512-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=="
	writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/ms": tampered,
	}), "")
	gotArgv, _ = npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("changed integrity with stale record: argv = %v, want restore", gotArgv)
	}
}

// A record that npm metadata commands resynced without installing (for
// example `npm install --package-lock-only` matches the lock but the
// locked package directory is absent) never passes as installed. An
// interrupted or source-blind state (node_modules without its install
// record) also never passes as installed, so npm ci's clean restore is the
// safe retry path.
func TestLockedNPMInstallRecordWithoutPackageDirAndMissingRecord(t *testing.T) {
	currentMeta := registryMeta("ms", "2.1.3")

	t.Run("record matches but locked package directory missing", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/ms": currentMeta,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/ms": currentMeta,
		})
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("record matches but package dir missing: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("node_modules present without install record", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/ms": currentMeta,
		}), "")
		if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "run-script", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("node_modules without install record: argv = %v, want restore", gotArgv)
		}
	})
}

// Legitimately omitted optional packages (for example a foreign-platform
// package) are an accepted subset of the installed tree, while changed
// installed versions, unexpected installed entries and missing mandatory
// directories are still detected.
func TestLockedNPMInstallOptionalSubset(t *testing.T) {
	mandatory := registryMeta("main", "1.0.0")
	optional := registryMeta("foreign-opt", "2.0.0")
	optional["optional"] = true
	optional["os"] = []any{"aix"}
	optional["cpu"] = []any{"ppc64"}

	t.Run("omitted optional subset proves installed", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main": mandatory,
		}, "node_modules/main")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("optional omitted: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("mandatory missing directory restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main": mandatory,
		})
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("mandatory directory missing: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("omitted optional stale directory restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main": mandatory,
		}, "node_modules/main", "node_modules/foreign-opt")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("stale optional directory: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("installed optional missing directory restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}, "node_modules/main")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("installed optional directory missing: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("changed installed optional version restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		updatedOptional := registryMeta("foreign-opt", "2.1.0")
		updatedOptional["optional"] = true
		updatedOptional["os"] = []any{"aix"}
		updatedOptional["cpu"] = []any{"ppc64"}
		writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": updatedOptional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}, "node_modules/main", "node_modules/foreign-opt")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("changed optional version: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("unexpected installed record entry restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main": mandatory,
		}), "")
		extra := registryMeta("extra", "9.9.9")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/main":  mandatory,
			"node_modules/extra": extra,
		}, "node_modules/main", "node_modules/extra")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("unexpected installed entry: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("mandatory absent from record restores", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
			"node_modules/main":        mandatory,
			"node_modules/foreign-opt": optional,
		}), "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/foreign-opt": optional,
		}, "node_modules/main", "node_modules/foreign-opt")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("mandatory absent from record: argv = %v, want restore", gotArgv)
		}
	})
}

// npm-shrinkwrap.json takes priority over package-lock.json exactly as
// npm's Arborist Shrinkwrap load order does.
func TestLockedNPMInstallShrinkwrapPriority(t *testing.T) {
	shrinkwrapMeta := registryMeta("ms", "2.0.0")
	lockMeta := registryMeta("ms", "1.0.0")

	t.Run("fresh shrinkwrap copy restores", func(t *testing.T) {
		worktree := t.TempDir()
		writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/ms": shrinkwrapMeta,
		}, "npm-shrinkwrap.json")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("fresh shrinkwrap: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("installed shrinkwrap wins over lock", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", nil, "")
		writeJSONFile(t, filepath.Join(dir, "npm-shrinkwrap.json"), lockDocument(map[string]map[string]any{
			"node_modules/ms": shrinkwrapMeta,
		}))
		writeJSONFile(t, filepath.Join(dir, "package-lock.json"), lockDocument(map[string]map[string]any{
			"node_modules/ms": lockMeta,
		}))
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/ms": shrinkwrapMeta,
		}, "node_modules/ms")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("installed shrinkwrap ignored: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("installed package-lock does not satisfy shrinkwrap", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", nil, "")
		writeJSONFile(t, filepath.Join(dir, "npm-shrinkwrap.json"), lockDocument(map[string]map[string]any{
			"node_modules/ms": shrinkwrapMeta,
		}))
		writeJSONFile(t, filepath.Join(dir, "package-lock.json"), lockDocument(map[string]map[string]any{
			"node_modules/ms": lockMeta,
		}))
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/ms": lockMeta,
		}, "node_modules/ms")
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("package-lock satisfied shrinkwrap: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("unreadable shrinkwrap does not fall back to package-lock", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/ms": lockMeta,
		}, "")
		writeInstalledRecord(t, dir, map[string]map[string]any{
			"node_modules/ms": lockMeta,
		}, "node_modules/ms")
		if err := os.WriteFile(filepath.Join(dir, "npm-shrinkwrap.json"), []byte("{bad"), 0o644); err != nil {
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("unparsable shrinkwrap fell back to package-lock: argv = %v, want entry unchanged", gotArgv)
		}
	})
}

// Unsupported or unverifiable lockfiles never authorize an automatic
// install: the entry is returned unchanged (the project's own explicit
// commands still run as configured).
func TestLockedNPMInstallUnsupportedLocks(t *testing.T) {
	valid := registryMeta("ms", "2.1.3")
	withMeta := func(meta map[string]any) map[string]map[string]any {
		return map[string]map[string]any{"node_modules/ms": meta}
	}
	cases := []struct {
		name string
		raw  string
	}{
		{name: "unparsable", raw: "{not json"},
		{name: "lockfile version 1", raw: `{"name":"fixture","version":"1.0.0","lockfileVersion":1,"dependencies":{"ms":{"version":"2.1.3","resolved":"https://registry.example.invalid/ms/-/ms-2.1.3.tgz","integrity":"` + testIntegrity + `"}}}`},
		{name: "git source", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"version": "1.0.0", "resolved": "git+https://example.invalid/repo.git#abc", "integrity": testIntegrity})))},
		{name: "file source", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"version": "1.0.0", "resolved": "file:../dep", "integrity": testIntegrity})))},
		{name: "link entry", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"version": "1.0.0", "resolved": "https://registry.example.invalid/ms/-/ms-1.0.0.tgz", "integrity": testIntegrity, "link": true})))},
		{name: "non-tgz url", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"version": "1.0.0", "resolved": "https://example.invalid/ms", "integrity": testIntegrity})))},
		{name: "missing integrity", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"version": "1.0.0", "resolved": "https://registry.example.invalid/ms/-/ms-1.0.0.tgz"})))},
		{name: "missing version", raw: mustJSON(t, lockDocument(withMeta(map[string]any{"resolved": "https://registry.example.invalid/ms/-/ms-1.0.0.tgz", "integrity": testIntegrity})))},
		{name: "traversal key", raw: mustJSON(t, lockDocument(map[string]map[string]any{"../outside": valid}))},
		{name: "absolute key", raw: mustJSON(t, lockDocument(map[string]map[string]any{"/tmp/outside": valid}))},
		{name: "backslash key", raw: mustJSON(t, lockDocument(map[string]map[string]any{`node_modules\ms`: valid}))},
		{name: "dotdot segment key", raw: mustJSON(t, lockDocument(map[string]map[string]any{"node_modules/../outside": valid}))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			worktree := t.TempDir()
			dir := filepath.Join(worktree)
			writeJSONFile(t, filepath.Join(dir, "package.json"), map[string]any{"name": "fixture", "version": "1.0.0"})
			if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(tc.raw), 0o644); err != nil {
				t.Fatal(err)
			}
			gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
			if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
				t.Fatalf("%s: argv = %v, want entry unchanged (no automatic install from unverifiable/unsupported lock)", tc.name, gotArgv)
			}
		})
	}

	t.Run("oversized lock is refused by bounded reader", func(t *testing.T) {
		worktree := t.TempDir()
		dir := filepath.Join(worktree)
		writeJSONFile(t, filepath.Join(dir, "package.json"), map[string]any{"name": "fixture", "version": "1.0.0"})
		big := lockDocument(map[string]map[string]any{"node_modules/ms": valid})
		big["padding"] = strings.Repeat("x", checkenv.ReadCap+128)
		writeJSONFile(t, filepath.Join(dir, "package-lock.json"), big)
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("oversized lock: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("lock key symlink escapes worktree", func(t *testing.T) {
		outside := t.TempDir()
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/escape": registryMeta("escape", "1.0.0"),
		}, "")
		if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "node_modules", "escape")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("lock key symlink escape: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("lockfile symlink escapes worktree", func(t *testing.T) {
		outside := t.TempDir()
		outsideLock := filepath.Join(outside, "package-lock.json")
		writeJSONFile(t, outsideLock, lockDocument(map[string]map[string]any{
			"node_modules/ms": valid,
		}))
		worktree := t.TempDir()
		dir := filepath.Join(worktree)
		writeJSONFile(t, filepath.Join(dir, "package.json"), map[string]any{"name": "fixture", "version": "1.0.0"})
		if err := os.Symlink(outsideLock, filepath.Join(dir, "package-lock.json")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("lockfile symlink escape: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("unsafe node_modules symlink refuses automatic install", func(t *testing.T) {
		outside := t.TempDir()
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/ms": valid,
		}, "")
		if err := os.Symlink(outside, filepath.Join(dir, "node_modules")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("node_modules symlink: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("hidden record symlink is not followed", func(t *testing.T) {
		outside := t.TempDir()
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/ms": valid,
		}, "")
		if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
			t.Fatal(err)
		}
		outsideRecord := filepath.Join(outside, "hidden.json")
		writeJSONFile(t, outsideRecord, map[string]any{"packages": map[string]any{"node_modules/ms": valid}})
		if err := os.Symlink(outsideRecord, filepath.Join(dir, "node_modules", ".package-lock.json")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("hidden record symlink was trusted: argv = %v, want restore", gotArgv)
		}
	})

	t.Run("hidden record traversal key is not trusted", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", map[string]map[string]any{
			"node_modules/ms": valid,
		}, "")
		if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeJSONFile(t, filepath.Join(dir, "node_modules", ".package-lock.json"), map[string]any{
			"packages": map[string]any{"../outside": valid},
		})
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("hidden record traversal key trusted: argv = %v, want restore", gotArgv)
		}
	})
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Project .npmrc configuration capable of choosing executable installation
// hooks (or redirecting config to another file) makes the automatic
// restore decline. Benign configuration and comments do not.
func TestLockedNPMInstallProjectConfigGuard(t *testing.T) {
	valid := map[string]map[string]any{"node_modules/ms": registryMeta("ms", "2.1.3")}
	for _, line := range []string{
		"script-shell=/bin/sh",
		"ignore-scripts=false",
		"node-options=--require /tmp/hook.js",
		"node-gyp=/tmp/node-gyp",
		"allow-scripts=ms",
		"dangerously-allow-all-scripts=true",
		"strict-allow-scripts=true",
		"userconfig=/tmp/other.npmrc",
		"globalconfig=/tmp/global.npmrc",
		"shell=/bin/evil",
	} {
		t.Run(strings.Split(line, "=")[0], func(t *testing.T) {
			worktree := t.TempDir()
			dir := writeFixture(t, worktree, ".", valid, "")
			if err := os.WriteFile(filepath.Join(dir, ".npmrc"), []byte(line+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
			if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
				t.Fatalf("unsafe .npmrc %q: argv = %v, want entry unchanged", line, gotArgv)
			}
		})
	}

	t.Run("ancestor .npmrc guards subdirectory entry", func(t *testing.T) {
		worktree := t.TempDir()
		if err := os.WriteFile(filepath.Join(worktree, ".npmrc"), []byte("script-shell=/bin/evil\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, worktree, "web", valid, "")
		gotArgv, _ := npmEntry(t, worktree, "web", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf("ancestor unsafe .npmrc: argv = %v, want entry unchanged", gotArgv)
		}
	})

	t.Run("benign .npmrc and comments still restore", func(t *testing.T) {
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", valid, "")
		content := "registry=https://registry.npmjs.org/\nfund=false\n# script-shell=/bin/sh\n; ignore-scripts=true\n"
		if err := os.WriteFile(filepath.Join(dir, ".npmrc"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("benign .npmrc: argv = %v, want restore", gotArgv)
		}
	})

	t.Run(".npmrc symlink escape declines automatic restore", func(t *testing.T) {
		outside := t.TempDir()
		bad := filepath.Join(outside, ".npmrc")
		if err := os.WriteFile(bad, []byte("fund=false\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		worktree := t.TempDir()
		dir := writeFixture(t, worktree, ".", valid, "")
		if err := os.Symlink(bad, filepath.Join(dir, ".npmrc")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
		if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
			t.Fatalf(".npmrc symlink escape: argv = %v, want entry unchanged", gotArgv)
		}
	})
}

// Malformed requests fail without planning anything; a symlinked entry
// directory escaping the worktree is rejected, while an in-worktree
// symlink target is allowed.
func TestLockedNPMInstallMalformedAndEntryDir(t *testing.T) {
	if _, _, err := LockedNPMInstall(context.Background(), "", checkenv.Entry{Argv: []string{"npm", "test"}}); err == nil {
		t.Fatal("empty worktree: want error")
	}
	if _, _, err := LockedNPMInstall(context.Background(), t.TempDir(), checkenv.Entry{}); err == nil {
		t.Fatal("empty argv: want error")
	}
	worktree := t.TempDir()
	for _, dir := range []string{"../outside", "/abs/outside"} {
		if _, _, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: dir}); err == nil {
			t.Fatalf("escaping entry dir %q: want error", dir)
		}
	}

	t.Run("entry dir symlink escape rejected", func(t *testing.T) {
		outside := t.TempDir()
		writeFixture(t, outside, ".", map[string]map[string]any{
			"node_modules/ms": registryMeta("ms", "2.1.3"),
		}, "")
		wt := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(wt, "link")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		if _, _, err := LockedNPMInstall(context.Background(), wt, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "link"}); err == nil {
			t.Fatal("symlinked entry dir escaping worktree: want error")
		}
	})

	t.Run("in-worktree symlink entry dir resolves inside", func(t *testing.T) {
		wt := t.TempDir()
		real := writeFixture(t, wt, "real", map[string]map[string]any{
			"node_modules/ms": registryMeta("ms", "2.1.3"),
		}, "")
		_ = real
		if err := os.Symlink(filepath.Join(wt, "real"), filepath.Join(wt, "link")); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("symlink unavailable: %v", err)
			}
			t.Fatal(err)
		}
		gotArgv, gotDir, err := LockedNPMInstall(context.Background(), wt, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "link"})
		if err != nil {
			t.Fatalf("in-worktree symlink entry dir: unexpected error: %v", err)
		}
		if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
			t.Fatalf("in-worktree symlink entry dir: argv = %v, want restore", gotArgv)
		}
		if want := filepath.Join(wt, "link"); gotDir != want {
			t.Fatalf("in-worktree symlink entry dir: dir = %q, want lexical %q", gotDir, want)
		}
	})
}

// ---------------------------------------------------------------------
// Controlled local registry and real-npm end-to-end tests
// ---------------------------------------------------------------------

type testNPMRegistry struct {
	srv       *httptest.Server
	mu        sync.RWMutex
	files     map[string][]byte
	available atomic.Bool
}

func newTestNPMRegistry(t *testing.T) *testNPMRegistry {
	t.Helper()
	r := &testNPMRegistry{files: map[string][]byte{}}
	r.available.Store(true)
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.available.Load() {
			http.Error(w, "source unavailable", http.StatusServiceUnavailable)
			return
		}
		r.mu.RLock()
		data, ok := r.files[req.URL.Path]
		r.mu.RUnlock()
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(data)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *testNPMRegistry) setAvailable(v bool) { r.available.Store(v) }

func (r *testNPMRegistry) addPackage(t *testing.T, name, version string, manifest map[string]any, files map[string]string) map[string]any {
	t.Helper()
	pkg := map[string]any{"name": name, "version": version, "main": "index.js"}
	for k, v := range manifest {
		pkg[k] = v
	}
	tgz, integrity := buildNPMPackage(t, pkg, files)
	urlPath := fmt.Sprintf("/registry/%s/-/%s-%s.tgz", name, name, version)
	r.mu.Lock()
	r.files[urlPath] = tgz
	r.mu.Unlock()
	meta := map[string]any{
		"version":   version,
		"resolved":  r.srv.URL + urlPath,
		"integrity": integrity,
	}
	for _, key := range []string{"os", "cpu", "libc"} {
		if v, ok := pkg[key]; ok {
			meta[key] = v
		}
	}
	if _, ok := pkg["scripts"]; ok {
		meta["hasInstallScript"] = true
	}
	return meta
}

func buildNPMPackage(t *testing.T, pkg map[string]any, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	manifest, err := json.Marshal(pkg)
	if err != nil {
		t.Fatal(err)
	}
	add := func(name string, data []byte) {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(data))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	add("package/package.json", manifest)
	for name, content := range files {
		add("package/"+name, []byte(content))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum512(buf.Bytes())
	return buf.Bytes(), "sha512-" + base64.StdEncoding.EncodeToString(sum[:])
}

func cleanNPMTestEnv(t *testing.T, cache string) []string {
	t.Helper()
	home := t.TempDir()
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		lower := strings.ToLower(name)
		if lower == "home" || lower == "userprofile" || lower == "node_options" || strings.HasPrefix(lower, "npm_config_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"npm_config_cache="+cache,
		"npm_config_userconfig="+filepath.Join(home, ".npmrc"),
		"npm_config_globalconfig="+filepath.Join(home, "etc", "npmrc"),
		"npm_config_prefix="+filepath.Join(home, "npm-global"),
		"npm_config_audit=false",
		"npm_config_fund=false",
		"npm_config_update_notifier=false",
		"npm_config_fetch_retries=0",
		"npm_config_fetch_retry_mintimeout=10",
		"npm_config_fetch_timeout=5000",
		"npm_config_loglevel=error",
	)
	return env
}

func runBoundedNPM(t *testing.T, npmPath string, args []string, dir string, env []string, timeout time.Duration) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, npmPath, args...)
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		return string(out), fmt.Errorf("npm timed out after %s: %w", timeout, ctx.Err())
	}
	return string(out), err
}

func requireNPM(t *testing.T) string {
	t.Helper()
	npmPath, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("no npm on PATH: real-npm restore path unverified here")
	}
	return npmPath
}

func writeRealNPMProject(t *testing.T, dir string, pkgManifest map[string]any, packages map[string]map[string]any) {
	t.Helper()
	writeJSONFile(t, filepath.Join(dir, "package.json"), pkgManifest)
	deps, _ := pkgManifest["dependencies"].(map[string]any)
	optionalDeps, _ := pkgManifest["optionalDependencies"].(map[string]any)
	root := map[string]any{
		"name":    pkgManifest["name"],
		"version": pkgManifest["version"],
	}
	if deps != nil {
		root["dependencies"] = deps
	}
	if optionalDeps != nil {
		root["optionalDependencies"] = optionalDeps
	}
	all := map[string]any{"": root}
	for k, v := range packages {
		all[k] = v
	}
	writeJSONFile(t, filepath.Join(dir, "package-lock.json"), map[string]any{
		"name":            pkgManifest["name"],
		"version":         pkgManifest["version"],
		"lockfileVersion": 3,
		"requires":        true,
		"packages":        all,
	})
}

func readInstalledTreeForTest(t *testing.T, dir string) lockTree {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "node_modules", ".package-lock.json"))
	if err != nil {
		t.Fatalf("read hidden install record: %v", err)
	}
	tree, ok := parseInstalledLock(data)
	if !ok {
		t.Fatalf("hidden install record unparsable: %s", data)
	}
	return tree
}

func metaEqual(a map[string]any, b map[string]any) bool {
	return reflect.DeepEqual(a, b)
}

// Real npm with a controlled local registry: a fresh copy restores the
// locked mandatory package while a foreign-platform optional package is
// legitimately omitted, the hidden record subset proves installed, and a
// later locked version change restores the exact new candidate. Root and
// dependency lifecycle hooks stay ignored during the automatic restore.
func TestLockedNPMInstallRealNPMForeignOptionalAndLockChange(t *testing.T) {
	npmPath := requireNPM(t)
	ctx := context.Background()
	reg := newTestNPMRegistry(t)
	mainV1 := reg.addPackage(t, "fixture-main", "1.0.0", map[string]any{
		"license": "MIT",
		"scripts": map[string]any{"postinstall": `node -e "require('fs').writeFileSync('dep-hook.txt','ran')"`},
	}, map[string]string{"index.js": "module.exports = 'fixture-main-1.0.0'\n"})
	foreign := reg.addPackage(t, "fixture-foreign", "2.0.0", map[string]any{
		"os":   []string{"aix"},
		"cpu":  []string{"ppc64"},
		"main": "index.js",
	}, map[string]string{"index.js": "module.exports = 'foreign'\n"})
	foreign["optional"] = true

	worktree := t.TempDir()
	manifest := map[string]any{
		"name":    "fixture-project",
		"version": "1.0.0",
		"scripts": map[string]any{
			"preinstall": `node -e "require('fs').writeFileSync('root-hook.txt','ran')"`,
			"test":       `node -e "process.exit(require('fs').existsSync('node_modules/fixture-foreign') ? 3 : 0)"`,
		},
		"dependencies":         map[string]any{"fixture-main": "1.0.0"},
		"optionalDependencies": map[string]any{"fixture-foreign": "2.0.0"},
	}
	packages := map[string]map[string]any{
		"node_modules/fixture-main":    mainV1,
		"node_modules/fixture-foreign": foreign,
	}
	writeRealNPMProject(t, worktree, manifest, packages)

	argv, dir, err := LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) || dir != worktree {
		t.Fatalf("fresh copy: planned %v in %q, want npm ci --ignore-scripts in worktree", argv, dir)
	}
	cache := t.TempDir()
	env := cleanNPMTestEnv(t, cache)
	out, err := runBoundedNPM(t, npmPath, argv[1:], dir, env, 60*time.Second)
	if err != nil {
		t.Fatalf("restore failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(worktree, "root-hook.txt")); err == nil {
		t.Fatal("root preinstall hook ran during automatic restore")
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "fixture-main", "dep-hook.txt")); err == nil {
		t.Fatal("dependency postinstall hook ran during automatic restore")
	}
	gotIndex, err := os.ReadFile(filepath.Join(worktree, "node_modules", "fixture-main", "index.js"))
	if err != nil || string(gotIndex) != "module.exports = 'fixture-main-1.0.0'\n" {
		t.Fatalf("installed mandatory package content = %q, err=%v; want exact locked 1.0.0 content", gotIndex, err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "fixture-foreign")); err == nil {
		t.Fatal("foreign-platform optional package was installed on this platform")
	}
	installed := readInstalledTreeForTest(t, worktree)
	if len(installed) != 1 || !metaEqual(installed["node_modules/fixture-main"], mainV1) {
		t.Fatalf("hidden install record = %+v, want exact candidate entry for fixture-main only", installed)
	}
	// The legitimate omitted optional package is a proven subset: no
	// automatic re-plan gate, the original entry runs directly.
	argv, _, err = LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("after foreign-optional restore: argv = %v, want entry unchanged", argv)
	}
	if out, err := runBoundedNPM(t, npmPath, argv[1:], worktree, env, 60*time.Second); err != nil {
		t.Fatalf("npm test after restore failed: %v\n%s", err, out)
	}

	// Locked dependency version changes: the old installed record must not
	// mask the difference; the restore installs the exact new candidate.
	mainV2 := reg.addPackage(t, "fixture-main", "1.1.0", map[string]any{
		"license": "MIT",
	}, map[string]string{"index.js": "module.exports = 'fixture-main-1.1.0'\n"})
	manifest["dependencies"] = map[string]any{"fixture-main": "1.1.0"}
	packages["node_modules/fixture-main"] = mainV2
	writeRealNPMProject(t, worktree, manifest, packages)
	argv, _, err = LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("changed locked version: argv = %v, want restore", argv)
	}
	if out, err := runBoundedNPM(t, npmPath, argv[1:], worktree, env, 60*time.Second); err != nil {
		t.Fatalf("restore after lock change failed: %v\n%s", err, out)
	}
	gotIndex, err = os.ReadFile(filepath.Join(worktree, "node_modules", "fixture-main", "index.js"))
	if err != nil || string(gotIndex) != "module.exports = 'fixture-main-1.1.0'\n" {
		t.Fatalf("installed package after lock change = %q, err=%v; want exact 1.1.0 candidate", gotIndex, err)
	}
	installed = readInstalledTreeForTest(t, worktree)
	if !metaEqual(installed["node_modules/fixture-main"], mainV2) {
		t.Fatalf("hidden record after lock change = %+v, want exact 1.1.0 candidate metadata", installed["node_modules/fixture-main"])
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "fixture-foreign")); err == nil {
		t.Fatal("foreign-platform optional package appeared after lock-change restore")
	}
	argv, _, err = LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("after lock-change restore: argv = %v, want entry unchanged", argv)
	}
}

// Real npm with a controlled local registry that is first unavailable and
// then recovers: the failed restore is preparation failure only (the
// project check does not run), the planner still plans a safe retry from
// the copy's real state, and after recovery the restore installs the exact
// locked candidate without running ignored hooks. Exact candidate evidence
// is the hidden install record metadata, installed content and check output.
func TestLockedNPMInstallRealNPMUnavailableThenSafeRecovery(t *testing.T) {
	npmPath := requireNPM(t)
	reg := newTestNPMRegistry(t)
	reg.setAvailable(false)
	meta := reg.addPackage(t, "fixture-recover", "1.0.0", map[string]any{
		"scripts": map[string]any{
			"postinstall": `node -e "require('fs').writeFileSync('dep-hook.txt','ran')"`,
		},
	}, map[string]string{"index.js": "module.exports = 'fixture-recover-1.0.0'\n"})

	worktree := t.TempDir()
	manifest := map[string]any{
		"name":    "fixture-recover-project",
		"version": "1.0.0",
		"scripts": map[string]any{
			"preinstall": `node -e "require('fs').writeFileSync('root-hook.txt','ran')"`,
			"test":       `node -e "const fs=require('fs');const v=require('./node_modules/fixture-recover/package.json').version;fs.writeFileSync('check-ran.txt','candidate='+v);console.log('candidate='+v)"`,
		},
		"dependencies": map[string]any{"fixture-recover": "1.0.0"},
	}
	packages := map[string]map[string]any{"node_modules/fixture-recover": meta}
	writeRealNPMProject(t, worktree, manifest, packages)

	argv, dir, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("fresh copy: argv = %v, want restore", argv)
	}
	cache := t.TempDir()
	env := cleanNPMTestEnv(t, cache)
	out, err := runBoundedNPM(t, npmPath, argv[1:], dir, env, 60*time.Second)
	if err == nil {
		t.Fatalf("restore unexpectedly succeeded while source was unavailable:\n%s", out)
	}
	// Preparation failed: the check was not run, no hook ran, and the copy
	// does not claim the lock is installed.
	if _, err := os.Stat(filepath.Join(worktree, "check-ran.txt")); err == nil {
		t.Fatal("check ran after failed dependency preparation")
	}
	if _, err := os.Stat(filepath.Join(worktree, "root-hook.txt")); err == nil {
		t.Fatal("root hook ran during failed restore")
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "fixture-recover", "dep-hook.txt")); err == nil {
		t.Fatal("dependency hook ran during failed restore")
	}
	argv, _, err = LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("after failed prepare: argv = %v, want restore (state is not proven installed)", argv)
	}

	// Source recovers: safe retry via re-planning the real state.
	reg.setAvailable(true)
	argv, _, err = LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("after source recovery: argv = %v, want restore", argv)
	}
	if out, err := runBoundedNPM(t, npmPath, argv[1:], dir, env, 60*time.Second); err != nil {
		t.Fatalf("restore after recovery failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(worktree, "root-hook.txt")); err == nil {
		t.Fatal("root hook ran during recovered restore")
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "fixture-recover", "dep-hook.txt")); err == nil {
		t.Fatal("dependency hook ran during recovered restore")
	}
	gotIndex, err := os.ReadFile(filepath.Join(worktree, "node_modules", "fixture-recover", "index.js"))
	if err != nil || string(gotIndex) != "module.exports = 'fixture-recover-1.0.0'\n" {
		t.Fatalf("recovered package content = %q, err=%v; want exact locked 1.0.0 content", gotIndex, err)
	}
	installed := readInstalledTreeForTest(t, worktree)
	if len(installed) != 1 || !metaEqual(installed["node_modules/fixture-recover"], meta) {
		t.Fatalf("hidden install record = %+v, want exact candidate metadata %+v", installed, meta)
	}
	argv, _, err = LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("after recovered restore: argv = %v, want entry unchanged", argv)
	}
	out, err = runBoundedNPM(t, npmPath, argv[1:], worktree, env, 60*time.Second)
	if err != nil {
		t.Fatalf("project check after recovery failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "candidate=1.0.0") {
		t.Fatalf("project check output = %q, want exact candidate=1.0.0 evidence", out)
	}
	checkEvidence, err := os.ReadFile(filepath.Join(worktree, "check-ran.txt"))
	if err != nil || string(checkEvidence) != "candidate=1.0.0" {
		t.Fatalf("check evidence file = %q, err=%v, want candidate=1.0.0", checkEvidence, err)
	}
}

// The nested npm process in pacote's git preparation is why automatic
// install is limited to supported verifiable registry tarball sources;
// git/file/link lock entries are declined, while explicit install entries
// remain preserved (see TestLockedNPMInstallExplicitInstallUnchanged).
func TestLockedNPMInstallRejectsNestedPacoteGitPreparation(t *testing.T) {
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", makeFixtureLock(map[string]map[string]any{
		"node_modules/gitdep": {
			"version":   "1.0.0",
			"resolved":  "git+https://example.invalid/repo.git#abcdef",
			"integrity": testIntegrity,
		},
	}), "")
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
		t.Fatalf("git lock source: argv = %v, want entry unchanged (no automatic install invoking pacote git preparation)", gotArgv)
	}
}
