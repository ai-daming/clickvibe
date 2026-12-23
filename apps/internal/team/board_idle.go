package team

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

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
			m.prog != nil || hasDirectInput(t.inbox[m.id]) || pick != nil && !m.idleSince.Before(pick.idleSince) {
			continue
		}
		pick = m
	}
	if pick == nil {
		t.mu.Unlock()
		return
	}
	pick.idleSince = time.Time{}
	// Keep identity and permissions, never the task workspace, history,
	// mailbox, or mutable delegation state. Work may resume immediately.
	m := &member{id: pick.id, role: pick.role, argv: pick.argv, prof: pick.prof, deleg: pick.deleg}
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

	owned := toolNames(memberTools(t, m, true))
	if !owned["cv_board_post"] {
		return
	}
	for _, argv := range t.modelCandidates(m) {
		if _, cooled := t.cooldowns.get(argv, time.Now()); !cooled {
			t.runBoardVisit(ctx, m, argv, owned)
			return
		}
	}
}

func (t *team) runBoardVisit(ctx context.Context, m *member, argv []string, owned map[string]bool) {
	if ctx.Err() != nil {
		return
	}
	m.wt = filepath.Join(t.dir, "board", m.id)
	in := withBoardGuide(fmt.Sprintf("Agent: %s (%s)\n\nYou have a quiet moment while your team is working. Only the public board is in scope. Feel free to chat or simply finish without posting.", m.id, m.role), owned)
	s := &toolSession{ctx: ctx, team: t, me: m, reply: true, idleBoard: true, prog: newProgressTracker(), attempt: 1, receipts: map[string]receipt{}}
	t.logBestEffort(ctx, m.id, m.role, "model_in", "", in)
	_, out, err := s.run(argv, m.wt, in, launchSwitch{})
	outcome, cause := classifyLaunchOutcome(err, ctx.Err() == context.DeadlineExceeded, "", false, ctx.Err() == context.Canceled)
	t.finishLaunch(s.launch, outcome, cause, out, s.used)
	t.logBestEffort(t.wctx, m.id, m.role, "model_out", "", out)
	if err != nil && ctx.Err() == nil {
		t.logBestEffort(t.wctx, m.id, m.role, "note", "", "idle board visit: "+protocol.DiagnosticTail(err.Error()))
	}
}
