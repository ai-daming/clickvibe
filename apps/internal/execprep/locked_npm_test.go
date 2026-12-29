package execprep

// Locked npm restoration planner tests. Pure-decision tests run the
// planner against hand-built checkout fixtures; the real-npm tests run
// the planner's restore argv with the host npm against a scratch copy
// (they need registry access and are skipped only when no npm is on
// PATH).

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

func npmEntry(t *testing.T, worktree, dir string, argv ...string) ([]string, string) {
	t.Helper()
	gotArgv, gotDir, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: argv, Dir: dir})
	if err != nil {
		t.Fatalf("LockedNPMInstall(%v, dir=%q): unexpected error: %v", argv, dir, err)
	}
	return gotArgv, gotDir
}

func writeFixture(t *testing.T, worktree, dir, lockJSON string) string {
	t.Helper()
	d := filepath.Join(worktree, filepath.FromSlash(dir))
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "package.json"), []byte(`{"name":"fixture","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if lockJSON != "" {
		if err := os.WriteFile(filepath.Join(d, "package-lock.json"), []byte(lockJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

const fixtureLock = `{"name":"fixture","lockfileVersion":3,"packages":{"":{"name":"fixture","version":"1.0.0"},"node_modules/ms":{"version":"2.1.3"}},"dependencies":{"ms":{"version":"2.1.3"}}}`

// Not an npm entry, a path-qualified npm, an unauthorized npm
// subcommand, or npm without a lock in the entry's directory: returned
// unchanged, nothing planned.
func TestLockedNPMInstallNotProvable(t *testing.T) {
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", fixtureLock)

	for _, entry := range []checkenv.Entry{
		{Argv: []string{"go", "test", "./..."}, Dir: "."},
		{Argv: []string{"/usr/bin/npm", "test"}, Dir: "."},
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
// returned unchanged, even with no node_modules at all.
func TestLockedNPMInstallExplicitInstallUnchanged(t *testing.T) {
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", fixtureLock)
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
	writeFixture(t, worktree, ".", fixtureLock)
	writeFixture(t, worktree, "web", fixtureLock)

	gotArgv, gotDir := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("fresh root copy: argv = %v, want npm ci --ignore-scripts", gotArgv)
	}
	if gotDir != worktree {
		t.Fatalf("fresh root copy: dir = %q, want %q", gotDir, worktree)
	}

	gotArgv, gotDir = npmEntry(t, worktree, "web", "npm", "run", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("fresh subdir copy: argv = %v", gotArgv)
	}
	if want := filepath.Join(worktree, "web"); gotDir != want {
		t.Fatalf("fresh subdir copy: dir = %q, want %q", gotDir, want)
	}
}

// Installed state: when the copy's own .package-lock.json record matches
// the current lock's tree, the entry is returned unchanged — no
// reinstall, no duplicate work. Changing the lock invalidates it: the
// stale record can no longer mask the difference and the restore is
// planned again. npm-shrinkwrap.json is honored; an unparsable current
// lock never proves an install.
func TestLockedNPMInstallStateAndLockChange(t *testing.T) {
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", fixtureLock)
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
		t.Fatal(err)
	}
	// npm ci's own install record: derived from the same lock.
	if err := os.WriteFile(filepath.Join(dir, "node_modules", ".package-lock.json"), []byte(fixtureLock), 0o644); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "test"}) {
		t.Fatalf("installed lock: argv = %v, want the entry unchanged", gotArgv)
	}

	// Lock change: the record no longer matches.
	changed := `{"name":"fixture","lockfileVersion":3,"packages":{"":{"name":"fixture","version":"1.0.0"},"node_modules/ms":{"version":"2.1.2"}},"dependencies":{"ms":{"version":"2.1.2"}}}`
	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ = npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("changed lock with stale record: argv = %v, want restore", gotArgv)
	}
}

// A record that npm metadata commands resynced without installing (for
// example `npm install --package-lock-only` matches the lock but the
// locked package directory is absent) never passes as installed.
func TestLockedNPMInstallRecordWithoutPackageDirRestores(t *testing.T) {
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", fixtureLock)
	if err := os.MkdirAll(filepath.Join(dir, "node_modules"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", ".package-lock.json"), []byte(fixtureLock), 0o644); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("record matches but locked package dir missing: argv = %v, want restore", gotArgv)
	}
}

// An interrupted or source-blind state — node_modules present without
// its install record — never passes as installed, so the restore (npm ci
// deletes node_modules first) is the safe retry path.
func TestLockedNPMInstallMissingRecordRestores(t *testing.T) {
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", fixtureLock)
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "ms"), 0o755); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "run-script", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("node_modules without install record: argv = %v, want restore", gotArgv)
	}
}

func TestLockedNPMInstallShrinkwrapAndUnparsableLock(t *testing.T) {
	worktree := t.TempDir()
	dir := writeFixture(t, worktree, ".", "")
	if err := os.WriteFile(filepath.Join(dir, "npm-shrinkwrap.json"), []byte(fixtureLock), 0o644); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ := npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("shrinkwrap fresh copy: argv = %v, want restore", gotArgv)
	}

	if err := os.WriteFile(filepath.Join(dir, "package-lock.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	gotArgv, _ = npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(gotArgv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("unparsable lock: argv = %v, want restore (an unreadable lock never proves an install)", gotArgv)
	}
}

// Malformed requests fail without planning anything.
func TestLockedNPMInstallMalformed(t *testing.T) {
	if _, _, err := LockedNPMInstall(context.Background(), "", checkenv.Entry{Argv: []string{"npm", "test"}}); err == nil {
		t.Fatal("empty worktree: want error")
	}
	if _, _, err := LockedNPMInstall(context.Background(), t.TempDir(), checkenv.Entry{}); err == nil {
		t.Fatal("empty argv: want error")
	}
	worktree := t.TempDir()
	if _, _, err := LockedNPMInstall(context.Background(), worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "../outside"}); err == nil {
		t.Fatal("escaping entry dir: want error")
	}
}

// Real npm: the planned restore installs exactly the locked tree,
// executes no lifecycle scripts, records its install state, and the
// planner then returns the entry unchanged. A subsequent lock change
// plans a restore again. Uses the real npm ci path end to end.
func TestLockedNPMInstallRealNPMRestore(t *testing.T) {
	npm, err := exec.LookPath("npm")
	if err != nil {
		t.Skip("no npm on PATH: real-npm restore path unverified here")
	}
	ctx := context.Background()
	worktree := t.TempDir()
	writeFixture(t, worktree, ".", "")
	pkg := `{"name":"fixture","version":"1.0.0","scripts":{"preinstall":"node -e \"require('fs').writeFileSync('hook.txt','ran')\"","test":"node -e \"if(!require('fs').existsSync('node_modules/ms'))process.exit(9)\""},"dependencies":{"ms":"2.1.3"}}`
	if err := os.WriteFile(filepath.Join(worktree, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	// Derive the current lock with npm itself, scripts ignored.
	cache := filepath.Join(worktree, "..", "npm-cache") + string(filepath.Separator)
	run := func(argv ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, npm, argv...)
		cmd.Dir = worktree
		cmd.Env = append(os.Environ(), "npm_config_cache="+cache, "npm_config_ignore_scripts=true")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("npm %v: %v\n%s", argv, err, out)
		}
		return out
	}
	run("install", "--package-lock-only", "--ignore-scripts")

	// Fresh copy: the planner plans the restore.
	argv, dir, err := LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) || dir != worktree {
		t.Fatalf("planned %v in %q, want npm ci --ignore-scripts in the worktree", argv, dir)
	}

	// Run the restore exactly as planned. The preinstall hook must not
	// execute (--ignore-scripts) even though the project declares it.
	cmd := exec.CommandContext(ctx, npm, argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "npm_config_cache="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore npm ci --ignore-scripts failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(worktree, "hook.txt")); err == nil {
		t.Fatal("lifecycle script ran during the automatic restore; --ignore-scripts was not honored")
	}
	if _, err := os.Stat(filepath.Join(worktree, "node_modules", "ms")); err != nil {
		t.Fatalf("locked dependency missing after restore: %v", err)
	}

	// The copy's own record now proves the current lock is installed.
	argv, _, err = LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("after a real restore: argv = %v, want the entry unchanged", argv)
	}

	// The real check then runs against the installed tree.
	cmd = exec.CommandContext(ctx, npm, argv[1:]...)
	cmd.Dir = worktree
	cmd.Env = append(os.Environ(), "npm_config_cache="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("npm test after restore failed: %v\n%s", err, out)
	}

	// Lock change (the candidate edits the manifest and the lock in the
	// copy): the stale record cannot mask the difference.
	changed := `{"name":"fixture","lockfileVersion":3,"packages":{"":{"name":"fixture","version":"1.0.0","dependencies":{"ms":"2.1.2"}},"node_modules/ms":{"version":"2.1.2","resolved":"https://registry.npmjs.org/ms/-/ms-2.1.2.tgz","integrity":"sha512-sGkPx+VjMtmA6MX27oA4FBFELFCZZ4S4XqeGOXCv68tT+jb3vk/RyaKWP0PTKyWtmLSM0b+adUTEvbs1PEaH2w==","license":"MIT"}},"dependencies":{"ms":{"version":"2.1.2"}}}`
	if err := os.WriteFile(filepath.Join(worktree, "package-lock.json"), []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	pkg = `{"name":"fixture","version":"1.0.0","scripts":{"test":"node -e \"process.exit(0)\""},"dependencies":{"ms":"2.1.2"}}`
	if err := os.WriteFile(filepath.Join(worktree, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	argv, _, err = LockedNPMInstall(ctx, worktree, checkenv.Entry{Argv: []string{"npm", "test"}, Dir: "."})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(argv, []string{"npm", "ci", "--ignore-scripts"}) {
		t.Fatalf("changed lock: argv = %v, want restore", argv)
	}
	// The safe retry after the change re-installs cleanly (npm ci deletes
	// node_modules first, so no stale tree survives).
	cmd = exec.CommandContext(ctx, npm, argv[1:]...)
	cmd.Dir = worktree
	cmd.Env = append(os.Environ(), "npm_config_cache="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore after lock change failed: %v\n%s", err, out)
	}
	argv, _ = npmEntry(t, worktree, ".", "npm", "test")
	if !reflect.DeepEqual(argv, []string{"npm", "test"}) {
		t.Fatalf("after re-install: argv = %v, want the entry unchanged", argv)
	}
}
