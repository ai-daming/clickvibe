package node

// Runtime resource recovery for unattended operation. A team that ended
// abnormally — a killed process, a machine crash — leaves its claim
// directory behind: private checkouts, scratch space and, worst, stray
// member model processes that would keep burning quota forever. The
// runner's main loop reclaims these periodically, and every reclamation
// decision rests on facts checked in order: the directory is a claim this
// system created (the drain's 48-hex format — anything else in the runtime
// root is foreign state), its spool lock is a regular file and free (held
// for the whole team's life and inherited across hot upgrades, so a held
// lock always means a live team whose workspace is never touched), the
// directory is past the grace bound (a team still starting up can never
// race the sweep), no unarchived pending events remain (the drain owns
// them: a restart or an upload failure must not lose spooled log events),
// and every recorded stray session group could be checked and terminated.
// Cleanup failures are reported per entry as bounded, redacted notes —
// the claim name itself is a credential and never appears — and never
// block claiming or delivery.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const defSweepAfter = 30 * time.Minute

func sweepGrace(c Config) time.Duration {
	if c.SweepAfterSeconds <= 0 {
		return defSweepAfter
	}
	return time.Duration(c.SweepAfterSeconds) * time.Second
}

// claimLabel renders a claim directory for diagnostics without disclosing
// the claim itself: the name is the credential the Server authenticates,
// so only a short prefix survives, bounded and non-reversible.
func claimLabel(name string) string {
	const keep = 4
	if len(name) <= keep {
		return "claim#" + strings.Repeat("*", len(name))
	}
	return "claim#" + name[:keep] + "…"
}

// sweepNote renders one bounded, redacted failure line for the note
// channel: every occurrence of the claim directory's path in the final
// text — including the ones an error's own *PathError carries — is replaced
// by the claim's label, and the claim's own name is replaced too: a path
// can reach the text under another equivalent prefix (macOS reports /var
// paths as /private/var across the symlink), and the claim name itself is
// the credential. The text stays on one line.
func sweepNote(dir, label, format string, args ...any) string {
	msg := strings.ReplaceAll(fmt.Sprintf(format, args...), dir, label)
	msg = strings.ReplaceAll(msg, filepath.Base(dir), label)
	// p.Diagnostic both redacts credential-shaped text and collapses the
	// text onto one bounded line, so a multi-line git or *PathError cause
	// stays one queryable line.
	return p.Diagnostic(msg)
}

// sweepRuntime reclaims the runtime's dead claims once. now is injectable
// for tests; note receives one bounded, redacted line per failure and per
// reclamation, so a successful cleanup is queryable too.
func sweepRuntime(c Config, now time.Time, note func(string)) {
	sweepRuntimeWith(c, now, note, os.RemoveAll)
}

