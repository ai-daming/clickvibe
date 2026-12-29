package execprep

// Locked npm dependency restoration for authorized npm check entries
// (Issue #1021 wave 2, design §4). This is a planner only: it decides
// whether a restore is warranted and returns the argv and working
// directory to run. It never executes npm itself and never rewrites the
// entry.
//
// Caller guidance (contract):
//
//   - Run the returned argv in the returned dir through the same toolchain
//     preparation (execprep.Prepare) and sandbox as the original entry, so
//     the restore step and the check step share one identity and one
//     evidence chain. The restore argv is a pre-start preparation step,
//     not a check result: its exit status is preparation evidence only and
//     never substitutes for, exempts or replaces the project check that
//     follows it.
//   - After a successful restore (exit 0), call LockedNPMInstall again for
//     the same entry: it now sees the fresh install state and returns the
//     original entry argv to run. A failed restore is a preparation
//     failure — report it as such and skip the check, naming the skipped
//     step; do not run the check against un-restored or stale
//     node_modules, and do not retry the restore in a loop. Re-invoking
//     the planner (not re-running npm) is the only safe retry: it
//     re-reads the checkout's real state first.
//   - Entries this planner returns unchanged (not provably authorized,
//     or explicit installs, or already-installed state) need no restore
//     step from the caller: run them as configured, preserving the
//     project's existing explicit install commands and their order.
//   - The install-state check uses only checkout-local, real state
//     (node_modules and node_modules/.package-lock.json compared against
//     the current lockfile tree). No stamp, cache or lease outside the
//     copy can stand in for an installation, so a lockfile change can
//     never be masked by stale dependencies and a shared global cache is
//     never reported as installed.
//   - The restore is exactly `npm ci --ignore-scripts`, no other flags,
//     no other installer, and no replay of any previously executed
//     script. Existing writes are never re-executed: the restore runs
//     only when the checkout's own state shows the current lock has not
//     been installed (or the state cannot prove it).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// restoreArgv is the automatic restore command for an authorized npm
// entry whose current lockfile is not provably installed in the copy:
// npm ci installs exactly the lockfile tree and deletes node_modules
// first, so a stale tree can never survive it; --ignore-scripts keeps
// package lifecycle scripts (preinstall/install/postinstall/prepare, and
// the same hooks of every transitive dependency) from executing, so an
// automatic restore can never silently run arbitrary repository code.
// Authorization to run lifecycle scripts stays with the project's own
// explicitly configured commands, which are preserved untouched.
var restoreArgv = []string{"npm", "ci", "--ignore-scripts"}

// Explicit npm subcommands that are themselves the project's declared
// dependency installation: they are returned unchanged so the project's
// existing explicit install (and its flags, scripts and order) is
// preserved and no second installer or extra flag is added. Everything
// else in npmAuthorizedSubcommands is a dependency-consuming check entry
// that may need the automatic restore.
var npmAuthorizedSubcommands = map[string]bool{
	"ci":         true,
	"install":    true,
	"test":       true,
	"t":          true,
	"run":        true,
	"run-script": true,
}

