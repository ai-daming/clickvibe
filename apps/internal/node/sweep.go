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
// An unarchived per-launch journal of a dead claim is not left leaking
// forever either: under the claim's own spool lock the sweep drives the
// team's own recovery engine to hand the spooled native evidence off —
// bytes already on disk only, the CLI never re-run — because a re-dispatch
// mints a new claim, so no resumption would ever recover the old claim's
// spools. Cleanup failures are reported per entry as bounded, redacted notes —
// the claim name itself is a credential and never appears — and never
// block claiming or delivery.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const defSweepAfter = 30 * time.Minute

// teamLockIdleAfter bounds how long an unheld team lock (a slot whose
// team has been gone this long) may sit in the runtime root.
const teamLockIdleAfter = 30 * 24 * time.Hour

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
	sweepRuntimeWith(c, now, note, removeClaimTree)
}

// sweepRuntimeWith is sweepRuntime with the tree remover injected, so the
// one-delete-failure recovery path is testable without relying on
// permission bits and without touching any shared variable: the same
// remove function is handed down to both the normal and the residue
// reclamation paths.
func sweepRuntimeWith(c Config, now time.Time, note func(string), remove func(string) error) {
	sweepRuntimeFacts(c, now, note, remove)
}

// spoolJournalEvent durably spools one recovery event into the claim
// directory's pending store, under a name unique even for two events
// written within the same nanosecond. A crash mid-write leaves provable
// residue the sweep reclaims, never a half-written event; the pending
// files themselves keep the claim until the drain has delivered them.
func spoolJournalEvent(dir string, ev p.Event) error {
	if ev.Time == "" {
		ev.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if ev.Session == "" {
		ev.Session = p.RunSession(filepath.Base(dir))
	}
	nano := time.Now().UnixNano()
	for i := 0; ; i++ {
		path := filepath.Join(dir, fmt.Sprintf("pending-%020d.json", nano+int64(i)))
		if _, err := os.Lstat(path); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return store(path, ev)
	}
}

// journalHandoffTimeout bounds one sweep round's journal recovery: an
// unreadable or slow spool keeps the claim for the next sweep
// instead of holding the sweep goroutine indefinitely.
const journalHandoffTimeout = 5 * time.Minute

// Recover dead Team journals under the same spool lock as the drain.
func sweepJournalHandoff(c Config, dir, label string, note func(string)) bool {
	ctx, cancel := context.WithTimeout(context.Background(), journalHandoffTimeout)
	defer cancel()
	publisher := c.journalPublisher
	if publisher == nil {
		publisher = func(ctx context.Context, ev p.Event, src io.Reader, known string) (string, error) {
			return spoolArtifact(ctx, dir, ev, src, known)
		}
	}
	team.RecoverClaimSpools(ctx, dir, publisher, func(_ context.Context, ev p.Event) error {
		return spoolJournalEvent(dir, ev)
	}, func(_, text string) { note(text) })
	if still, err := journalUnarchived(dir); err != nil {
		note(sweepNote(dir, label, "journal of %s unreadable after the handoff attempt, keeping the directory: %v", label, err))
		return false
	} else if still {
		return false // the engine's own notes name the spools kept
	}
	note("handed off " + label + " journal spool(s) to the claim upload queue")
	return true
}

// sweepRuntimeFacts is sweepRuntime with the round's structured outcome:
// failed is true when any reclamation this round failed — one failed
// round per failing sweep, however many individual failures it held;
// rec is the round's reclaim fact: Happened when the round reclaimed
// something, Known only when every reclaimed tree's freed byte count was
// fully measurable — a tree still sharing an inode with a kept directory
// frees an unknowable amount, and the fact stays unknown instead of
// inventing a number.
func sweepRuntimeFacts(c Config, now time.Time, note func(string), remove func(string) error) (failed bool, lastFail string, rec roundReclaim) {
	// Every reclamation failure marks the round once, at its own call
	// site — never derived from note text afterwards.
	noteFailRaw := func(format string, args ...any) {
		failed = true
		line := p.Diagnostic(fmt.Sprintf(format, args...))
		lastFail = line
		note(line)
	}
	// merge folds one reclaimed tree into the round's reclaim fact. The
	// freed amount is known only when every reclaimed tree's measurement
	// was complete — one unknowable tree, visited before or after any
	// other, keeps the whole round's freed fact unknown, never a partial
	// guess.
	rec.Known = true
	merge := func(bytes int64, known bool) {
		rec.Happened = true
		if !known {
			rec.Known = false
		} else if rec.Known {
			rec.Bytes += bytes
		}
	}
	entries, err := os.ReadDir(c.Runtime)
	if err != nil {
		noteFailRaw("%v", err)
		return failed, lastFail, roundReclaim{}
	}
	for _, e := range entries {
		if !e.IsDir() || !validClaimName(e.Name()) {
			continue // lock files, team markers, logs and foreign dirs are never swept
		}
		dir := filepath.Join(c.Runtime, e.Name())
		res := reclaimClaimOnce(c, dir, e.Name(), now, note, remove, false)
		if res.failed {
			failed = true
			lastFail = res.lastFail
		}
		if res.reclaimed {
			merge(res.bytes, res.measured)
		}
	}
	// Sealed temporary Team diagnostics are reclaimed strictly after their
	// 30-day retention, with the same round accounting as claim trees.
	sweepTeamDiagnostics(c, now, note, func(line string) {
		failed = true
		lastFail = "reclaim failed"
		note(line)
	}, merge, remove)
	// The idle-team-lock reclaimer only ever reports failures itself — its
	// success line is emitted here — so every note it produces is a failed
	// reclamation of this round. The slot locks themselves are empty
	// files: their release adds no bytes and no measurement either way.
	lockFailed := false
	if n := sweepIdleTeamLocks(c.Runtime, entries, now, func(msg string) {
		lockFailed = true
		note(msg)
	}, openSlotFile); n > 0 {
		failed = failed || lockFailed
		rec.Happened = true
		note(fmt.Sprintf("reclaimed %d idle team lock(s)", n))
	} else {
		failed = failed || lockFailed
	}
	return failed, lastFail, rec
}

// reclaimOwnClaim is the normal-exit recovery path: after a Team process
// ended normally and its parent Runner observed that exit (cmd.Wait
// success while still serving), or a one-shot run returned cleanly, the
// parent applies the periodic sweep's per-claim checks — spool lock,
// stray sessions, failure scenes, unarchived events, artifact and
// team-diagnostics confirmation — to just its own claim, bypassing only
// the startup grace bound, because the end of this team was observed
// first-hand. An unconfirmed archive, a pending diagnostic or any
// unverifiable fact keeps the whole directory and its originals for the
// drain and the periodic sweep, exactly as before; other claims, personal
// caches, installed toolchains and shared caches are never touched.
func reclaimOwnClaim(c Config, claim string) {
	if !validClaimName(claim) {
		return // not a Server-minted claim name: only the sweep may judge it
	}
	dir := filepath.Join(c.Runtime, claim)
	// Only a real directory is this system's claim state: a symlink (to a
	// directory or anything else) or a missing path is foreign state that
	// only the sweep may judge, and the exit path must never follow the
	// link to reclamation actions against its target.
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return
	}
	// Serve and Child already installed c.diagnostics; the diagnostics
	// checks inside reclaimClaimOnce run unchanged.
	reclaimClaimOnce(c, dir, claim, time.Now(), func(line string) {
		slog.Info("exit reclaim", "session", p.RunSession(claim), "detail", line)
	}, removeClaimTree, true)
}

