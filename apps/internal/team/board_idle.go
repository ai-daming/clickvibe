package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	idleBoardMemoryCap  = 4 << 10 // max bytes of prior history injected into an idle board prompt
	idleBoardSummaryCap = 512     // max bytes of the single compact summary written back to member history
	idleBoardNoteRunes  = 240     // max runes kept from the model's final reflection line
	idleBoardMaxPosts   = 5       // max post IDs listed explicitly in the summary
	idleBoardMaxTalks   = 5       // max teammate IDs listed explicitly in the summary
)

var idleBoardTools = []string{"cv_board_read", "cv_board_post", "cv_talk"}

// idleBoardRecord tracks compact factual outcomes of one idle board visit so
// the member gets a single bounded summary back in its history instead of raw
// board pages or intermediate tool chatter.
type idleBoardRecord struct {
	mu        sync.Mutex
	reads     int
	postCount int
	posts     []string
	talks     []string
}

func (r *idleBoardRecord) recordRead() {
	r.mu.Lock()
	r.reads++
	r.mu.Unlock()
}

func (r *idleBoardRecord) recordPost(id string) {
	r.mu.Lock()
	r.postCount++
	if id != "" && len(r.posts) < idleBoardMaxPosts {
		r.posts = append(r.posts, id)
	}
	r.mu.Unlock()
}

func (r *idleBoardRecord) recordTalk(to string) {
	r.mu.Lock()
	if to != "" && len(r.talks) < idleBoardMaxTalks && !slices.Contains(r.talks, to) {
		r.talks = append(r.talks, to)
	}
	r.mu.Unlock()
}

// Preempting a board visit cancels its model and board I/O. Finish recording
// the tool outcome under the team context just like the launch journal.
func (s *toolSession) logContext() context.Context {
	if s.idleBoard {
		return s.team.wctx
	}
	return s.ctx
}

// Only real work or a conversation can open another idle interval. Each
// interval gets at most one independent visit, even if the model stays
// silent. Posts themselves never trigger calls.
func (t *team) watchIdleBoard() {
	defer t.wg.Done()
	delay := t.boardIdleDelay
	if delay <= 0 {
		delay = time.Minute
	}
	ticker := time.NewTicker(min(delay, 5*time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-t.wctx.Done():
			return
		case now := <-ticker.C:
			t.visitIdleBoard(now.Add(-delay))
		}
	}
}

// Caller holds t.mu. Neither work nor a direct message queues behind a visit.
func (t *team) interruptBoardLocked(id string) {
	if t.boardCancel != nil && (id == "" || id == t.boardVisitor) {
		t.boardCancel()
	}
}

// The last free slot always goes to a real assignment or a direct reply.
func (t *team) reserveWorkerLocked() {
	t.active++
	if t.sem != nil && t.active >= cap(t.sem) {
		t.interruptBoardLocked("")
	}
}

// Use spare capacity while the team is running. Select the longest
// idle member and keep the visit out of busy, active and delivery accounting.
func (t *team) visitIdleBoard(before time.Time) {
	t.mu.Lock()
	_, paused := t.budget.remaining(time.Now(), t.guard.maxRun)
	if !t.job.Board || paused || t.wctx.Err() != nil || t.sem != nil && t.active >= cap(t.sem) {
		t.mu.Unlock()
		return
	}
	var pick *member
	for _, m := range t.members {
		if m.idleSince.IsZero() || m.idleSince.After(before) || m.stopped || t.busy[m.id] ||
			m.prog != nil || hasDirectInput(t.inbox[m.id], m.id) || pick != nil && !m.idleSince.Before(pick.idleSince) {
			continue
		}
		pick = m
	}
	if pick == nil {
		t.mu.Unlock()
		return
	}
	pick.idleSince = time.Time{}
	// Snapshot identity, permissions, original worktree path and work memory
	// without sharing mutable mailbox, delegation or history pointers. Work
	// may resume immediately on pick while this visit stays read-only.
	m := &member{id: pick.id, role: pick.role, argv: pick.argv, prof: pick.prof, deleg: pick.deleg}
	origWT := pick.wt
	hist := append([]string(nil), pick.hist...)
	histGen := pick.histGen
	var recentSummary string
	if r := t.res[pick.id]; r != nil && r.summary != "" {
		recentSummary = r.summary
	}
	timeout := time.Minute
	if t.models.TimeoutSeconds > 0 {
		timeout = min(timeout, time.Duration(t.models.TimeoutSeconds)*time.Second)
	}
	ctx, cancel := context.WithTimeout(t.wctx, timeout)
	t.boardVisitor, t.boardCancel = m.id, cancel
	t.mu.Unlock()
	defer func() {
		cancel()
		t.mu.Lock()
		t.boardVisitor, t.boardCancel = "", nil
		t.mu.Unlock()
	}()

	owned := toolNames(narrowTools(memberTools(t, m, true), idleBoardTools))
	if !owned["cv_board_post"] {
		return
	}
	for _, argv := range t.modelCandidates(m) {
		if _, cooled := t.cooldowns.get(argv, time.Now()); !cooled {
			t.runBoardVisit(ctx, pick, m, origWT, hist, histGen, recentSummary, argv, owned)
			return
		}
	}
}

