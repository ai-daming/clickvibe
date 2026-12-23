package node

// Temporary Team diagnostics retention (#640). A dead claim's workspace is
// reclaimed promptly once the team is proven gone, its spool lock is free,
// stray sessions are resolved, its integrate worktrees released and no
// unarchived pending event remains. The claim's own diagnostic log and its
// bounded compressed histories are independent copies of terminal and
// failure facts, so they are not destroyed with the workspace: the sweep
// moves them into a managed per-session directory under the runtime's
// diagnostics root. Successful-only diagnostics are kept for 30 days after
// the seal time (the proof time at which the move completed — never earlier
// than the team's real terminal moment). Diagnostics carrying a key failure
// fact are kept without an eligibility time because the Runner has no
// existing readback confirmation of a durable copy; a record whose time,
// shape or content cannot be verified is kept too, never guessed into
// eligibility.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

const (
	// teamDiagnosticsRoot is a fixed sibling of the claim directories under
	// the runtime root. Its name is not a claim (not 48 hex) or a team slot
	// lock, so claim scanning never mistakes it for live team state.
	teamDiagnosticsRoot = "diagnostics"
	// teamDiagnosticsKeep is the retention of a dead team's temporary local
	// diagnostics after they have been sealed out of the workspace.
	teamDiagnosticsKeep = 30 * 24 * time.Hour
)

// Fixed, bounded preview and diagnostic reason phrases. They carry no path,
// claim key or free text and are mirrored by the Server's safe-cause list so
// the view shows the same fact the Runner recorded.
const (
	diagReasonWithin         = "temporary team diagnostics within retention"
	diagReasonPast           = "temporary team diagnostics past retention"
	diagReasonNoTime         = "temporary team diagnostics have no reliable time"
	diagReasonRootInvalid    = "team diagnostics root is not a managed directory"
	diagReasonEntryInvalid   = "team diagnostics entry is not a managed directory"
	diagReasonUnverifiable   = "team diagnostics entry is unverifiable"
	diagReasonClaimUnusable  = "team diagnostics copy is unverifiable"
	diagReasonKeyFactsKept   = "key failure facts have no confirmed durable copy"
	diagReasonContentUnknown = "team diagnostics content is unverifiable"
	// claimReasonDead marks a confirmed dead workspace as reclaimable. The
	// lockless residue reuses its existing fixed phrase.
	claimReasonDead   = "confirmed dead claim: workspace reclaimable"
	claimReasonNoTime = "claim directory has no reliable time"
)