// claimReclaim is one claim's structured reclamation outcome: reclaimed
// reports whether the workspace tree was removed, bytes and measured the
// freed amount (measured false leaves the fact unknown), failed and
// lastFail carry the failure in the same bounded, redacted form the
// periodic sweep reports.
type claimReclaim struct {
	reclaimed bool
	bytes     int64
	measured  bool
	failed    bool
	lastFail  string
}

// reclaimClaimOnce applies every existing reclamation check to one claim
// directory once and reports the outcome. skipGrace bypasses only the
// startup grace bound — the normal-exit path calls this for the very
// claim whose end it just observed itself, so waiting out the bound would
// be pure delay; every other check (the spool lock, stray sessions,
// failure scenes, unarchived pending events and journals, artifact
// copies, pending diagnostics, sealed diagnostics) runs unchanged, and
// any unconfirmed fact keeps the whole directory and its originals.
func reclaimClaimOnce(c Config, dir, name string, now time.Time, note func(string), remove func(string) error, skipGrace bool) claimReclaim {
	var out claimReclaim
	label := claimLabel(name)
	// Only a claim carrying its own spool lock is a candidate at all,
	// and the lock must be a regular file: a symlink is not this
	// system's state and is left alone.
	spool := filepath.Join(dir, "spool.lock")
	fi, err := os.Lstat(spool)
	if errors.Is(err, os.ErrNotExist) {
		// No spool lock: not a claim with a live lock, so nothing here
		// is ours unless it is pure read-only Go module cache residue
		// from an earlier interrupted reclamation. A failed residue
		// cleanup is a real failed reclamation; the log note keeps its
		// original redacted line and the structured failure carries only
		// the fixed safe classification, never the claim label or the
		// raw IO cause.
		noteFailClass := func(line string) {
			out.failed = true
			out.lastFail = "reclaim failed"
			note(line)
		}
		if freedN, measured, ok := sweepResidue(dir, label, now, sweepGrace(c), note, noteFailClass, remove); ok {
			out.reclaimed, out.bytes, out.measured = true, freedN, measured
		}
		return out
	}
	if err != nil {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "spool lock of %s unreadable, keeping the directory: %v", label, err)
		note(out.lastFail)
		return out
	}
	if !fi.Mode().IsRegular() {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "spool lock of %s is not a regular file, keeping the directory", label)
		note(out.lastFail)
		return out
	}
	info, err := os.Stat(dir)
	if err != nil {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "stat %s: %v", label, err)
		note(out.lastFail)
		return out
	}
	// A record without trustworthy time is never aged out by a bogus
	// old mtime; keep it and report the unverifiable time instead.
	if !reliableRetentionTime(info.ModTime(), now) {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "claim %s has no reliable time, keeping the directory", label)
		note(out.lastFail)
		return out
	}
	// The periodic sweep keeps the startup grace bound: a starting team
	// creates its directory and takes the spool lock within milliseconds,
	// so the bound makes a startup race impossible instead of merely
	// unlikely. The normal-exit path observed the team's end itself and
	// skips only this bound. The bound reads the claim directory's mtime:
	// a starting team writes nothing else before the lock, so the mtime
	// is the claim's birth the bound exists for.
	if !skipGrace && now.Sub(info.ModTime()) < sweepGrace(c) {
		// Recovery-retry exception: an interrupted journal handoff re-logs
		// its summary event before it retries, and that pending write
		// keeps the directory's mtime fresh — without the exception a
		// failed round would push every later sweep past this bound and
		// the spool's evidence would wait a full grace period per retry.
		// A claim with an unarchived journal spool is never a starting
		// team (a launch only journals long after the lock is taken), and
		// a live team still holds the lock below, so the bound's
		// startup-race protection keeps its meaning.
		if unarchived, jerr := journalUnarchived(dir); jerr != nil || !unarchived {
			return out
		}
	}
	lock, err := lockSweepSpool(spool)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return out // a live team — its workspace survives hot upgrades
	}
	if err != nil {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "lock %s: %v", label, err)
		note(out.lastFail)
		return out
	}
	// The lock is ours: no team process owns this claim anymore. The
	// orphans are reclaimed first, independently of what the drain
	// still holds: stray member sessions are terminated and dead
	// integrate registrations released even when unarchived pending
	// events keep the directory itself for another sweep.
	if err := reapSessions(dir, killGroup, label, note); err != nil {
		lock.Close()
		out.failed = true
		out.lastFail = sweepNote(dir, label, "%s", err)
		note(out.lastFail)
		return out
	}
	if err := releaseIntegrations(dir, label); err != nil {
		lock.Close()
		out.failed = true
		out.lastFail = sweepNote(dir, label, "%s", err)
		note(out.lastFail)
		return out
	}
	// The claim is dead, its stray sessions reaped: before anything else
	// touches the workspace, salvage every member worktree's failure
	// scene — the recoverable uncommitted diff, the worktree HEAD and
	// the session records — into the claim's own journal root. The
	// journal handoff below then carries them to the recorded artifact
	// store, so the facts stay queryable after the workspace is gone;
	// a claim whose store is not recorded keeps everything instead.
	// A capture that cannot prove itself complete — a record that failed
	// to write, an incomplete body, an unreadable worktree — fails the
	// whole reclaim closed: the originals stay and a later sweep retries
	// the capture from scratch, so a partial scene is never traded for
	// the only copy of the workspace.
	if !team.PreserveClaimScenes(dir, func(text string) {
		note(sweepNote(dir, label, "%s", text))
	}) {
		lock.Close()
		out.failed = true
		out.lastFail = sweepNote(dir, label, "scene preservation of %s incomplete, keeping the directory", label)
		note(out.lastFail)
		return out
	}
	// Unarchived pending events outlive the team: the drain owns them,
	// and a restart or an upload failure must not lose spooled log
	// events to the sweep. The directory listing decides, so an I/O
	// failure keeps the claim instead of silently reading as "no
	// pending".
	inside, err := os.ReadDir(dir)
	if err != nil {
		lock.Close()
		out.failed = true
		out.lastFail = sweepNote(dir, label, "entries of %s unreadable, keeping the directory: %v", label, err)
		note(out.lastFail)
		return out
	}
	pending := false
	if p, err := hasPendingEntry(dir); err != nil {
		// The directory listing decides, so an I/O failure keeps the claim
		// instead of silently reading as "no pending".
		out.failed = true
		out.lastFail = sweepNote(dir, label, "entries of %s unreadable, keeping the directory: %v", label, err)
		note(out.lastFail)
		lock.Close()
		return out
	} else {
		pending = p
	}
	// An unarchived per-launch journal outlives the team the same way
	// a pending event does: its native session evidence has not been
	// confirmed into the issue's original store yet, so the claim —
	// the only place the bytes exist — stays for a resumption. The
	// check runs whether or not pending events exist: a stale open
	// journal spool alongside pending events still needs its handoff
	// driven — its salvage harvests the native session source before
	// the scratch release below could take it — and a listing failure
	// reads as "unarchived" and keeps the claim.
	journalUnreadable := false
	journal, jerr := journalUnarchived(dir)
	if jerr != nil {
		out.failed = true
		out.lastFail = sweepNote(dir, label, "journal of %s unreadable, keeping the directory: %v", label, jerr)
		note(out.lastFail)
		// An unverifiable journal listing keeps the claim — its spools may
		// still exist — but not having any pending event does not excuse
		// the heavy execution-only scratch below: after all fences above
		// have run, the same proven release of tmp/, wt/ and home/ applies,
		// with the keep-all-CLI behavior covering the cli-* generations an
		// unreadable listing can no longer be judged against.
		journalUnreadable = true
	}
	// The handoff is driven whether or not pending events already exist:
	// a stale open journal alongside pending events still needs its
	// salvage — it harvests the native session source before the scratch
	// release below could take it. A failed handoff keeps the claim: the
	// recovery spools its events into the pending store and the spool
	// stays, so the recomputed facts below hold the directory for the
	// drain; a successful handoff leaves the claim only as pending as the
	// recovery events it spooled.
	if journal {
		sweepJournalHandoff(c, dir, label, note)
		// The handoff may have spooled recovery events and may have ended
		// or kept the spools: re-read the facts from disk instead of
		// trusting the listing snapshot taken before it ran. Any doubt
		// keeps the claim.
		if p, err := hasPendingEntry(dir); err != nil || p {
			pending = true
		}
		if still, err := journalUnarchived(dir); err != nil || still {
			pending = true
			journalUnreadable = journalUnreadable || err != nil
		} else {
			journal = false
		}
	}
	if pending || journalUnreadable {
		// The evidence itself — pending events and any journal spools —
		// keeps the directory for the drain, but the heavy execution-only
		// scratch around it never serves the archive: release tmp/, wt/,
		// home/ and cli-*/ now, after the orphan reap and the scene
		// preservation above have salvaged everything recoverable. Each
		// entry is attempted independently, so one undeletable path never
		// blocks the rest of the reclaimable space; the pending evidence
		// and the spool lock always stay for the drain and the next sweep.
		// A cli-* generation whose native session source an unarchived
		// spool still records — the harvest a later handoff attempt
		// performs — is evidence, not scratch: it stays until the spool's
		// own meta no longer names it (harvested and rewritten, archived,
		// or removed), while tmp/, wt/ and home/ release regardless. The
		// on-disk meta is the single authority, and it is read per
		// generation: a meta that positively identifies exactly one
		// generation keeps only that cli-* entry and releases the
		// unrelated ones. Only proven absence releases: when the journal
		// listing was unreadable, or a spool's meta is corrupt or
		// unreadable — unknown metadata may name any generation — every
		// cli-* stays. That blanket keep covers cli-* entries only: it
		// never pins tmp/, wt/ or home/, which serve the archive in no
		// case and release regardless.
		keepScratch, keepAll := journalNativeSourcesKept(dir)
		if journalUnreadable {
			keepAll = true
		}
		for _, de := range inside {
			if !de.IsDir() || !executionScratchEntry(de.Name()) {
				continue
			}
			if keepScratch[de.Name()] || (keepAll && strings.HasPrefix(de.Name(), "cli-")) {
				note(sweepNote(dir, label, "kept cli scratch generation: an unarchived journal still records its native session source"))
				continue
			}
			root := filepath.Join(dir, de.Name())
			freed, known := treeSize(root)
			if err := removeTree(root, remove); err != nil {
				out.failed = true
				out.lastFail = sweepNote(dir, label, "release %s of %s: %v", de.Name(), label, err)
				note(out.lastFail)
				continue
			}
			if !out.reclaimed {
				out.reclaimed, out.bytes, out.measured = true, 0, true
			}
			if known {
				out.bytes += freed
			} else {
				out.measured = false
			}
		}
		// Unarchived events first; the claim stays for the drain. But
		// interrupted writes of the shared atomic-save mechanism are
		// reclaimed here, under the claim's own spool lock: only
		// marked, strictly 24h-past, writer-free directories this
		// system can prove are removed; anything else keeps waiting
		// for a later sweep. A long-stuck drain therefore leaves
		// nothing behind but the events themselves.
		tempwrite.Reclaim(dir, now, func(msg string) {
			note(sweepNote(dir, label, "%s", msg))
		})
		lock.Close()
		return out // unarchived events, an unverifiable journal or native journal first; a later sweep reclaims the rest
	}
	// Local outputs are evidence until every one is proven to have the
	// same content readable in the issue's existing persistent artifact
	// store. An unconfirmed copy keeps the whole workspace (and its
	// diagnostics); a corrupt shared copy is also reported as a failed
	// verification, never silently deleted.
	status, _ := confirmClaimArtifacts(dir)
	if status == artifactCopyUnconfirmed || status == artifactCopyCorrupt {
		if status == artifactCopyCorrupt {
			out.failed = true
			out.lastFail = sweepNote(dir, label, "local artifact receipt of %s is corrupt, keeping the workspace", label)
			note(out.lastFail)
		}
		lock.Close()
		return out
	}
	if c.diagnostics != nil {
		diagnostic := NewClient(c.Server, c.diagnostics.token, name, dir)
		attempt, cancel := context.WithTimeout(context.Background(), time.Second)
		err := diagnostic.sendTeamDiagnostic(attempt)
		cancel()
		if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrRevoked) {
			lock.Close()
			out.failed = true
			out.lastFail = sweepNote(dir, label, "Team diagnostic upload remains pending")
			note(out.lastFail)
			return out
		}
	}
	// The temporary Team diagnostics are independent terminal and failure
	// facts: seal them into their managed 30-day store before the
	// workspace disappears. A failed preservation keeps the whole claim
	// for a later retry, never losing the only local copy.
	if _, err := preserveTeamDiagnostics(c, dir, name, now); err != nil {
		line := sweepNote(dir, label, "preserve team diagnostics of %s failed, keeping the directory: %v", label, err)
		line = strings.ReplaceAll(line, filepath.Join(c.Runtime, teamDiagnosticsRoot), "team diagnostics")
		line = strings.ReplaceAll(line, c.Runtime, "[runtime]")
		note(p.Diagnostic(line))
		out.failed = true
		out.lastFail = "reclaim failed"
		lock.Close()
		return out
	}
	freedN, measured := treeSize(dir)
	if err := reclaimClaim(dir, remove, lock); err != nil {
		// The note keeps the bounded, redacted line; the structured
		// failure stays the fixed safe classification.
		note(sweepNote(dir, label, "reclaim %s: %v", label, err))
		out.failed = true
		out.lastFail = "reclaim failed"
	} else {
		out.reclaimed, out.bytes, out.measured = true, freedN, measured
		if measured {
			note(fmt.Sprintf("reclaimed %s workspace: %d bytes released, reason: %s", label, freedN, claimReasonDead))
		} else {
			note(fmt.Sprintf("reclaimed %s workspace: released bytes unknown, reason: %s", label, claimReasonDead))
		}
	}
	lock.Close()
	return out
}

