package server

// Safe worktree-registration maintenance, split from the round logic in
// git_maintenance.go by responsibility.
//
// A Team integrate registration is removed only when every fact it rests
// on is re-verified from the registration itself, the trusted origin
// record and the delivered decision refs: the real Team scratch layout
// ending exactly in /.git, a really absent working directory (a dangling
// symlink is presence), a detached HEAD merged into the protected
// baseline, an intact commondir, no staged index entries, no undelivered
// reflog commit, no lock, and no live lease. The removal goes through
// `git worktree remove --`, which re-validates the registration and
// refuses anything uncertain; a refusal is a counted failure, never a
// success. Nothing else is touched — no blanket prune, no admin-dir
// deletion, no escape through a symlinked objects or pack directory.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/fileopen"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// regReadLimit caps every registration metadata read: these files
// are pointers and SHAs, never content stores.
const regReadLimit = 4096

// errLayout marks a repository layout that must not be maintained.
var errLayout = errors.New("git maintenance: repository layout escapes its git dir")

// readRegFile reads one registration metadata file without following
// symlinks and without blocking on special files: O_NOFOLLOW rejects a
// symlinked pointer, O_NONBLOCK plus a regular-file check rejects a FIFO
// or device, and the read is capped so a huge file can never stall the
// round. Any non-regular or unreadable state is an error — never
// "absent", never "safe".
func readRegFile(path string) ([]byte, error) {
	return readRegFileLimit(path, regReadLimit)
}

// readRegFileLimit is readRegFile with an explicit byte cap: registration
// metadata stays at 4 KiB, the aggregated maintenance report may grow to
// hold every managed project. The regular-file check and the
// single-descriptor ownership rules are identical: a final symlinked path
// is never followed, a FIFO or device is rejected, and any non-regular or
// unreadable state is an error — never "absent", never "safe", never
// "empty".
func readRegFileLimit(path string, limit int64) ([]byte, error) {
	// One owner for the descriptor: fileopen yields the only *os.File
	// and its Close is the single Close. Wrapping a raw fd that syscall
	// also closes makes the Go runtime close a reused descriptor, which
	// corrupts concurrent Git subprocess pipes and deadlocks rounds.
	f, err := fileopen.ReadNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeType != 0 {
		return nil, fmt.Errorf("not a regular file")
	}
	// The fd is owned by f alone: one Close, never a syscall.Close on the
	// same descriptor.
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("file exceeds %d bytes", limit)
	}
	return data, nil
}