// sweepRuntimeWith is sweepRuntime with the tree remover injected, so the
// one-delete-failure recovery path is testable without relying on
// permission bits and without touching any shared variable: the same
// remove function is handed down to both the normal and the residue
// reclamation paths.
func sweepRuntimeWith(c Config, now time.Time, note func(string), remove func(string) error) {
	entries, err := os.ReadDir(c.Runtime)
	if err != nil {
		note(p.Diagnostic(err.Error()))
		return
	}
	grace := sweepGrace(c)
	for _, e := range entries {
		if !e.IsDir() || !validClaimName(e.Name()) {
			continue // lock files, team markers, logs and foreign dirs are never swept
		}
		dir := filepath.Join(c.Runtime, e.Name())
		label := claimLabel(e.Name())
		// Only a claim carrying its own spool lock is a candidate at all,
		// and the lock must be a regular file: a symlink is not this
		// system's state and is left alone.
		spool := filepath.Join(dir, "spool.lock")
		fi, err := os.Lstat(spool)
		if errors.Is(err, os.ErrNotExist) {
			// No spool lock: not a claim with a live lock, so nothing here
			// is ours unless it is pure read-only Go module cache residue
			// from an earlier interrupted reclamation.
			sweepResidue(dir, label, now, grace, note, remove)
			continue
		}
		if err != nil {
			note(sweepNote(dir, label, "spool lock of %s unreadable, keeping the directory: %v", label, err))
			continue
		}
		if !fi.Mode().IsRegular() {
			note(sweepNote(dir, label, "spool lock of %s is not a regular file, keeping the directory", label))
			continue
		}
		info, err := e.Info()
		if err != nil {
			note(sweepNote(dir, label, "stat %s: %v", label, err))
			continue
		}
		// A starting team creates its directory and takes the spool lock
		// within milliseconds; the grace bound makes a startup race
		// impossible instead of merely unlikely.
		if now.Sub(info.ModTime()) < grace {
			continue
		}
		lock, err := Lock(spool)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			continue // a live team — its workspace survives hot upgrades
		}
		if err != nil {
			note(sweepNote(dir, label, "lock %s: %v", label, err))
			continue
		}
		// The lock is ours: no team process owns this claim anymore. The
		// orphans are reclaimed first, independently of what the drain
		// still holds: stray member sessions are terminated and dead
		// integrate registrations released even when unarchived pending
		// events keep the directory itself for another sweep.
		if err := reapSessions(dir, killGroup, label, note); err != nil {
			lock.Close()
			note(sweepNote(dir, label, "%s", err))
			continue
		}
		if err := releaseIntegrations(dir, label); err != nil {
			lock.Close()
			note(sweepNote(dir, label, "%s", err))
			continue
		}
		// Unarchived pending events outlive the team: the drain owns them,
		// and a restart or an upload failure must not lose spooled log
		// events to the sweep. The directory listing decides, so an I/O
		// failure keeps the claim instead of silently reading as "no
		// pending".
		inside, err := os.ReadDir(dir)
		if err != nil {
			lock.Close()
			note(sweepNote(dir, label, "entries of %s unreadable, keeping the directory: %v", label, err))
			continue
		}
		pending := false
		for _, de := range inside {
			if strings.HasPrefix(de.Name(), "pending-") && strings.HasSuffix(de.Name(), ".json") {
				pending = true
				break
			}
		}
		if pending {
			lock.Close()
			continue // unarchived events first; a later sweep reclaims the rest
		}
		if err := reclaimClaim(dir, remove); err != nil {
			note(sweepNote(dir, label, "reclaim %s: %v", label, err))
		} else {
			note(fmt.Sprintf("reclaimed %s", label))
		}
		lock.Close()
	}
}

// releaseIntegrations releases every integrate scratch worktree directly
// inside a dead claim directory: the worktree's .git file and the repo-side
// registration must confirm each other — unique, bidirectional ownership —
// before git worktree remove touches the project repo. Unknown layouts,
// foreign registrations and git refusals (a busy or locked repo) are safe
// degradations: the caller keeps the directory, never a repo-wide prune.
func releaseIntegrations(dir, label string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "integrate-") {
			continue
		}
		wt := filepath.Join(dir, e.Name())
		repo, err := worktreeOwner(wt)
		if err != nil {
			return fmt.Errorf("worktree %s of %s unverifiable, keeping the directory: %v", e.Name(), label, err)
		}
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		out, err := exec.CommandContext(cctx, "git", "-C", repo, "worktree", "remove", "--force", wt).CombinedOutput()
		cancel()
		if err != nil {
			return fmt.Errorf("worktree remove for %s of %s failed, keeping the directory: %s", e.Name(), label, p.Diagnostic(oneLineBytes(out)))
		}
	}
	return nil
}