// treeSize measures a directory tree's deduplicated logical file size.
// The second result is false — the freed fact stays unknown — when any
// part could not be read, or when any inode in the tree is hard-linked
// beyond the tree itself: the shared bytes survive under the other name,
// so their release cannot be counted. Links fully inside the tree are
// deduplicated and counted once.
func treeSize(dir string) (int64, bool) {
	var n int64
	seen := map[string]int{}  // "dev/ino" -> links of that inode inside the tree
	nlink := map[string]int{} // the inode's total link count
	outside := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		key, links, identErr := storageIdentity(path, fi)
		if identErr != nil {
			return identErr
		}
		if key == "" {
			n += fi.Size()
			return nil
		}
		seen[key]++
		if links > 1 {
			nlink[key] = links
		}
		if seen[key] == 1 {
			n += fi.Size()
		}
		return nil
	})
	if err != nil {
		return n, false
	}
	// Only after the whole tree is read can a link count be judged: a
	// second same-inode entry may sit anywhere below the root. More links
	// than the tree holds means bytes survive under another name outside.
	for key, count := range nlink {
		if seen[key] < count {
			outside = true
			break
		}
	}
	if outside {
		return n, false
	}
	return n, true
}

// validTeamLockName reports whether a runtime-root file name is a team
// slot lock this system created: exactly 64 strictly lowercase hex
// characters plus ".team", the format teamPath mints. Uppercase spelling,
// runner.lock, spool.lock, logs
// and every foreign name fail the check and are never touched by the
// reclamation.
func validTeamLockName(name string) bool {
	if !strings.HasSuffix(name, ".team") || len(name) != 64+5 {
		return false
	}
	hexPart := strings.TrimSuffix(name, ".team")
	if strings.ToLower(hexPart) != hexPart {
		return false // uppercase spelling is not a name this system mints
	}
	_, err := hex.DecodeString(hexPart)
	return err == nil
}

