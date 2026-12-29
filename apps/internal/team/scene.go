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

// sceneIdentity is what a dead claim can still prove about a member:
// the role, delegation round, professional identity (specialist and its
// content version) and run session, taken from the claim's own retained
// records — unarchived pending events and journal spool metas. Every
// field is optional: a fact no retained record names is a named gap in
// the scene, never a zero-filled guess.
type sceneIdentity struct {
	role    string
	deleg   int
	inst    protocol.MemberInstance
	session string
}

// sceneToolWorktrees names the non-member worktree shapes a run leaves
// under wt/: the Lead's integration scratch (exec.go, "integrate-" plus a
// 3-hex id — a shape MkdirTemp's decimal suffixes never produce) and the
// Reviewer's project-check workdir (review_run.go, MkdirTemp under
// "checks-"). Their evidence belongs to their own producers, so a crash
// scene never attributes it to a member that does not exist. "checks" is
// nonetheless a legal member id, so a checks-prefixed entry is only a
// tool workdir when the claim's retained records name no such member.
func isSceneToolWorktree(name string, hasMember func(string) bool) bool {
	if rest, ok := strings.CutPrefix(name, "integrate-"); ok && isSceneHex(rest) {
		return true
	}
	if rest, ok := strings.CutPrefix(name, "checks-"); ok && isSceneDigits(rest) && !(hasMember != nil && hasMember("checks")) {
		return true
	}
	return false
}

// isSceneHex matches the short lowercase-hex suffix MkdirTemp appends.
func isSceneHex(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// memberFromWorktreeName recovers the member id from a worktree entry.
// A member's worktree is MkdirTemp(member+"-") under wt/, so the random
// suffix sits after the LAST dash and is all digits — a member id that
// itself contains dashes ("checks-worker") stays whole, while the plain
// "member-1" shape keeps its reading. A name with no digit tail is taken
// whole, matching what a non-temp entry can still prove.
func memberFromWorktreeName(name string) string {
	if i := strings.LastIndexByte(name, '-'); i > 0 && isSceneDigits(name[i+1:]) {
		return name[:i]
	}
	member, _, _ := strings.Cut(name, "-")
	if member == "" {
		member = name
	}
	return member
}

// isSceneDigits matches the decimal random suffix MkdirTemp appends.
func isSceneDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// readClaimIdentities resolves every member's retained identity from the
// dead claim's own records. Two sources, both written before the crash
// and both best-effort: the claim's unarchived pending-*.json protocol
// events (profile events carry the member's frozen professional identity
// and content version; every member event carries role and delegation)
// and the journal root's spool metas (role, delegation and owning run
// instance per member). Later records win — pending event names sort by
// write time — and a fact no record names simply stays unset.
func readClaimIdentities(claimDir string) map[string]*sceneIdentity {
	out := map[string]*sceneIdentity{}
	get := func(member string) *sceneIdentity {
		if out[member] == nil {
			out[member] = &sceneIdentity{}
		}
		return out[member]
	}
	entries, err := os.ReadDir(claimDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "pending-") && strings.HasSuffix(name, ".json") {
			b, rerr := os.ReadFile(filepath.Join(claimDir, name))
			if rerr != nil {
				continue
			}
			var ev protocol.Event
			if json.Unmarshal(b, &ev) != nil || ev.Agent == "" {
				continue
			}
			id := get(ev.Agent)
			if ev.Role != "" {
				id.role = ev.Role
			}
			if ev.Delegation > 0 {
				id.deleg = ev.Delegation
			}
			if ev.Member != nil && (ev.Member.Specialist != "" || ev.Member.Version != "") {
				id.inst = *ev.Member
			}
			if ev.Session != "" {
				id.session = ev.Session
			}
			continue
		}
		if !e.IsDir() {
			continue
		}
		// A journal spool dir's meta names its member's role, delegation
		// and the run instance that owned the record.
		mb, rerr := os.ReadFile(filepath.Join(claimDir, protocol.JournalRoot, name, protocol.JournalMetaName))
		if rerr != nil {
			continue
		}
		var meta protocol.JournalSummary
		if json.Unmarshal(mb, &meta) != nil || meta.Member == "" {
			continue
		}
		id := get(meta.Member)
		if id.role == "" && meta.Role != "" {
			id.role = meta.Role
		}
		if id.deleg == 0 && meta.Delegation > 0 {
			id.deleg = meta.Delegation
		}
		if id.session == "" && meta.Session != "" {
			id.session = meta.Session
		}
	}
	return out
}

// getRole and getDeleg are nil-safe reads: a member with no retained
// identity record still gets a scene, with the missing facts named.
func (id *sceneIdentity) getRole() string {
	if id == nil {
		return ""
	}
	return id.role
}

func (id *sceneIdentity) getDeleg() int {
	if id == nil {
		return 0
	}
	return id.deleg
}