func (t *team) runBoardVisit(ctx context.Context, pick, m *member, origWT string, hist []string, histGen int, recentSummary string, argv []string, owned map[string]bool) {
	if ctx.Err() != nil {
		return
	}
	scratchDir := filepath.Join(t.dir, "board", m.id)
	wt, hasOrigWT := resolveIdleBoardWT(origWT, scratchDir)
	m.wt = wt
	visitArgv := readOnlyBoardArgv(argv)
	in := sanitizeUTF8(formatIdleBoardPrompt(m, hasOrigWT, recentSummary, hist, owned))
	rec := &idleBoardRecord{}
	s := &toolSession{
		ctx: ctx, team: t, me: m, reply: true, idleBoard: true,
		readOnlyDir: hasOrigWT, boardVisit: rec,
		prog: newProgressTracker(), attempt: 1, receipts: map[string]receipt{},
	}
	t.logBestEffort(ctx, m.id, m.role, "model_in", "", in)
	_, out, err := s.run(visitArgv, m.wt, in, launchSwitch{})
	outcome, cause := classifyLaunchOutcome(err, ctx.Err() == context.DeadlineExceeded, "", false, ctx.Err() == context.Canceled)
	t.finishLaunch(s.launch, outcome, cause, out, s.used)
	t.logBestEffort(t.wctx, m.id, m.role, "model_out", "", out)
	if err == nil && ctx.Err() == nil {
		t.rememberCurrent(pick, histGen, formatIdleBoardSummary(rec, out))
		return
	}
	switch ctx.Err() {
	case context.Canceled:
		t.logBestEffort(t.wctx, m.id, m.role, "note", "", "idle board visit preempted/canceled")
	case context.DeadlineExceeded:
		t.logBestEffort(t.wctx, m.id, m.role, "note", "", "idle board visit timed out")
	default:
		if err != nil {
			t.logBestEffort(t.wctx, m.id, m.role, "note", "", "idle board visit: "+protocol.DiagnosticTail(err.Error()))
		}
	}
}

// resolveIdleBoardWT mounts the member's own worktree read-only when it
// exists and does not overlap the visit scratch directory; otherwise it falls
// back to the disposable scratch directory.
func resolveIdleBoardWT(origWT, scratchDir string) (string, bool) {
	if origWT == "" {
		return scratchDir, false
	}
	cleanOrig := filepath.Clean(origWT)
	cleanScratch := filepath.Clean(scratchDir)
	fi, err := os.Stat(cleanOrig)
	if err != nil || !fi.IsDir() {
		return scratchDir, false
	}
	if real, err := filepath.EvalSymlinks(cleanOrig); err == nil {
		cleanOrig = filepath.Clean(real)
	}
	if real, err := filepath.EvalSymlinks(cleanScratch); err == nil {
		cleanScratch = filepath.Clean(real)
	}
	if containsPath(cleanOrig, cleanScratch) || containsPath(cleanScratch, cleanOrig) {
		return scratchDir, false
	}
	return origWT, true
}