// sweepIdleTeamLocks reclaims idle team slot locks: regular files of this
// exact naming scheme, strictly past teamLockIdleAfter, whose flock is
// free — no team holds the slot through its inherited descriptor, and no
// concurrent reclaimer holds it either. Everything else is kept. The
// opener is injected so failure paths are testable without permission
// bits, which root ignores.
func sweepIdleTeamLocks(root string, entries []os.DirEntry, now time.Time, note func(string), open lockOpener) int {
	reclaimed := 0
	for _, e := range entries {
		if e.IsDir() || !validTeamLockName(e.Name()) {
			continue // claim directories and every other name are handled elsewhere
		}
		path := filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil {
			note(p.Diagnostic(fmt.Sprintf("team lock stat: %v", err)))
			continue
		}
		if !info.Mode().IsRegular() {
			note(p.Diagnostic("team lock is not a regular file, keeping it"))
			continue // a symlinked name is not this system's state
		}
		if age := now.Sub(info.ModTime()); age <= teamLockIdleAfter {
			continue // strictly past the bound: exactly 30 days still waits
		}
		if reclaimIdleTeamLock(path, now, note, open) {
			reclaimed++
		}
	}
	return reclaimed
}

// reclaimIdleTeamLock removes one idle team lock and reports whether it
// was removed. The flock is the live sign: EWOULDBLOCK means a team (or
// another reclaimer) holds the slot and nothing is touched. The listing
// snapshot's age can go stale — a team may re-claim the lock and return
// it between the listing and this call — so the mtime is re-checked under
// the flock against now, and only a lock still strictly past the bound is
// touched. The cleanup side never creates: the file is opened for existing
// descriptors only, and under the lock every ownership fact is re-verified
// — the descriptor is a regular, empty, singly linked file of this user,
// still the file at the path (Lstat, so a symlink is never followed). Any
// doubt keeps the file for the next sweep; a reclaim failure never blocks
// claiming.
func reclaimIdleTeamLock(path string, now time.Time, note func(string), open lockOpener) bool {
	lock, err := open(path, os.O_RDWR|slotNoFollow, 0)
	if slotOpenBusy(err) {
		return false
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false // gone already, nothing to reclaim
		}
		note(p.Diagnostic(fmt.Sprintf("team lock open: %v", err)))
		return false
	}
	defer lock.Close()
	if err := trySlotLock(lock); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false // a live team holds its slot
		}
		note(p.Diagnostic(fmt.Sprintf("team lock flock: %v", err)))
		return false
	}
	held, err := lock.Stat()
	if err != nil {
		note(p.Diagnostic(fmt.Sprintf("team lock stat: %v", err)))
		return false
	}
	if age := now.Sub(held.ModTime()); age <= teamLockIdleAfter {
		note(p.Diagnostic("team lock was re-claimed after the sweep looked at it, keeping it"))
		return false // the idle snapshot went stale under the flock
	}
	key, links, identErr := storageIdentity(path, held)
	if !held.Mode().IsRegular() || held.Size() != 0 || identErr != nil || key == "" || links != 1 || !tempwrite.SameUserAt(path, held) {
		note(p.Diagnostic("team lock is not a plain empty file of this user, keeping it"))
		return false
	}
	fresh, err := os.Lstat(path)
	if err != nil || !os.SameFile(held, fresh) {
		note(p.Diagnostic("team lock changed under the sweep, keeping it"))
		return false
	}
	if err := removeHeldLock(path, lock); err != nil {
		note(p.Diagnostic(fmt.Sprintf("team lock remove: %v", err)))
		return false
	}
	return true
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
	path, fi, err := p.LstatSessionLog(dir)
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
		start, alive, err := probeSession(rec.Pgid, nil)
		if !alive {
			continue
		}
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

