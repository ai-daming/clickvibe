package execprep

// Locked npm dependency restoration for authorized npm check entries
// (Issue #1021 wave 2, design §4). This is a planner only: it decides
// whether a restore is warranted and returns the argv and working
// directory to run. It never executes npm itself and never rewrites the
// entry.
//
// Caller guidance (contract):
//
//   - Run the returned restore argv in the returned dir through the same
//     toolchain preparation (execprep.Prepare) and sandbox as the original
//     entry, so the restore step and the check step share one identity and
//     one evidence chain. The restore argv is a pre-start preparation
//     step, not a check result: its exit status is preparation evidence
//     only and never substitutes for, exempts or replaces the project
//     check that follows it.
//   - After a successful restore (exit 0), run the original entry argv
//     directly in the returned dir. Do not re-invoke this planner as a
//     gate immediately after success: the restore already established the
//     locked dependency tree for this entry, and the project check itself
//     must now run and report its real result.
//   - A failed restore is a preparation failure — report it as such and
//     skip the check, naming the skipped step; do not run the check
//     against un-restored or stale node_modules, and do not retry the
//     restore in a loop. Re-invoking the planner (not re-running npm) is
//     the safe retry for a later attempt: it re-reads the checkout's real
//     state first, so a source that became available again is retried
//     safely. A failed restore never marks the entry as installed.
//   - Entries this planner returns unchanged (already proven installed,
//     explicit install entries, or not provably a supported/authorized
//     npm lock consumer) need no automatic restore step from the caller:
//     run them as configured, preserving the project's existing explicit
//     install commands and their order. No error is invented for an
//     unsupported repository state: the planner simply declines to add an
//     automatic install.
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
//   - Automatic install is allowed only for supported, verifiable lock
//     sources: lockfileVersion 2/3 with a "packages" map whose non-root
//     entries are registry tarballs (http/https ".tgz" resolved URL,
//     version, integrity) with no link/git/file/workspace entries. This
//     also keeps npm's pacote git.js dependency preparation — which
//     invokes a nested npm process without --ignore-scripts — out of the
//     automatic path: git dependencies are never auto-installed here.
//     Explicit project install entries remain preserved and untouched.
//   - Project configuration able to select executable installation hooks
//     or redirect configuration (for example .npmrc keys script-shell,
//     node-options, node-gyp, ignore-scripts, allow-scripts,
//     dangerously-allow-all-scripts, userconfig, globalconfig) makes the
//     automatic restore decline: there is no automatic install with such
//     configuration. All lockfile, hidden-record, manifest and .npmrc
//     reads go through the shared bounded checkenv worktree reader, and
//     every metadata path and lock key must remain inside the current
//     worktree (a symlink or lexical escape is never followed).
//   - Legitimately omitted optional packages (for example a package whose
//     os/cpu does not match the current platform) are an accepted subset
//     of the current lock tree when the copy's own install record omits
//     them and their directory is absent. Changed versions/metadata for
//     any installed package, any unexpected installed record entry, or a
//     missing mandatory package directory always plans a restore.