func formatIdleBoardPrompt(m *member, hasOrigWT bool, recentSummary string, hist []string, owned map[string]bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Agent: %s (%s)\n\n", m.id, m.role)
	if hasOrigWT {
		fmt.Fprintf(&b, "Workspace (read-only): %s\n", m.wt)
		b.WriteString("You have a quiet moment while your team is working. Your own workspace is mounted read-only so you may inspect files or search code to verify facts, but you cannot edit files or run writable shell commands. ")
	} else {
		b.WriteString("You have a quiet moment while your team is working. ")
	}
	b.WriteString("Only the public board is in scope for posting; private messages and unshared engineering materials stay private unless you choose to share them. Feel free to drop by, read, post, or simply finish without posting.\n\n")
	b.WriteString("Ground any post in what you actually observed or verified—do not fabricate changes, checks, or events that did not happen, and do not feel pressured to continue a thread or reply just for the sake of it.\n")
	if owned["cv_talk"] {
		b.WriteString("If you spot a real code risk or defect while browsing or double-checking your workspace, notify the Lead privately via cv_talk instead of attempting edits.\n")
	}
	if recentSummary != "" || len(hist) > 0 {
		b.WriteString("\n# Your recent work memory\n")
		if recentSummary != "" {
			fmt.Fprintf(&b, "\nLatest handoff summary: %s\n", boundIdleBytes(oneLine(sanitizeUTF8(recentSummary)), idleBoardMemoryCap/2))
		}
		if len(hist) > 0 {
			b.WriteString("\nRecent history:\n")
			for _, line := range tailBoundedLines(hist, idleBoardMemoryCap) {
				fmt.Fprintf(&b, "- %s\n", line)
			}
		}
	}
	return withBoardGuide(b.String(), owned)
}

func formatIdleBoardSummary(rec *idleBoardRecord, out string) string {
	var parts []string
	if rec != nil {
		rec.mu.Lock()
		reads, postCount := rec.reads, rec.postCount
		posts := append([]string(nil), rec.posts...)
		talks := append([]string(nil), rec.talks...)
		rec.mu.Unlock()
		if postCount > 0 {
			posted := strings.Join(posts, ", ")
			if extra := postCount - len(posts); extra > 0 {
				posted += fmt.Sprintf(" (+%d more)", extra)
			}
			parts = append(parts, "posted "+posted)
		}
		if reads > 0 {
			parts = append(parts, fmt.Sprintf("read %dx", reads))
		}
		if len(talks) > 0 {
			parts = append(parts, "messaged "+strings.Join(talks, ", "))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "browsed without posting")
	}
	line := "idle board visit: " + strings.Join(parts, "; ")
	note := strings.TrimSpace(oneLine(sanitizeUTF8(redactSecrets(out))))
	if note != "" {
		rem := idleBoardSummaryCap - len(line) - len("; note: ")
		if rem > 32 {
			line += "; note: " + boundRunesAndBytes(note, idleBoardNoteRunes, rem)
		}
	}
	return boundIdleBytes(line, idleBoardSummaryCap)
}

func tailBoundedLines(lines []string, maxBytes int) []string {
	var kept []string
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(oneLine(sanitizeUTF8(lines[i])))
		if line == "" {
			continue
		}
		cost := len(line) + 4
		if len(kept) == 0 && cost > maxBytes {
			kept = append(kept, boundIdleBytes(line, max(maxBytes-4, 32)))
			break
		}
		if used+cost > maxBytes {
			break
		}
		kept = append(kept, line)
		used += cost
	}
	slices.Reverse(kept)
	return kept
}

func boundIdleBytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ell = "…"
	if maxBytes <= len(ell) {
		return headCut(s, maxBytes)
	}
	return headCut(s, maxBytes-len(ell)) + ell
}

func boundRunesAndBytes(s string, maxRunes, maxBytes int) string {
	const ell = "…"
	if utf8.RuneCountInString(s) <= maxRunes && len(s) <= maxBytes {
		return s
	}
	limit := maxRunes
	if limit > 1 {
		limit--
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		rl := utf8.RuneLen(r)
		if count >= limit || b.Len()+rl > maxBytes-len(ell) {
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String() + ell
}