// executionScratchEntry reports whether a top-level claim-directory entry
// serves only the execution itself — the members' scratch space, private
// checkouts, home directories and per-CLI state generations — so a dead
// claim with unarchived pending evidence can release it without losing any
// archiveable byte. Every other entry is evidence and stays.
func executionScratchEntry(name string) bool {
	switch name {
	case "tmp", "wt", "home":
		return true
	}
	return strings.HasPrefix(name, "cli-")
}

// hasPendingEntry reports whether the claim directory holds at least one
// pending event file. A listing failure is reported, so the caller keeps
// the claim instead of silently reading as "none".
func hasPendingEntry(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if pendingEntry(e.Name()) {
			return true, nil
		}
	}
	return false, nil
}

// journalUnarchived reports whether a claim directory still holds at
// least one per-launch journal spool whose handoff has not reached its
// end state: a spool directory under journal/ without its archived
// marker. The listing decides — a missing journal root is simply no
// pending journal, any other read failure is reported so the caller can
// keep the claim instead of silently reading as "nothing pending".
func journalUnarchived(dir string) (bool, error) {
	entries, err := os.ReadDir(filepath.Join(dir, p.JournalRoot))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, p.JournalRoot, e.Name(), p.JournalArchivedName)); errors.Is(err, os.ErrNotExist) {
			return true, nil
		} else if err != nil {
			return false, err
		}
	}
	return false, nil
}