// LockedNPMInstall plans the locked npm dependency restore for one check
// entry. worktree is the checkout copy the entry runs in; entry is one
// ordered check entry (argv and its repository-relative working
// directory).
//
// Returns:
//
//   - For a provably authorized npm entry (bare `npm` plus an authorized
//     subcommand — ci, install, test, t, run, run-script) whose current
//     lockfile is not provably installed in the copy: the restore argv
//     `npm ci --ignore-scripts` and the entry's absolute working
//     directory. The caller runs it as preparation, then calls this
//     function again to obtain the check argv.
//   - For an authorized npm entry whose checkout-local state proves the
//     current lockfile is already installed: the original entry argv and
//     dir, unchanged — no reinstall, no duplicate work.
//   - For an explicit install entry (npm ci / npm install): the entry
//     argv and dir unchanged. That command is the project's own
//     installation; this planner adds no installer and no flags around
//     it.
//   - For anything not provably an authorized npm entry (other commands,
//     path-qualified npm, no package.json or no lockfile in the entry's
//     directory): the entry argv and dir unchanged. Nothing is assumed,
//     nothing is installed, and the caller's existing install/order
//     stands. The caller's report names this as "no locked-restore
//     preflight: entry not a provable npm lock consumer".
//
// A non-nil err reports only a malformed request: an empty worktree, an
// empty entry argv, or an entry working directory that escapes the
// worktree. Such an entry was never provable; nothing was planned and
// nothing was executed.
func LockedNPMInstall(ctx context.Context, worktree string, entry checkenv.Entry) (argv []string, dir string, err error) {
	if strings.TrimSpace(worktree) == "" {
		return nil, "", errors.New("execprep: LockedNPMInstall: empty worktree")
	}
	if len(entry.Argv) == 0 || strings.TrimSpace(entry.Argv[0]) == "" {
		return nil, "", errors.New("execprep: LockedNPMInstall: empty check entry argv")
	}
	root := filepath.Clean(worktree)
	if !filepath.IsAbs(root) {
		if abs, absErr := filepath.Abs(root); absErr == nil {
			root = abs
		}
	}
	rel := entry.Dir
	if rel == "" {
		rel = "."
	}
	dir = filepath.Join(root, filepath.FromSlash(filepath.Clean(rel)))
	// The entry's directory must stay inside the checkout: only a
	// directory the copy provably contains can bind the entry to the
	// copy's lockfile.
	inside, relErr := filepath.Rel(root, dir)
	if relErr != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
		return nil, "", fmt.Errorf("execprep: LockedNPMInstall: entry working directory %q escapes the worktree", entry.Dir)
	}
	// Provable entry shape only: a bare `npm` command (never a
	// path-qualified binary, which PATH preparation cannot change) plus an
	// authorized subcommand. Everything else is returned untouched.
	if filepath.Base(entry.Argv[0]) != "npm" || filepath.IsAbs(entry.Argv[0]) || len(entry.Argv) < 2 {
		return entry.Argv, dir, nil
	}
	if !npmAuthorizedSubcommands[entry.Argv[1]] {
		return entry.Argv, dir, nil
	}
	if entry.Argv[1] == "ci" || entry.Argv[1] == "install" {
		// Explicit project install: preserved as configured. It is the
		// install step itself, not a consumer needing a restore ahead of
		// it.
		return entry.Argv, dir, nil
	}
	// Provable lock and manifest, in this exact directory: a root pnpm
	// declaration or an ancestor lockfile never stands in for it.
	lockPath, ok := currentLockfile(dir)
	if !ok {
		return entry.Argv, dir, nil
	}
	if _, statErr := os.Stat(filepath.Join(dir, "package.json")); statErr != nil {
		return entry.Argv, dir, nil
	}
	installed, known := installedLockTree(dir)
	current, parsed := readLockTree(lockPath)
	// The current lockfile tree must be provably installed by the copy's
	// own install record, and every locked package directory must exist
	// in the copy. The second check catches a record that npm metadata
	// commands resynced without installing (for example
	// `npm install --package-lock-only`), so a changed lock can never let
	// a stale tree mask the difference. Anything else — no node_modules,
	// no .package-lock.json record, an unreadable current lockfile, or a
	// record that no longer matches the current lock — means the lock has
	// not (or can not be proven to have) been installed, so the restore
	// runs. npm ci deletes node_modules first, so this is also the safe
	// path after an interrupted install: the next restore rebuilds the
	// tree from the current lock instead of trusting a half-written one.
	if parsed && known && reflect.DeepEqual(installed, current) && lockDirsPresent(dir, current) {
		return entry.Argv, dir, nil
	}
	return append([]string{}, restoreArgv...), dir, nil
}

// lockDirsPresent reports whether every package directory the lock's
// packages map names (lockfileVersion 2/3 keys are checkout-relative
// paths like node_modules/ms) exists in the copy. A v1 dependencies
// tree has no path keys; the record comparison alone governs it.
func lockDirsPresent(dir string, tree any) bool {
	pkgs, ok := tree.(map[string]any)
	if !ok {
		return true
	}
	for key := range pkgs {
		rel := filepath.FromSlash(key)
		if rel == "." || rel == "" {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, rel)); err != nil || !fi.IsDir() {
			return false
		}
	}
	return true
}

// currentLockfile reports the npm lockfile governing dir, the copy's
// own current lock: package-lock.json, else npm-shrinkwrap.json. It is
// never discovered from ancestor or sibling directories.
func currentLockfile(dir string) (string, bool) {
	for _, name := range []string{"package-lock.json", "npm-shrinkwrap.json"} {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, true
		}
	}
	return "", false
}

// readLockTree reads a lockfile and extracts its dependency tree: the
// "packages" map (lockfileVersion 2/3) or the "dependencies" map
// (lockfileVersion 1). ok=false for an unreadable or unparsable
// lockfile, which never proves an install.
func readLockTree(path string) (tree any, ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return parseLockTree(data)
}

// installedLockTree reads the copy's own npm install record,
// node_modules/.package-lock.json, and extracts the tree that was last
// installed here. ok=false when node_modules or the record is absent or
// unparsable: nothing in the copy proves an install of any lock.
func installedLockTree(dir string) (tree any, ok bool) {
	data, err := os.ReadFile(filepath.Join(dir, "node_modules", ".package-lock.json"))
	if err != nil {
		return nil, false
	}
	return parseLockTree(data)
}

func parseLockTree(data []byte) (any, bool) {
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	if pkgs, ok := doc["packages"].(map[string]any); ok {
		// npm's own install record omits the root "" entry that the source
		// lockfile carries; it describes the project itself, not an installed
		// dependency, so it never distinguishes an installed tree.
		delete(pkgs, "")
		return pkgs, true
	}
	if doc["dependencies"] != nil {
		return doc["dependencies"], true
	}
	return nil, false
}