// validSessionName reports whether name is the non-secret 32-hex session
// marker RunSession derives. Only such names are managed diagnostics roots.
func validSessionName(name string) bool {
	if len(name) != 32 {
		return false
	}
	for _, c := range name {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// teamDiagFile reports whether name is one of the diagnostics files the
// Team log writes: the live team.log or a rotated team.log.<N>.gz history.
func teamDiagFile(name string) bool {
	if name == teamLogName {
		return true
	}
	rest, ok := strings.CutPrefix(name, teamLogName+".")
	if !ok {
		return false
	}
	rest, ok = strings.CutSuffix(rest, ".gz")
	if !ok || rest == "" {
		return false
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n >= 1 && strconv.Itoa(n) == rest
}

// teamDiagRotTemp reports whether name is the Team log's own rotation
// staging file. A rotation only installs it after compression succeeds and
// leaves the live log intact until then, so an abandoned temp is redundant
// workspace residue, never a unique diagnostic copy.
func teamDiagRotTemp(name string) bool {
	return strings.HasPrefix(name, teamLogName+".rot-") && strings.HasSuffix(name, ".gz")
}

// reliableRetentionTime reports whether a recorded modification time is a
// trustworthy retention anchor: a real positive timestamp not in the future.
// Anything else keeps the record instead of guessing eligibility.
func reliableRetentionTime(mt, now time.Time) bool {
	return !mt.IsZero() && mt.Unix() > 0 && !mt.After(now.Add(5*time.Minute))
}

type teamDiagObject struct {
	name string
	path string
	size int64
	gz   bool
}

// claimDiagnostics lists the recognized Team diagnostics still inside a
// claim directory, validating every recognized file's ownership shape and
// gzip provenance before the sweep may move or delete anything. Any
// unexpected team.log* name or unsafe object is an error: the caller keeps
// the whole claim directory rather than losing or adopting foreign state.
func claimDiagnostics(dir string) (files []teamDiagObject, total int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, 0, err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, teamLogName) {
			continue
		}
		if teamDiagRotTemp(name) {
			continue // redundant rotation residue: reclaimed with workspace
		}
		if !teamDiagFile(name) {
			return nil, 0, errors.New("unrecognized team log file")
		}
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if err != nil {
			return nil, 0, err
		}
		if !fi.Mode().IsRegular() || !owned(path, fi) || !tempwrite.SameUserAt(path, fi) {
			return nil, 0, errors.New("team log file is not a managed regular file")
		}
		gz := name != teamLogName
		if gz && !gzipOurs(path) {
			return nil, 0, errors.New("team log archive lacks provenance")
		}
		files = append(files, teamDiagObject{name: name, path: path, size: fi.Size(), gz: gz})
		total += fi.Size()
	}
	return files, total, nil
}

// ensureDiagnosticsRoot makes sure the runtime's diagnostics root exists as
// a real directory of this user, never through a symlink or special file.
func ensureDiagnosticsRoot(root string) error {
	fi, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(root, 0o700); err != nil {
			return err
		}
		fi, err = os.Lstat(root)
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() || !tempwrite.SameUserAt(root, fi) {
		return errors.New("diagnostics root is not a managed directory")
	}
	return nil
}

// preserveTeamDiagnostics moves a dead claim's recognized Team diagnostics
// into runtime/diagnostics/<session>. Renames are atomic per object and the
// claim directory is not deleted unless every file moved, so an interrupted
// preservation leaves each file in exactly one place and a later sweep
// resumes moving only what remains; files already moved are never overwritten.
// The destination directory's mtime records the seal time only after the
// last file moved (at creation it is already set to the same clock), so a
// crash between the last rename and the explicit timestamp still leaves a
// conservative time bound.
func preserveTeamDiagnostics(c Config, dir, claim string, now time.Time) (preserved bool, err error) {
	files, _, err := claimDiagnostics(dir)
	if err != nil {
		return false, err
	}
	if len(files) == 0 {
		return false, nil
	}
	root := filepath.Join(c.Runtime, teamDiagnosticsRoot)
	if err := ensureDiagnosticsRoot(root); err != nil {
		return false, err
	}
	session := p.RunSession(claim)
	if !validSessionName(session) {
		return false, errors.New("session marker unavailable")
	}
	dest := filepath.Join(root, session)
	if fi, err := os.Lstat(dest); errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dest, 0o700); err != nil {
			return false, err
		}
		fi, err = os.Lstat(dest)
		if err != nil || !fi.IsDir() || !tempwrite.SameUserAt(dest, fi) {
			return false, errors.New("diagnostics destination is not a managed directory")
		}
		if err := os.Chtimes(dest, now, now); err != nil {
			return false, err
		}
	} else if err != nil {
		return false, err
	} else if !fi.IsDir() || !tempwrite.SameUserAt(dest, fi) {
		return false, errors.New("diagnostics destination is not a managed directory")
	}
	moved := false
	for _, f := range files {
		dst := filepath.Join(dest, f.name)
		if _, err := os.Lstat(dst); err == nil {
			return false, errors.New("diagnostics destination already holds this file")
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		if err := os.Rename(f.path, dst); err != nil {
			return false, err
		}
		moved = true
	}
	if moved {
		if err := os.Chtimes(dest, now, now); err != nil {
			return false, err
		}
	}
	return true, nil
}