// removeStaleWorktreeRegistrations drops only the registrations that
// carry the Team's real integrate layout, bind through a trusted origin
// record to this project and a fully delivered issue, point at a
// directory that is really gone, hold a detached HEAD already merged
// into the current baseline, and are unlocked. Removal goes through
// `git worktree remove --` on that one path: Git re-validates the
// registration and refuses anything uncertain, and no other registration
// is touched, and the removal itself is project-idle-only: any live
// lease on the project defers every registration removal to the idle
// follow-up round. It returns the measured freed bytes, the redacted
// reason notes, and whether Git refused a removal (a counted failure).
func (s *Server) removeStaleWorktreeRegistrations(ctx context.Context, pr p.Project, name string, evidence gitEvidenceSet, baseTip, realGitDir string, allow bool) (int64, []string, bool, error) {
	admin := filepath.Join(realGitDir, "worktrees")
	entries, err := os.ReadDir(admin)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil, false, nil
		}
		return 0, nil, false, err
	}
	var notes []string
	var freed int64
	var refused bool
	for _, e := range entries {
		if !e.IsDir() {
			// A symlinked admin entry never resolves into a candidate.
			continue
		}
		entryPath := filepath.Join(admin, e.Name())
		kept := func(cause string) {
			notes = append(notes, "kept worktree registration: "+cause)
		}
		// The admin entry itself must resolve to itself: no symlink
		// escapes the worktrees directory.
		if resolved, err := filepath.EvalSymlinks(entryPath); err != nil || resolved != entryPath {
			kept("registration path untrusted")
			continue
		}
		raw, err := readRegFile(filepath.Join(entryPath, "gitdir"))
		if err != nil {
			kept("registration unreadable")
			continue
		}
		pointer := strings.TrimSpace(string(raw))
		sep := string(os.PathSeparator)
		// The pointer must end exactly in /.git: a rewritten or mangled
		// pointer never authorizes a removal.
		if !strings.HasSuffix(pointer, sep+".git") {
			kept("unrecognized worktree path")
			continue
		}
		wtPath := strings.TrimSuffix(pointer, sep+".git")
		// The path must be the Team's own claim layout, absolute, and
		// free of traversal segments; anything else proves nothing.
		m := gitClaimWorktree.FindStringSubmatch(filepath.ToSlash(wtPath))
		if m == nil || !filepath.IsAbs(wtPath) || filepath.Clean(wtPath) != wtPath || strings.Contains(wtPath, "..") {
			kept("unrecognized worktree path")
			continue
		}
		claim := m[1]
		// The registration's admin name is the real basename of the
		// worktree directory it was created for. A pointer that names a
		// directory of another basename is tampered evidence: refuse the
		// processing, count the anomaly, keep the registration.
		if e.Name() != filepath.Base(wtPath) {
			refused = true
			kept("registration does not match its recorded path: removal refused")
			continue
		}
		// Lstat, never Stat: a dangling symlink means the path still
		// exists and must not be treated as an absent directory.
		if _, err := os.Lstat(wtPath); err == nil {
			kept("working directory exists")
			continue
		} else if !os.IsNotExist(err) {
			kept("working directory unavailable")
			continue
		}
		head, err := readRegFile(filepath.Join(entryPath, "HEAD"))
		if err != nil || strings.HasPrefix(strings.TrimSpace(string(head)), "ref:") {
			kept("worktree HEAD not detached")
			continue
		}
		wtHead := strings.TrimSpace(string(head))
		if shaOK := len(wtHead) == 40 && strings.Trim(wtHead, "0123456789abcdef") == ""; !shaOK {
			kept("worktree HEAD unreadable")
			continue
		}
		if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", wtHead+"^{commit}", baseTip+"^{commit}"); err != nil {
			kept("worktree HEAD not merged into the baseline")
			continue
		}
		// The commondir pointer must resolve back to this repository's
		// real git dir; anything else is a corrupted or foreign entry.
		common, err := readRegFile(filepath.Join(entryPath, "commondir"))
		if err != nil {
			kept("registration corrupted")
			continue
		}
		commonPath := strings.TrimSpace(string(common))
		if !filepath.IsAbs(commonPath) {
			commonPath = filepath.Join(entryPath, commonPath)
		}
		if resolved, err := filepath.EvalSymlinks(commonPath); err != nil || resolved != realGitDir {
			kept("registration corrupted")
			continue
		}
		// Lstat, never Stat: a symlinked locked marker is as live as a
		// real lock, and any state that is not provably absent is a lock.
		if _, err := os.Lstat(filepath.Join(entryPath, "locked")); err == nil || !os.IsNotExist(err) {
			kept("registration locked")
			continue
		}
		// A pending Git operation inside the registration — index.lock or
		// HEAD.lock — may hold undelivered state mid-write. Lstat only: a
		// symlinked lock or any non-ENOENT state is as live as a real lock,
		// and the registration is kept and clearly reported.
		locked := false
		for _, lock := range []string{"index.lock", "HEAD.lock"} {
			if _, err := os.Lstat(filepath.Join(entryPath, lock)); err == nil || !os.IsNotExist(err) {
				kept(lock + " present")
				locked = true
				break
			}
		}
		if locked {
			continue
		}
		// A per-worktree index with staged entries may hold undelivered
		// work: only an index identical to the recorded HEAD proves
		// nothing is staged.
		if _, err := os.Lstat(filepath.Join(entryPath, "index")); err == nil || !os.IsNotExist(err) {
			dirty, err := stagedEntries(ctx, realGitDir, filepath.Join(entryPath, "index"), wtHead)
			if err != nil || dirty {
				kept("worktree index holds staged entries")
				continue
			}
		}
		// PLACEHOLDER-NOT-USED
		if undeliveredReflog(ctx, pr, entryPath, baseTip) {
			kept("worktree reflog holds an undelivered commit")
			continue
		}
		ob, err := readRegFile(filepath.Join(s.root, "origins", hash(claim)))
		if err != nil {
			kept("claim origin unknown")
			continue
		}
		var o origin
		if json.Unmarshal(ob, &o) != nil {
			kept("claim origin unreadable")
			continue
		}
		if o.Project != name {
			kept("claim origin names another project")
			continue
		}
		ev, ok := evidence.byIssue[o.Issue]
		if !ok || ev.branch == "" {
			kept("no delivered record for the registered origin")
			continue
		}
		if !allow {
			kept("active lease")
			continue
		}
		if ctx.Err() != nil {
			kept("maintenance budget exhausted")
			continue
		}
		// Re-check the path immediately before Git touches it: the
		// removal really deletes a directory that reappears, and any
		// state that is not provably absent stops the removal.
		if _, err := os.Lstat(wtPath); err == nil {
			kept("working directory exists")
			continue
		} else if !os.IsNotExist(err) {
			kept("working directory unavailable")
			continue
		}
		size := dirSize(entryPath)
		if _, err := git(ctx, pr.Path, nil, "worktree", "remove", "--", wtPath); err != nil {
			refused = true
			kept("git refused the removal")
			continue
		}
		freed += size
		notes = append(notes, "removed stale worktree registration")
	}
	return freed, notes, refused, nil
}