// journalNativeSourcesKept reports which of the claim directory's cli-*
// scratch entries at least one unarchived journal spool still records as a
// native session source that may hold uncaptured bytes — the private CLI
// state directory a later handoff attempt's salvage harvests from. The
// first result maps the generation entries to keep: the top-level cli-*
// entry a recorded source lives in (its first path component under the
// claim directory, so a recorded generation that is no longer present pins
// nothing) or the source's basename when it lives elsewhere; every other
// cli-* entry releases. Only proven absence releases: a spool whose meta no
// longer names a source (harvested and
// rewritten into the archive form, archived, removed), or whose recorded
// source provably no longer exists, is an ordinary genuine capture gap.
// Any doubt keeps every cli-* as plausible scratch: the second result
// reports that, and is set when a journal listing, archived-marker, meta
// read or parse fails, or a recorded source cannot be proven present —
// unknown, not absent. The on-disk meta is the single authority, exactly
// what the recovery engine reads.
func journalNativeSourcesKept(dir string) (kept map[string]bool, keepAll bool) {
	entries, err := os.ReadDir(filepath.Join(dir, p.JournalRoot))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	if err != nil {
		return nil, true // unknown, not absent
	}
	kept = map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		spool := filepath.Join(dir, p.JournalRoot, e.Name())
		_, archivedErr := os.Lstat(filepath.Join(spool, p.JournalArchivedName))
		if archivedErr == nil {
			continue // already ended
		}
		if !errors.Is(archivedErr, os.ErrNotExist) {
			return nil, true // unknown, not absent
		}
		b, err := os.ReadFile(filepath.Join(spool, p.JournalMetaName))
		if errors.Is(err, os.ErrNotExist) {
			continue // no identity recorded: no source to keep
		}
		if err != nil {
			return nil, true // unknown, not absent
		}
		var meta p.JournalSummary
		if json.Unmarshal(b, &meta) != nil {
			return nil, true // unknown metadata keeps the scratch it may name
		}
		if meta.NativeSource == "" {
			continue
		}
		if _, err := os.Lstat(meta.NativeSource); err == nil {
			// The meta positively identifies this one generation: keep it,
			// release every unrelated cli-* entry.
			if gen, ok := nativeGenerationIn(dir, meta.NativeSource); ok {
				kept[gen] = true
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, true // a source whose existence cannot be proven stays
		}
	}
	return kept, false
}

// nativeGenerationIn returns the top-level claim entry that names a
// recorded native session source living inside the claim directory — its
// first path component, resolver-backed so a symlinked runtime root still
// matches — so only that cli-* generation is pinned. A source outside the
// claim directory pins nothing: no claim entry, however similar its name,
// can be the recorded source.
func nativeGenerationIn(dir, source string) (string, bool) {
	source = filepath.Clean(source)
	bases := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		bases = append(bases, resolved)
	}
	for _, base := range bases {
		if base == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(base), source)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			continue
		}
		first := strings.SplitN(rel, string(filepath.Separator), 2)[0]
		if strings.HasPrefix(first, "cli-") {
			return first, true
		}
		return "", false // inside the claim, not a cli-* generation
	}
	return "", false // outside the claim: it names no claim entry
}