// sweepTeamDiagnostics reclaims sealed diagnostics directories strictly on
// their retention after the recorded seal time. It validates shape, owner,
// provenance and compressed content before removing anything; a failure
// keeps the directory for retry and marks the sweep round failed.
func sweepTeamDiagnostics(c Config, now time.Time, note func(string), fail func(string), merge func(int64, bool), remove func(string) error) {
	root := filepath.Join(c.Runtime, teamDiagnosticsRoot)
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		fail(sweepNote(root, "team diagnostics", "team diagnostics root unreadable, keeping it: %v", err))
		return
	}
	if !info.IsDir() || !tempwrite.SameUserAt(root, info) {
		fail(sweepNote(root, "team diagnostics", "%s", diagReasonRootInvalid))
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		fail(sweepNote(root, "team diagnostics", "team diagnostics root unreadable, keeping it: %v", err))
		return
	}
	for _, e := range entries {
		if !validSessionName(e.Name()) {
			continue // foreign name: never this system's diagnostics state
		}
		dir := filepath.Join(root, e.Name())
		label := "session#" + e.Name()
		fi, err := os.Lstat(dir)
		if err != nil {
			fail(sweepNote(root, "team diagnostics", "team diagnostics %s unreadable, keeping it: %v", label, err))
			continue
		}
		if !fi.IsDir() || !tempwrite.SameUserAt(dir, fi) {
			fail(sweepNote(root, "team diagnostics", "team diagnostics %s is not a managed directory, keeping it", label))
			continue
		}
		mt := fi.ModTime()
		if !reliableRetentionTime(mt, now) {
			fail(sweepNote(root, "team diagnostics", "team diagnostics %s has no reliable time, keeping it", label))
			continue
		}
		if now.Before(mt.Add(teamDiagnosticsKeep)) {
			continue // retained for the full 30-day window
		}
		if _, err := validateTeamDiagnostics(dir, true); err != nil {
			fail(sweepNote(dir, label, "team diagnostics %s is unverifiable, keeping it: %v", label, err))
			continue
		}
		hasFailure, unknown, scanErr := scanTeamLogContent(dir)
		if scanErr != nil {
			fail(sweepNote(dir, label, "team diagnostics %s content unreadable, keeping it: %v", label, scanErr))
			continue
		}
		if unknown || hasFailure {
			// A key failure fact has no readable durable confirmation path
			// here (pending being empty is not readback proof), so the
			// diagnostics copy stays; an unverifiable stream is kept too.
			continue
		}
		freed, measured := treeSize(dir)
		if err := removeTree(dir, remove); err != nil {
			fail(sweepNote(dir, label, "reclaim team diagnostics %s: %v", label, err))
			continue
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			fail(sweepNote(dir, label, "reclaim team diagnostics %s: still present after removal", label))
			continue
		}
		merge(freed, measured)
		if measured {
			note(fmt.Sprintf("reclaimed team diagnostics %s: %d bytes released, reason: %s", label, freed, diagReasonPast))
		} else {
			note(fmt.Sprintf("reclaimed team diagnostics %s: released bytes unknown, reason: %s", label, diagReasonPast))
		}
	}
}

// diagnosticsEntries renders the sealed temporary Team diagnostics for the
// preview. Each managed session directory is one entry with its measured
// size, keep/reclaim reason, reliable earliest reclaim time and estimated
// bytes; an unreadable or unverifiable directory stays visible as unknown
// and is never given an eligibility time or byte estimate.
func diagnosticsEntries(cfg Config, now time.Time) []p.StorageEntry {
	root := filepath.Join(cfg.Runtime, teamDiagnosticsRoot)
	info, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() || !tempwrite.SameUserAt(root, info) {
		return []p.StorageEntry{{
			Label: "runtime other", Kind: p.StorageRuntimeOther, State: p.StorageUnknown,
			Reason: diagReasonRootInvalid,
		}}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return []p.StorageEntry{{
			Label: "runtime other", Kind: p.StorageRuntimeOther, State: p.StorageUnknown,
			Reason: diagReasonRootInvalid,
		}}
	}
	out := []p.StorageEntry{}
	for _, e := range entries {
		if !validSessionName(e.Name()) {
			continue
		}
		dir := filepath.Join(root, e.Name())
		entry := p.StorageEntry{
			Label: "session#" + e.Name(),
			Kind:  p.StorageTeamDiagnostics,
			State: p.StorageMeasured,
		}
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() || !tempwrite.SameUserAt(dir, fi) {
			entry.State = p.StorageUnknown
			entry.Reason = diagReasonEntryInvalid
			out = append(out, entry)
			continue
		}
		mt := fi.ModTime()
		if age := int64(now.Sub(mt) / time.Second); age > 0 {
			entry.AgeSeconds = age
		}
		total, err := validateTeamDiagnostics(dir, false)
		if err != nil {
			entry.State = p.StorageUnknown
			entry.Reason = diagReasonUnverifiable
			out = append(out, entry)
			continue
		}
		entry.Bytes = total
		if !reliableRetentionTime(mt, now) {
			entry.Reason = diagReasonNoTime
			out = append(out, entry)
			continue
		}
		hasFailure, unknown, scanErr := scanTeamLogContent(dir)
		if scanErr != nil || unknown {
			entry.Reason = diagReasonContentUnknown
			out = append(out, entry)
			continue
		}
		if hasFailure {
			entry.Reason = diagReasonKeyFactsKept
			out = append(out, entry)
			continue
		}
		eligible := mt.Add(teamDiagnosticsKeep)
		entry.EligibleAt = &eligible
		est := total
		entry.EstimatedBytes = &est
		if now.Before(eligible) {
			entry.Reason = diagReasonWithin
		} else {
			entry.Reason = diagReasonPast
		}
		out = append(out, entry)
	}
	return out
}