// sceneIdentityBody renders the identity facts one crash scene can prove,
// one bounded line per known fact; sceneIdentityGaps names the rest.
func sceneIdentityBody(id *sceneIdentity) string {
	if id == nil {
		return ""
	}
	var b strings.Builder
	if id.role != "" {
		fmt.Fprintf(&b, "role %s\n", id.role)
	}
	if id.deleg > 0 {
		fmt.Fprintf(&b, "delegation %d\n", id.deleg)
	}
	if id.inst.Specialist != "" {
		fmt.Fprintf(&b, "specialist %s\n", id.inst.Specialist)
	}
	if id.inst.Name != "" {
		fmt.Fprintf(&b, "specialist_name %s\n", id.inst.Name)
	}
	if id.inst.Version != "" {
		fmt.Fprintf(&b, "version %s\n", id.inst.Version)
	}
	if id.session != "" {
		fmt.Fprintf(&b, "run_session %s\n", id.session)
	}
	return b.String()
}

// sceneIdentityGaps names exactly the identity facts the claim's retained
// records cannot prove, so a reader never mistakes an unset field for a
// zero-filled guess (delegation 0 means "no delegation", never "unknown").
func sceneIdentityGaps(member string, id *sceneIdentity) []string {
	var gaps []string
	add := func(gap string) {
		gaps = append(gaps, "identity "+gap+": no retained record in the claim names it for member "+member)
	}
	if id == nil || id.role == "" {
		add("role")
	}
	if id == nil || id.deleg == 0 {
		add("delegation")
	}
	if id == nil || (id.inst.Specialist == "" && id.inst.Version == "") {
		add("version")
	}
	return gaps
}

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

// redactScene applies the full archive-boundary scrub — the claim-scoped
// absolute path and its realpath, the standalone claim key and configured
// credential environment values — to every preserved cause and scene note,
// bounded onto one line. The Lead's stop summary and other producer free
// text can quote any of these; they leave through the same boundary as the
// record's bodies.
func (t *team) redactScene(text string) string {
	return oneLine(protocol.Diagnostic(t.archiveScrubText(text)))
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
// receives one bounded line per preserved record and per named gap. The
// returned bool reports whether every member worktree found now has a
// complete scene record on disk: any read, capture, write or
// coverage-marker failure makes it false, so the caller can keep the
// original workspace instead of claiming a preservation it cannot prove.
func PreserveClaimScenes(claimDir string, note func(string)) bool {
	root := filepath.Join(claimDir, "wt")
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return true // no worktrees: nothing of a member scene exists to preserve
		}
		if note != nil {
			note("member worktrees not readable: " + protocol.Diagnostic(err.Error()))
		}
		return false
	}
	preserved := true
	inst := "sweep" + time.Now().UTC().Format("20060102T150405")
	session := protocol.RunSession(filepath.Base(claimDir))
	// The sweep's note is an outbound line in the Runner's log: the same
	// claim-scoped rules that scrub the record's metadata apply, so a
	// failure diagnostic quoting the claim path or key never travels.
	claimScrub := claimScrubber(claimDir)
	safeNote := func(text string) {
		if note != nil {
			note(protocol.Diagnostic(oneLine(claimScrub(text))))
		}
	}
	// The claim's own retained records — unarchived pending events and
	// journal spool metas — are the only credible source for each member's
	// role, delegation and content version. Anything they cannot prove is
	// a named gap on that member's scene, never a guessed identity.
	idents := readClaimIdentities(claimDir)
	seqs := map[string]int{}
	captured := map[string]bool{}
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
		if isSceneToolWorktree(name, func(m string) bool { return idents[m] != nil }) {
			if note != nil {
				note("worktree " + name + " is not a member worktree; its producer owns the evidence, skipped")
			}
			continue
		}
		member := memberFromWorktreeName(name)
		if done[member] {
			continue
		}
		ident := idents[member]
		seqs[member]++
		id := EvidenceIdent{
			Kind: EvidenceScene, Session: session, Member: member,
			Role: ident.getRole(), Deleg: ident.getDeleg(), Seq: seqs[member], Inst: inst,
		}
		ended := time.Now()
		complete, werr := writeClaimSceneSpool(claimDir, id, ended, filepath.Join(root, name), ident)
		if werr != nil {
			safeNote("scene evidence of member " + member + " not written: " + werr.Error())
			preserved = false
			continue
		}
		if !complete {
			safeNote("scene evidence of member " + member + " incomplete: a captured body failed to write; its meta names the gap")
			preserved = false
			continue
		}
		if note != nil {
			note("preserved " + member + " failure scene in " + evidenceDirName(id))
		}
		captured[member] = true
		marked = true
	}
	if marked {
		// Record who is covered before any claim of completeness: the list
		// is rewritten from the full member set, so a replayed sweep stays
		// idempotent. Only members with a complete record on disk count as
		// covered — a member whose capture failed or stayed incomplete must
		// stay out, or a later sweep would accept the marker as proof the
		// scene is preserved and skip the retry that recovers it.
		var covered []string
		for member := range done {
			covered = append(covered, member)
		}
		for member := range captured {
			covered = append(covered, member)
		}
		sort.Strings(covered)
		mpath := filepath.Join(claimDir, protocol.JournalRoot, sceneMarkerName)
		if err := os.MkdirAll(filepath.Dir(mpath), 0o700); err != nil {
			safeNote("scene coverage marker not written: " + err.Error())
			return false
		}
		if err := os.WriteFile(mpath, []byte(strings.Join(covered, "\n")+"\n"), 0o600); err != nil {
			safeNote("scene coverage marker not written: " + err.Error())
			return false
		}
	}
	return preserved
}

