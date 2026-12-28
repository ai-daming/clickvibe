package team

import (
	"context"
	"fmt"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (t *team) stopWorker(ctx context.Context, out operation) {
	t.workerProgressMu.Lock()
	t.mu.Lock()
	recovered, err := t.recoveredSelectionLocked(out.To)
	if err != nil {
		t.mu.Unlock()
		t.workerProgressMu.Unlock()
		t.note("lead", err.Error())
		return
	}
	member := t.members[out.To]
	var source *protocol.WorkerSource
	var covered []*workResult
	var removeSources []protocol.WorkerSource
	var extraStops []protocol.WorkerSource
	addRemove := func(s protocol.WorkerSource) {
		if s.Valid() {
			removeSources = append(removeSources, s)
		}
	}
	if recovered != nil {
		if !t.recoveredPendingLocked(recovered) {
			status := t.recoveredStatusLocked(recovered)
			t.mu.Unlock()
			t.workerProgressMu.Unlock()
			t.note("lead", fmt.Sprintf("cannot withdraw %s: %s", out.To, status))
			return
		}
		out.To = recovered.id
		member = t.continuedWorkerLocked(recovered)
		source = &recovered.source
		covered = t.coveredPredecessorsLocked(recovered)
		recovered.withdrawn = true
		addRemove(recovered.source)
		for _, r := range covered {
			addRemove(r.source)
		}
	}
	d := 0
	sceneWT := ""
	state := ""
	if member != nil && member.role == "worker" {
		d = member.deleg
		if member.recovered != nil {
			covered = t.coveredPredecessorsLocked(member.recovered)
			member.recovered.withdrawn = true
			source = &member.recovered.source
			addRemove(member.recovered.source)
			for _, r := range covered {
				addRemove(r.source)
			}
			member.recovered = nil
		}
		if d > 0 {
			addRemove(protocol.WorkerSource{Session: t.session, Member: member.id, Delegation: d})
		}
		for _, s := range t.currentSessionWorkerSourcesLocked(member.id) {
			addRemove(s)
			if s.Delegation != d {
				extraStops = append(extraStops, s)
			}
		}
		member.sync = workerSyncState{}
		sceneWT = member.wt
		if member.running {
			state = "running"
		} else if t.busy[out.To] {
			state = "queued"
		}
		if t.busy[out.To] && member.stop != nil {
			member.stop()
			member.stop = nil
		}
		t.interruptBoardLocked(member.id)
		member.stopped = true
		member.invalidateNativeSession()
		// The live claim window closes with the member: a revived
		// session binds its own, so a stopped session's late receipts
		// never move delivery progress (#735).
		member.mbActive = nil
		// Withdraw any pending result, with or without commits.
		delete(t.res, out.To)
		// Drop undelivered messages too: the inbox is closed from here
		// on, so a revival under the same ID starts clean instead of
		// replaying instructions meant for the withdrawn round.
		delete(t.inbox, out.To)
	}
	for _, r := range covered {
		r.withdrawn = true
	}
	removed := t.removeProgressWorkersLocked(removeSources)
	t.mu.Unlock()
	t.workerProgressMu.Unlock()
	if member != nil && member.role == "worker" {
		// The withdrawal destroys the member's round and eventually its
		// worktree: preserve the unintegrated state as a scene record
		// before the workspace cleanup can erase it.
		t.captureScene(member, nil, time.Time{}, "withdrawn",
			"withdrawn by lead: "+oneLine(out.Summary), "",
			sceneWorktreeGap(sceneWT)...)
		// The withdrawal effect, as its own lifecycle record: when it landed
		// (running or queued), that the pending result and the undelivered
		// inbox were dropped, and the Lead's summary.
		cause := "undelivered inbox dropped, pending result withdrawn"
		switch state {
		case "running":
			cause = "stopped while running: session cancelled, " + cause
		case "queued":
			cause = "stopped while queued: " + cause
		}
		summary, _ := t.evidenceBody(out.Summary)
		t.emitLifecycle(member, "withdrawn", cause, map[string]string{
			"bodies/summary.txt":    summary,
			"bodies/delegation.txt": fmt.Sprintf("%d", d),
		})
	}
	// The withdrawal is recorded against the delegation round it
	// stopped, so history stays attributed after a later revival of
	// the same member ID.
	for _, r := range covered {
		// Persist predecessors first so an interrupted withdrawal can't
		// close the successor and reopen their original drafts.
		if err := t.logEvent(ctx, protocol.Event{Agent: "lead", Role: "lead", Kind: "stop",
			To: r.id, Text: out.Summary, WorkerSource: &r.source}); err != nil {
			return
		}
	}
	// Earlier unintegrated delegations of the same live member are
	// predecessors too; their stop evidence names each acting round so
	// the cleared snapshot may remove their Worker entries.
	for _, s := range extraStops {
		s := s
		if err := t.logEvent(ctx, protocol.Event{Agent: "lead", Role: "lead", Kind: "stop",
			To: s.Member, Delegation: s.Delegation, Text: out.Summary}); err != nil {
			return
		}
	}
	if err := t.logEvent(ctx, protocol.Event{Agent: "lead", Role: "lead", Kind: "stop", To: out.To, Text: out.Summary, Delegation: d, WorkerSource: source}); err != nil {
		return
	}
	// The confirmed stop evidence is durable before the cleared snapshot
	// supersedes any pending/in-flight Worker head.
	if removed && t.progressSaver != nil {
		t.queueV2Progress(ctx)
	}
}