// worktreeOwner verifies the bidirectional registration of a git worktree
// and returns the owning repository: the worktree's .git file names the
// registration directory inside the repo's .git, and that registration's
// gitdir file names exactly this worktree's .git file. Anything else is not
// safely owned.
func worktreeOwner(wt string) (string, error) {
	data, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(string(data))
	gitdir, ok := strings.CutPrefix(line, "gitdir: ")
	if !ok {
		return "", errors.New("not a linked worktree")
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		return "", errors.New("relative registration path")
	}
	back, err := os.ReadFile(filepath.Join(gitdir, "gitdir"))
	if err != nil {
		return "", err
	}
	// Both sides resolve symlinks first: the same worktree can be reached
	// through different path prefixes (/var vs /private/var), and git
	// stores the resolved form.
	want, err := filepath.EvalSymlinks(filepath.Join(wt, ".git"))
	if err != nil {
		return "", err
	}
	pointed, err := filepath.EvalSymlinks(strings.TrimSpace(string(back)))
	if err != nil {
		return "", err
	}
	if pointed != want {
		return "", errors.New("registration points elsewhere")
	}
	// gitdir is <repo>/.git/worktrees/<name>: three levels below the repo.
	repo := filepath.Dir(filepath.Dir(filepath.Dir(gitdir)))
	if repo == "" || repo == string(filepath.Separator) {
		return "", errors.New("unusable registration path")
	}
	return repo, nil
}

func oneLineBytes(b []byte) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, string(b))
}

// killGroup terminates one recorded process group; a variable only so the
// failure path is testable.
var killGroup = func(pgid int) error {
	return syscall.Kill(-pgid, syscall.SIGKILL)
}

// reapSessions kills the recorded member process groups of a dead team:
// only groups that are still alive and whose process start marker still
// matches the record — a reused pid is never mistaken for the stray
// session. The record file must be a regular file and fully parsable: a
// torn or corrupted line means a stray group may exist that cannot be
// checked, so the caller keeps the directory. A group that is alive but
// whose start marker cannot be read — the recorded leader exited while
// group members still run, or ps itself failed — is reported as
// unverifiable and keeps the directory too; it is never silently passed
// for an exited one. A missing record file means nothing was recorded.
func reapSessions(dir string, kill func(int) error, label string, note func(string)) error {
	path := filepath.Join(dir, p.SessionsFile)
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("session log of %s unreadable, keeping the directory: %v", label, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("session log of %s is not a regular file, keeping the directory", label)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("session log of %s unreadable, keeping the directory: %v", label, err)
	}
	recs := p.ParseSessionRecords(data)
	if got := countRecordLines(data); got != len(recs) {
		return fmt.Errorf("session log of %s holds %d unparsable records, keeping the directory", label, got-len(recs))
	}
	var failed []string
	for _, rec := range recs {
		if !groupAlive(rec.Pgid) {
			continue
		}
		start, err := p.ProcessStart(rec.Pgid)
		if err != nil {
			failed = append(failed, fmt.Sprintf("session group %d of %s unverifiable, keeping the directory: %v", rec.Pgid, label, p.Diagnostic(err.Error())))
			continue
		}
		if start != rec.Started {
			continue // died meanwhile, or the pid now belongs to another process
		}
		if err := kill(rec.Pgid); err != nil {
			// The stray could not be terminated: nothing may keep running
			// inside a directory about to disappear, so the caller keeps it.
			failed = append(failed, fmt.Sprintf("terminate stray session group %d of %s: %v", rec.Pgid, label, err))
			continue
		}
		note(fmt.Sprintf("terminated stray session group %d of %s", rec.Pgid, label))
	}
	if len(failed) == 0 {
		return nil
	}
	// One bounded, single-line failure even when several groups failed: the
	// note channel carries one line per report.
	return errors.New(strings.Join(failed, "; "))
}

// countRecordLines counts the non-empty lines a session record file holds,
// so the sweep can tell a parsable record file from a torn or corrupted
// one: every non-empty line must have parsed, or a stray group may hide in
// the line nobody could read.
func countRecordLines(data []byte) int {
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func groupAlive(pgid int) bool {
	err := syscall.Kill(-pgid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