// stagedEntries reports whether a worktree index differs from the
// commit the registration's detached HEAD records, read through git
// with the index file pinned. Unlike listing the index, this compares
// the staged tree against the recorded tip, so an index full of
// already-committed tracked files stays safe to clean while any real
// staged change keeps the registration. An unreadable index is an
// error: the caller keeps the registration.
func stagedEntries(ctx context.Context, gitDir, index, wtHead string) (bool, error) {
	if info, err := os.Lstat(index); err != nil || !info.Mode().IsRegular() {
		return true, fmt.Errorf("worktree index not a regular file")
	}
	c := exec.CommandContext(ctx, "git", "-C", gitDir, "diff", "--cached", "--quiet", wtHead, "--")
	c.Env = append(os.Environ(), "GIT_INDEX_FILE="+index)
	var diag bytes.Buffer
	c.Stderr = &diag
	err := c.Run()
	if err == nil {
		return false, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil // the index differs from the recorded tip
	}
	return true, fmt.Errorf("git diff --cached: %w (%s)", err, Safe(errors.New(diag.String())))
}

// undeliveredReflog reports whether a registration's per-worktree reflog
// records any commit that the protected baseline does not carry, at
// either end of any entry. A line whose old/new SHAs are not two valid
// 40-hex values — insufficient fields, a truncated or malformed SHA — is
// a damaged reflog and keeps the registration; only the all-zero initial
// placeholder escapes the baseline check. Every metadata file is read
// without following symlinks and as a regular file: a symlinked, special
// or unreadable reflog is undelivered by definition.
func undeliveredReflog(ctx context.Context, pr p.Project, entryPath, baseTip string) bool {
	logs := filepath.Join(entryPath, "logs")
	fi, err := os.Lstat(logs)
	if err != nil {
		if os.IsNotExist(err) {
			return false // no reflog at all holds nothing
		}
		return true
	}
	if !fi.IsDir() {
		// A symlinked or special reflog directory is undelivered by
		// definition: it keeps the registration.
		return true
	}
	entries, err := os.ReadDir(logs)
	if err != nil {
		return true
	}
	isHex := func(s string) bool { return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == "" }
	isZero := func(s string) bool { return strings.Trim(s, "0") == "" }
	for _, e := range entries {
		data, err := readRegFile(filepath.Join(logs, e.Name()))
		if err != nil {
			return true // unreadable reflog: never treat it as empty
		}
		for _, line := range strings.Split(string(data), "\n") {
			// Only a truly empty line carries nothing. A whitespace-only
			// line has no fields and is a damaged line, never an empty one.
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return true // an insufficient-field line is malformed, never empty
			}
			for _, sha := range fields[:2] {
				// A truncated or otherwise malformed SHA means the reflog
				// cannot prove nothing is undelivered: the registration
				// is kept. Only the all-zero initial placeholder is
				// allowed without a baseline check; any real SHA must sit
				// inside the protected baseline's history.
				if !isHex(sha) {
					return true
				}
				if isZero(sha) {
					continue
				}
				if _, err := git(ctx, pr.Path, nil, "merge-base", "--is-ancestor", sha+"^{commit}", baseTip+"^{commit}"); err != nil {
					return true
				}
			}
		}
	}
	return false
}