// writeClaimSceneSpool writes one complete scene record for a dead claim's
// worktree: open marker first (attributable even to recovery), the
// captured bodies, then the metadata and the open marker's removal — the
// identical end state a live record closes with, so the recovery settles
// it instead of salvaging. The returned bool reports whether every
// captured body landed: a failed body is named as a gap in the metadata
// but leaves the record incomplete, so the caller knows the worktree's
// full scene is not on disk.
func writeClaimSceneSpool(claimDir string, id EvidenceIdent, ended time.Time, wt string, ident *sceneIdentity) (complete bool, err error) {
	spool := filepath.Join(claimDir, protocol.JournalRoot, evidenceDirName(id))
	if err := os.MkdirAll(spool, 0o700); err != nil {
		return false, err
	}
	if err := os.WriteFile(filepath.Join(spool, protocol.JournalOpenName), nil, 0o600); err != nil {
		return false, err
	}
	defer func() {
		if err == nil {
			err = os.Remove(filepath.Join(spool, protocol.JournalOpenName))
		}
	}()
	bodies := map[string]string{
		"bodies/activity.txt": "captured_at " + ended.UTC().Format(time.RFC3339Nano) + "\n" +
			"last_progress unknown\n" + sceneIdentityBody(ident),
	}
	gaps := sceneIdentityGaps(id.Member, ident)
	var gaps2 []string
	diff, derr := sceneWorktreeDiff(wt)
	switch {
	case derr != nil:
		gaps2 = append(gaps2, "worktree diff: "+protocol.Diagnostic(derr.Error()))
	case diff == "":
		bodies["bodies/activity.txt"] += "worktree_clean true\n"
	default:
		bodies["bodies/diff.patch"] = diff
	}
	gaps = append(gaps, gaps2...)
	if path, info, err := protocol.LstatSessionLog(claimDir); err == nil && info.Mode().IsRegular() {
		if sessions, err := os.ReadFile(path); err == nil && len(sessions) > 0 {
			bodies["bodies/sessions.txt"] = string(sessions)
		}
	}
	complete = true
	for rel, content := range bodies {
		if _, werr := writeSpoolFile(spool, rel, []byte(content)); werr != nil {
			gaps = append(gaps, "capture "+rel+": "+protocol.Diagnostic(werr.Error()))
			complete = false
		}
	}
	// The meta.json travels to the original store with the record and is
	// downloadable there: every gap passes the claim's own archive-boundary
	// scrub — the same rules the claim's recovery engine binds — so a
	// diagnostic quoting the claim path or key never leaves in metadata.
	scrub := claimScrubber(claimDir)
	for i, g := range gaps {
		gaps[i] = scrub(g)
	}
	meta := protocol.JournalSummary{
		Version: 1, Kind: id.Kind, Session: id.Session, Member: id.Member,
		Role: id.Role, Delegation: id.Deleg, Launch: id.Seq, Instance: id.Inst,
		StartedAt: ended.UTC().Format(time.RFC3339Nano), EndedAt: ended.UTC().Format(time.RFC3339Nano),
		Outcome: "crash", Files: spoolFileEntries(spool), Gaps: gaps,
	}
	mb, jerr := json.Marshal(meta)
	if jerr != nil {
		return false, jerr
	}
	_, jerr = writeSpoolFile(spool, protocol.JournalMetaName, mb)
	return complete, jerr
}

// preserveUnconfirmedScene runs when a task-scoped environment report ends
// the run with an unconfirmed progress handoff (#1024): the Server never
// confirmed the last attempted snapshot, so the claim directory holds the
// only copy of the unsaved work. The member worktree scenes — the
// recoverable uncommitted diffs, worktree heads and session records — are
// spooled into the claim's own journal root before cleanup removes the
// private workspaces, exactly the layout the shared contract writes; the
// unarchived journal then keeps the claim for the Node's drain and
// periodic sweep, which hand the records to the recorded artifact store
// like any interrupted spool. A claim without a recorded store keeps
// everything instead. The note lines are bounded and scrubbed by the same
// claim-archive rules; a failed record keeps its named gap and the claim.
func (t *team) preserveUnconfirmedScene() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return PreserveClaimScenes(t.dir, func(text string) {
		t.logBestEffort(ctx, "team", "system", "note", "", text)
	})
}
