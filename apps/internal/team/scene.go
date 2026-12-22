package team

// The exception-scene evidence producer (#642). Wherever a member's
// execution is interrupted — a no-progress watchdog kill, a round timeout,
// a Lead withdrawal, an outputs-archive failure — one scene evidence
// record preserves what the interruption would otherwise erase together
// with the member's scratch workspace: the raw model output of the failed
// round, the recoverable uncommitted worktree diff, the last-activity
// facts the watchdog already measured, and the run's version identity.
// The record rides the shared evidence contract: bodies become
// digest-bound originals under pre-allocated IDs, the bounded summary is
// tied to the dispatch identity, and the handoff reuses the launch
// journal's spool → store → recovery machinery unchanged. Nothing here
// re-runs a command to补日志 (re-create a log): only facts already on
// disk or already measured are preserved.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// sceneWorktreeTimeout bounds one worktree diff capture: a hung git on a
// dying workspace must not hold the scene record open past this.
const sceneWorktreeTimeout = 30 * time.Second

// sceneMarkerName is the claim-local marker listing the members whose
// crash scene a sweep already preserved, so a replayed sweep neither
// duplicates archived originals nor reopens a settled record.
const sceneMarkerName = "scenes-preserved.txt"

// sceneJournal exposes the run's evidence contract. A run that opted out
// of launch capture has no journal to attach scenes to either: the same
// switch covers both, so tests and store-less flows keep today's shape.
func (t *team) sceneJournal() EvidenceJournal {
	if dj, ok := t.launch.(*durableJournal); ok && dj != nil {
		return dj.evidenceJournal()
	}
	return nil
}

// sceneInstance is the run instance that owns this run's scene records: a
// resumption of the same claim mints its own instance, so its scene
// sequences never collide with a dead run's.
func (t *team) sceneInstance() string {
	if dj, ok := t.launch.(*durableJournal); ok && dj != nil {
		return dj.journalInstance()
	}
	return ""
}

// sceneArchiveGap names an outputs-archive failure as the scene's named
// gap; a clean archive contributes nothing.
func sceneArchiveGap(err error) []string {
	if err == nil {
		return nil
	}
	return []string{"outputs archive failed: " + protocol.Diagnostic(err.Error())}
}

// sceneWorktreeGap names a missing worktree up front, so the record never
// reads as if the diff capture itself proved the tree clean.
func sceneWorktreeGap(wt string) []string {
	if wt != "" {
		return nil
	}
	return []string{"worktree diff: the member had no worktree"}
}

// captureScene preserves one interrupted member execution as a scene
// evidence record. stdout is the raw model output of the failed round when
// one exists — the fault original — and cause is the bounded end cause the
// interrupting path already produced. extraGaps name facts that could not
// be captured (an outputs-archive failure on the same round, for example).
// Best effort by contract: a record that cannot be handed off keeps its
// spool for the journal's own recovery, never blocks the run, and never
// re-runs anything to fill a gap.
func (t *team) captureScene(m *member, prog *progressTracker, started time.Time, outcome, cause, stdout string, extraGaps ...string) {
	if m == nil || m.id == "" {
		return
	}
	ej := t.sceneJournal()
	if ej == nil {
		return
	}
	if outcome == "" {
		outcome = LaunchInterrupted
	}
	ended := time.Now()
	if started.IsZero() {
		started = ended
	}
	t.sceneMu.Lock()
	defer t.sceneMu.Unlock()
	id := EvidenceIdent{
		Kind: EvidenceScene, Session: t.session, Member: m.id, Role: m.role,
		Deleg: m.deleg, Seq: t.nextSceneSeq(m.id, m.deleg), Inst: t.sceneInstance(),
	}
	// The open marker lands before anything is captured, so a crash mid-
	// capture leaves recovery an attributable record with a named gap.
	if err := ej.EvidenceBegin(id); err != nil {
		t.note(m.id, "Scene evidence for "+m.id+" not opened: "+t.redactScene(protocol.Diagnostic(err.Error())))
		return
	}
	bodies, gaps := t.sceneBodies(prog, started, ended, m.wt, stdout)
	gaps = append(gaps, extraGaps...)
	ej.EvidenceRecord(EvidenceRecord{
		Ident: id, Outcome: outcome, Cause: t.redactScene(cause),
		StartedAt: started, EndedAt: ended, Bodies: bodies, Gaps: gaps,
	})
}

// sceneBodies captures the scene's originals. The fault original is the
// failed round's raw stdout, kept whole; the diff is the worktree's full
// uncommitted state against its HEAD; the activity body holds the facts
// the watchdog already measured. Every unknown fact is a named gap, never
// a zero-filled guess.
func (t *team) sceneBodies(prog *progressTracker, started, ended time.Time, wt, stdout string) (bodies map[string]string, gaps []string) {
	bodies = map[string]string{}
	if stdout != "" {
		bodies["bodies/stdout.txt"] = stdout
	}
	bodies["bodies/activity.txt"] = renderSceneActivity(started, ended, prog, wt != "")
	if wt == "" {
		gaps = append(gaps, "worktree diff: the member had no worktree")
		return bodies, gaps
	}
	diff, err := sceneWorktreeDiff(wt)
	if err != nil {
		gaps = append(gaps, "worktree diff: "+t.redactScene(protocol.Diagnostic(err.Error())))
		return bodies, gaps
	}
	if diff == "" {
		bodies["bodies/activity.txt"] += "worktree_clean true\n"
		return bodies, gaps
	}
	bodies["bodies/diff.patch"] = diff
	return bodies, gaps
}