import (
	"context"
	"errors"
	"io/fs"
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
//   - For a provably authorized npm entry (exactly bare `npm` plus an
//     authorized subcommand — ci, install, test, t, run, run-script)
//     whose current supported lockfile is not provably installed in the
//     copy: the restore argv `npm ci --ignore-scripts` and the entry's
//     absolute working directory. The caller runs it as preparation, then
//     runs the original entry directly (see the caller guidance above).
//   - For an authorized npm entry whose checkout-local state proves the
//     current lockfile is already installed: the original entry argv and
//     dir, unchanged — no reinstall, no duplicate work.
//   - For an explicit install entry (npm ci / npm install): the entry
//     argv and dir unchanged, even when the lockfile or project
//     configuration is not supported for automatic restore. That command
//     is the project's own approved installation; this planner adds no
//     installer and no flags around it.
//   - For anything not provably an authorized supported npm entry (other
//     commands, path-qualified npm, no package.json or no lockfile in the
//     entry's directory, unreadable/oversized/unsupported lockfile or
//     lock key, unsafe node_modules state, or project config selecting
//     executable hooks): the entry argv and dir unchanged. Nothing is
//     assumed, nothing is installed, and the caller's existing
//     install/order stands. The caller's report names this as "no
//     locked-restore preflight: entry not a provable npm lock consumer"
//     (or unsupported/unverifiable lock state).
//
// A non-nil err reports only a malformed request: an empty worktree, an
// empty entry argv, or an entry working directory that escapes the
// worktree (lexically or through a symlink). Such an entry was never
// provable; nothing was planned and nothing was executed.
func LockedNPMInstall(ctx context.Context, worktree string, entry checkenv.Entry) (argv []string, dir string, err error) {
	if strings.TrimSpace(worktree) == "" {
		return nil, "", errors.New("execprep: LockedNPMInstall: empty worktree")
	}
	if len(entry.Argv) == 0 || strings.TrimSpace(entry.Argv[0]) == "" {
		return nil, "", errors.New("execprep: LockedNPMInstall: empty check entry argv")
	}
	rootAbs, rootReal, rootExists, rootErr := resolveLockedWorktree(worktree)
	if rootErr != nil {
		return nil, "", rootErr
	}
	lexicalDir, realDir, dirExists, dirErr := resolveLockedEntryDir(rootAbs, rootReal, rootExists, entry.Dir)
	if dirErr != nil {
		return nil, "", dirErr
	}
	// Provable entry shape only: exactly bare `npm` (never a
	// path-qualified binary such as ./npm or /usr/bin/npm, which PATH
	// preparation cannot change) plus an authorized subcommand.
	if entry.Argv[0] != "npm" || len(entry.Argv) < 2 {
		return entry.Argv, lexicalDir, nil
	}
	if !npmAuthorizedSubcommands[entry.Argv[1]] {
		return entry.Argv, lexicalDir, nil
	}
	if entry.Argv[1] == "ci" || entry.Argv[1] == "install" {
		// Explicit project install: preserved as configured. It is the
		// install step itself, not a consumer needing a restore ahead of
		// it.
		return entry.Argv, lexicalDir, nil
	}
	if !rootExists || !dirExists {
		return entry.Argv, lexicalDir, nil
	}
	reader := checkenv.NewWorktreeReader(rootReal)
	// Provable lock and manifest, in this exact directory: a root pnpm
	// declaration or an ancestor lockfile never stands in for it. The
	// shared worktree reader bounds every read and refuses paths whose
	// symlink resolution escapes the copy.
	lockData, hasLock := readCurrentLock(ctx, reader, rootReal, realDir)
	if !hasLock {
		return entry.Argv, lexicalDir, nil
	}
	if !worktreeRegularFileReadsComplete(ctx, reader, rootReal, realDir, "package.json") {
		return entry.Argv, lexicalDir, nil
	}
	current, ok := parseCurrentLock(lockData)
	if !ok {
		return entry.Argv, lexicalDir, nil
	}
	if len(current) == 0 {
		// Nothing is locked to install; there is no dependency tree to
		// restore and no automatic install to run.
		return entry.Argv, lexicalDir, nil
	}
	if !lockPathsContained(realDir, rootReal, current) {
		return entry.Argv, lexicalDir, nil
	}
	if projectNPMConfigUnsafe(ctx, reader, rootReal, realDir) {
		return entry.Argv, lexicalDir, nil
	}
	safeNodeModules, nodeModulesPresent := nodeModulesDirectorySafe(realDir)
	if !safeNodeModules {
		return entry.Argv, lexicalDir, nil
	}
	var installed lockTree
	known := false
	if nodeModulesPresent {
		installedData, ok := readInstalledRecord(ctx, reader, rootReal, realDir)
		if ok {
			installed, known = parseInstalledLock(installedData)
		}
	}
	if known && lockPathsContained(realDir, rootReal, installed) &&
		installedProvesCurrentLock(realDir, rootReal, current, installed) {
		return entry.Argv, lexicalDir, nil
	}
	return append([]string{}, restoreArgv...), lexicalDir, nil
}

// readCurrentLock reads the npm lockfile governing dir, the copy's own
// current lock. npm-shrinkwrap.json takes priority over package-lock.json
// exactly as npm's Arborist Shrinkwrap#filenameSet/load order does; the
// file is never discovered from ancestor or sibling directories.
func readCurrentLock(ctx context.Context, reader checkenv.Reader, rootReal, realDir string) ([]byte, bool) {
	for _, name := range []string{"npm-shrinkwrap.json", "package-lock.json"} {
		full := lockedJoin(realDir, name)
		present, presentErr := lockedPathPresent(full)
		if presentErr != nil {
			return nil, false
		}
		if !present {
			continue
		}
		data, err := readWorktreeFile(ctx, reader, rootReal, full)
		if err != nil {
			// The higher-priority lock exists but cannot be safely read
			// in full: do not fall back to a lower-priority file and do
			// not plan an automatic install from an unverified lock.
			return nil, false
		}
		return data, true
	}
	return nil, false
}

// readInstalledRecord reads the copy's own npm install record through the
// shared bounded reader. A symlink escape, FIFO, oversized or missing
// record is never followed or trusted; the caller treats it as unknown
// install state.
func readInstalledRecord(ctx context.Context, reader checkenv.Reader, rootReal, realDir string) ([]byte, bool) {
	full := lockedJoin(realDir, "node_modules", ".package-lock.json")
	data, err := readWorktreeFile(ctx, reader, rootReal, full)
	if err != nil {
		return nil, false
	}
	return data, true
}

// lockedPathPresent reports whether path itself exists (Lstat, so a
// symlink or FIFO counts as present and is then refused by the safe read
// rather than silently falling through to another lockfile). A non-ENOENT
// stat failure is an error, never an absent lockfile.
func lockedPathPresent(path string) (bool, error) {
	_, err := lockedLstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// worktreeRegularFileReadsComplete verifies that full is a complete,
// regular, in-worktree file served by the shared bounded reader without
// trusting or exposing its content. Missing, truncated, symlink-escaping
// or non-regular files fail the check.
func worktreeRegularFileReadsComplete(ctx context.Context, reader checkenv.Reader, rootReal, realDir, name string) bool {
	full := lockedJoin(realDir, name)
	_, err := readWorktreeFile(ctx, reader, rootReal, full)
	return err == nil
}