// redactScene keeps the claim directory's path — it carries the claim
// credential — out of every preserved cause, bounded onto one line.
func (t *team) redactScene(text string) string {
	return oneLine(protocol.Diagnostic(strings.ReplaceAll(text, t.dir, "[claim]")))
}

// renderSceneActivity renders the last-activity facts one scene records:
// when the member was last seen progressing and whether a tool call was
// still in flight when the interruption landed. A missing tracker is a
// fact ("unknown"), never an invented number.
func renderSceneActivity(started, ended time.Time, prog *progressTracker, hasWT bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "started_at %s\n", started.UTC().Format(time.RFC3339Nano))
	fmt.Fprintf(&b, "ended_at %s\n", ended.UTC().Format(time.RFC3339Nano))
	if prog == nil {
		b.WriteString("last_progress unknown\n")
		return b.String()
	}
	idle, inflight := prog.idle(ended)
	fmt.Fprintf(&b, "last_progress %s before end\n", idle.Round(time.Millisecond))
	fmt.Fprintf(&b, "tool_in_flight %t\n", inflight)
	if pgid := prog.currentPGID(); pgid > 0 {
		fmt.Fprintf(&b, "process_group %d\n", pgid)
	}
	return b.String()
}

// sceneWorktreeDiff captures a worktree's full recoverable uncommitted
// state: the HEAD it sits on, the diff against it (binary-safe), and the
// porcelain status that names untracked files. It runs on its own bounded
// context, so it preserves the scene even when the run's own context is
// already cancelled — a withdrawal or a revoke must still be able to save
// what it is about to destroy.
func sceneWorktreeDiff(wt string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), sceneWorktreeTimeout)
	defer cancel()
	if _, err := os.Stat(filepath.Join(wt, ".git")); err != nil {
		return "", fmt.Errorf("worktree unreadable: %w", err)
	}
	head, err := runCmd(ctx, []string{"git", "-C", wt, "rev-parse", "HEAD"}, "", "")
	if err != nil {
		head = "unknown"
	}
	// Untracked files must not be lost with the workspace: marking them
	// intent-to-add mutates only the index, never the tree, and happens
	// only once the member can no longer run, so the diff below carries
	// their recoverable content like any tracked change.
	_, _ = runCmd(ctx, []string{"git", "-C", wt, "add", "--intent-to-add", "--all"}, "", "")
	diff, err := runCmd(ctx, []string{"git", "-C", wt, "diff", "HEAD", "--full-index", "--binary"}, "", "")
	if err != nil {
		return "", fmt.Errorf("git diff: %w", err)
	}
	st, err := runCmd(ctx, []string{"git", "-C", wt, "status", "--porcelain", "-uall"}, "", "")
	if err != nil {
		return "", fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(diff) == "" && strings.TrimSpace(st) == "" {
		return "", nil // a clean worktree is a fact in its own right, not a gap
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# head %s\n", oneLine(head))
	b.WriteString(diff)
	if strings.TrimSpace(st) != "" {
		b.WriteString("\n# untracked / uncommitted files (git status --porcelain -uall)\n")
		b.WriteString(st)
	}
	return b.String(), nil
}

// nextSceneSeq derives the record's 1-based sequence: the in-memory count
// covers records this run already handed off (their spools are gone), and
// the spool scan seeds a fresh run with whatever a previous run of the
// same claim left behind, so sequences stay unique and replay-stable
// without extra durable state. Called under sceneMu.
func (t *team) nextSceneSeq(member string, deleg int) int {
	key := strconv.Itoa(deleg) + "\x00" + member
	if t.sceneSeq == nil {
		t.sceneSeq = map[string]int{}
	}
	prefix := fmt.Sprintf("%s-evd-%s-%s-d%d-s", t.sceneInstance(), EvidenceScene, member, deleg)
	entries, err := os.ReadDir(filepath.Join(t.dir, protocol.JournalRoot))
	if err != nil {
		t.sceneSeq[key]++
		return t.sceneSeq[key]
	}
	best := t.sceneSeq[key]
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		if v, perr := strconv.Atoi(strings.TrimPrefix(e.Name(), prefix)); perr == nil && v > best {
			best = v
		}
	}
	t.sceneSeq[key] = best + 1
	return best + 1
}

// PreserveClaimScenes salvages a dead claim's failure scenes before the
// sweep reclaims the workspace. For every member worktree left behind it
// spools one complete scene evidence record — the recoverable uncommitted
// diff, the worktree's HEAD, the claim's session records — into the
// claim's own journal root, exactly the layout the shared contract writes.
// The claim's own recovery engine then hands the records to the recorded
// artifact store like any interrupted spool: only bytes already on disk
// travel, the facts stay queryable after the workspace is gone, and a
// claim without a recorded store keeps everything for a later sweep. note
// receives one bounded line per preserved record and per named gap.
func PreserveClaimScenes(claimDir string, note func(string)) {
	root := filepath.Join(claimDir, "wt")
	entries, err := os.ReadDir(root)
	if err != nil {
		return // no worktrees: nothing of a member scene exists to preserve
	}
	inst := "sweep" + time.Now().UTC().Format("20060102T150405")
	session := protocol.RunSession(filepath.Base(claimDir))
	seqs := map[string]int{}
	// A member whose scene an earlier sweep already preserved — settled
	// spools are removed on the confirmed handoff, so the fact needs its
	// own durable marker — is never captured twice: the store keeps exactly
	// one copy of each member's crash scene.
	done := map[string]bool{}
	if mark, merr := os.ReadFile(filepath.Join(claimDir, protocol.JournalRoot, sceneMarkerName)); merr == nil {
		for _, line := range strings.Split(string(mark), "\n") {
			if m := strings.TrimSpace(line); m != "" {
				done[m] = true
			}
		}
	}
	marked := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		member, _, _ := strings.Cut(name, "-")
		if member == "" {
			member = name
		}
		if done[member] {
			continue
		}
		seqs[member]++
		id := EvidenceIdent{Kind: EvidenceScene, Session: session, Member: member, Seq: seqs[member], Inst: inst}
		ended := time.Now()
		if err := writeClaimSceneSpool(claimDir, id, ended, filepath.Join(root, name)); err != nil {
			if note != nil {
				note("scene evidence of member " + member + " not written: " + protocol.Diagnostic(err.Error()))
			}
			continue
		}
		if note != nil {
			note("preserved " + member + " failure scene in " + evidenceDirName(id))
		}
		marked = true
	}
	if marked {
		// Record who is covered before any claim of completeness: the list
		// is rewritten from the full member set, so a replayed sweep stays
		// idempotent.
		var covered []string
		for member := range done {
			covered = append(covered, member)
		}
		for member := range seqs {
			covered = append(covered, member)
		}
		sort.Strings(covered)
		mpath := filepath.Join(claimDir, protocol.JournalRoot, sceneMarkerName)
		if err := os.MkdirAll(filepath.Dir(mpath), 0o700); err != nil {
			if note != nil {
				note("scene coverage marker not written: " + protocol.Diagnostic(err.Error()))
			}
			return
		}
		if err := os.WriteFile(mpath, []byte(strings.Join(covered, "\n")+"\n"), 0o600); err != nil && note != nil {
			note("scene coverage marker not written: " + protocol.Diagnostic(err.Error()))
		}
	}
}

// writeClaimSceneSpool writes one complete scene record for a dead claim's
// worktree: open marker first (attributable even to recovery), the
// captured bodies, then the metadata and the open marker's removal — the
// identical end state a live record closes with, so the recovery settles
// it instead of salvaging.
func writeClaimSceneSpool(claimDir string, id EvidenceIdent, ended time.Time, wt string) (err error) {
	spool := filepath.Join(claimDir, protocol.JournalRoot, evidenceDirName(id))
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(spool, protocol.JournalOpenName), nil, 0o600); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			err = os.Remove(filepath.Join(spool, protocol.JournalOpenName))
		}
	}()
	bodies := map[string]string{
		"bodies/activity.txt": renderSceneActivity(ended, ended, nil, true),
	}
	var gaps []string
	diff, derr := sceneWorktreeDiff(wt)
	switch {
	case derr != nil:
		gaps = append(gaps, "worktree diff: "+protocol.Diagnostic(derr.Error()))
	case diff == "":
		bodies["bodies/activity.txt"] += "worktree_clean true\n"
	default:
		bodies["bodies/diff.patch"] = diff
	}
	if sessions, serr := os.ReadFile(filepath.Join(claimDir, protocol.SessionsFile)); serr == nil && len(sessions) > 0 {
		bodies["bodies/sessions.txt"] = string(sessions)
	}
	for rel, content := range bodies {
		if _, werr := writeSpoolFile(spool, rel, []byte(content)); werr != nil {
			gaps = append(gaps, "capture "+rel+": "+protocol.Diagnostic(werr.Error()))
		}
	}
	meta := protocol.JournalSummary{
		Version: 1, Kind: id.Kind, Session: id.Session, Member: id.Member,
		Role: id.Role, Delegation: id.Deleg, Launch: id.Seq, Instance: id.Inst,
		StartedAt: ended.UTC().Format(time.RFC3339Nano), EndedAt: ended.UTC().Format(time.RFC3339Nano),
		Outcome: "crash", Files: spoolFileEntries(spool), Gaps: gaps,
	}
	mb, jerr := json.Marshal(meta)
	if jerr != nil {
		return jerr
	}
	_, jerr = writeSpoolFile(spool, protocol.JournalMetaName, mb)
	return jerr
}
