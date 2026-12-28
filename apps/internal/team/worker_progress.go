package team

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Worker incremental progress sync (#803).
//
// A Worker executes tools in its own private clone. After a tool returns
// (native shell or cv_exec, success or failure), observeWorkerTool reads
// the clone's committed HEAD and status, imports only committed objects
// into the claim repository, and queues the latest complete v2 progress
// snapshot on the claim's serial devProgress saver. Uncommitted files never
// enter a snapshot. Lifecycle points (assign/continuation, cv_done handback,
// adoption and withdrawal) update the same Workers list so one complete
// snapshot always describes the latest confirmed state.
//
// Locking and ordering:
//   - member.sync and the canonical progressWorkers list are guarded by t.mu.
//   - workerProgressMu serializes Worker progress ancestry validation and
//     progressWorkers/progressWithdrawn mutations (observation apply, cv_done
//     handback, withdrawal, adoption sync); it is acquired before t.mu and
//     never while holding t.mu.
//   - Git inspection/import and uploads never run under t.mu.
//   - Every snapshot is built under t.mu and handed to devProgress while
//     t.progressMu is held; devProgress serializes uploads and coalesces to
//     the newest requested state. Its confirmation callback re-checks the
//     member's clone and delegation round before advancing the confirmed
//     boundary.
//   - "locally committed" (clone HEAD) and "server confirmed" (sync.head)
//     stay distinct; a failed upload keeps the previous confirmed boundary,
//     reports a bounded redacted phase+cause diagnostic, and never affects
//     the task result.
//   - Only an executing dispatched Worker (role worker, live private clone,
//     own delegation round) is observed. Discussion/verification copies,
//     Lead, Reviewer and check copies never sync.

func (t *team) progressV2EnabledLocked() bool {
	return t.progressInitial.Start != "" || t.job.ProgressFormat == protocol.ProgressFormatV2
}

// queueV2Progress requests the latest complete v2 snapshot for the claim.
// All lifecycle updates (tool observation, handback, adoption, withdrawal)
// go through this one serial path.
func (t *team) queueV2Progress(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil {
		return
	}
	if t.job.Queue != nil || t.progressSaver == nil {
		return
	}
	t.progressMu.Lock()
	defer t.progressMu.Unlock()
	if t.progressClosed {
		return
	}
	t.requestV2ProgressLocked(ctx)
}

// requestV2ProgressLocked builds and queues the latest complete snapshot.
// The caller holds t.progressMu and t.mu is not held.
func (t *team) requestV2ProgressLocked(ctx context.Context) {
	t.workerProgressMu.Lock()
	t.mu.Lock()
	if !t.progressV2EnabledLocked() || t.progressSaver == nil || t.job.Queue != nil {
		t.mu.Unlock()
		t.workerProgressMu.Unlock()
		return
	}
	t.syncAdoptedProgressWorkersLocked()
	meta, ok := t.buildV2MetaLocked()
	var guards map[protocol.WorkerSource]workerProgressRound
	if ok {
		guards = t.workerProgressGuardsLocked(meta.Workers)
	}
	t.mu.Unlock()
	t.workerProgressMu.Unlock()
	if !ok || protocol.ProgressCommitMetaValid(meta) != nil {
		return
	}
	if saved := t.progressInitial.ResumeHead(); saved != "" && saved != meta.ResumeHead() {
		contains, err := gitIsAncestor(ctx, t.repo, saved, meta.ResumeHead())
		if err != nil {
			t.note("lead", "development progress save: "+t.failureCauseText(err.Error()))
			return
		}
		if !contains {
			// A startup conflict left the original snapshot recoverable.
			return
		}
	}
	p := t.ensureProgressLocked()
	p.requestWithGuards(meta, guards)
	// The snapshot the claim would bind a cross-platform verification
	// request to (#828): its resume head and baseline.
	t.pvHead, t.pvBase = meta.ResumeHead(), meta.Base
}

func (t *team) currentSessionWorkerSourcesLocked(member string) []protocol.WorkerSource {
	t.ensureProgressWorkersLocked()
	var out []protocol.WorkerSource
	for _, w := range t.progressWorkers {
		if w.Session == t.session && w.Member == member {
			out = append(out, w.Source())
		}
	}
	return out
}

func (t *team) buildV2MetaLocked() (protocol.ProgressCommitMeta, bool) {
	base := t.job.Base
	if base == "" {
		base = t.progressInitial.Base
	}
	start := t.progressStart
	if start == "" {
		start = t.base
	}
	if start == "" {
		start = base
	}
	cand := ""
	switch {
	case t.base != "" && t.base != base &&
		(t.base != start || t.progressInitial.Candidate != ""):
		// Preserve an already restored candidate (even when it is also the
		// recovery start), and a newer integrated candidate descending it.
		cand = t.base
	case t.base != "" && t.base == base && start != base:
		start = t.base
	}
	workers := make([]protocol.ProgressWorker, len(t.progressWorkers))
	copy(workers, t.progressWorkers)
	if cand == "" {
		for i := range workers {
			workers[i].AdoptedBy = ""
		}
	}
	meta := protocol.ProgressCommitMeta{
		Start: start, Candidate: cand, Base: base, Digest: t.job.Digest, Workers: workers,
	}
	return meta, start != "" && base != ""
}

func (t *team) workerProgressGuardsLocked(workers []protocol.ProgressWorker) map[protocol.WorkerSource]workerProgressRound {
	var guards map[protocol.WorkerSource]workerProgressRound
	for _, w := range workers {
		if w.Session != t.session {
			continue
		}
		m := t.members[w.Member]
		if m == nil || m.role != "worker" || m.stopped || m.deleg != w.Delegation || m.wt == "" {
			continue
		}
		if guards == nil {
			guards = map[protocol.WorkerSource]workerProgressRound{}
		}
		guards[w.Source()] = workerProgressRound{wt: m.wt, deleg: m.deleg}
	}
	return guards
}

// onProgressSaveResult advances each live member's server-confirmed
// boundary only after a snapshot containing its round is confirmed, and
// drops stale callbacks whose clone or round no longer matches.
func (t *team) onProgressSaveResult(meta protocol.ProgressCommitMeta, guards map[protocol.WorkerSource]workerProgressRound, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, w := range meta.Workers {
		source := w.Source()
		guard, ok := guards[source]
		if !ok {
			continue
		}
		m := t.members[source.Member]
		if m == nil || m.role != "worker" || m.stopped || m.deleg != source.Delegation ||
			m.deleg != guard.deleg || m.wt == "" || m.wt != guard.wt {
			continue
		}
		if err != nil {
			if m.sync.seenValid && m.sync.seenHead == w.Head {
				m.sync.seenValid = false // retry on the next observation
			}
			continue
		}
		m.sync.head = w.Head
		if m.sync.seenValid && m.sync.seenHead == w.Head {
			m.sync.clean = m.sync.seenClean
		}
	}
}

func (t *team) ensureProgressWorkersLocked() {
	if t.progressWorkers == nil {
		t.progressWorkers = append([]protocol.ProgressWorker{}, t.progressInitial.Workers...)
	}
}

func progressWorkerIndex(workers []protocol.ProgressWorker, source protocol.WorkerSource) int {
	for i := range workers {
		if workers[i].Source() == source {
			return i
		}
	}
	return -1
}

// upsertProgressWorkerLocked adds or advances one live Worker round entry.
// A confirmed entry's Start, HandedBack and AdoptedBy are never reversed.
// It returns changed=false, full=true when a new source cannot fit within
// the protocol's bounded source list.
func (t *team) upsertProgressWorkerLocked(source protocol.WorkerSource, start, head string, handedBack bool) (changed, full bool) {
	t.ensureProgressWorkersLocked()
	if !source.Valid() || !fullGitSHA(start) || !fullGitSHA(head) || t.progressWithdrawn[source] {
		return false, false
	}
	start, head = strings.TrimSpace(start), strings.TrimSpace(head)
	if i := progressWorkerIndex(t.progressWorkers, source); i >= 0 {
		e := &t.progressWorkers[i]
		if e.Start != start {
			// A confirmed/observed round keeps its recorded start; a changed
			// start is a different source/delegation.
			return false, false
		}
		if e.HandedBack && head != e.Head {
			return false, false
		}
		if e.Head != head {
			e.Head = head
			changed = true
		}
		if handedBack && !e.HandedBack {
			e.HandedBack = true
			changed = true
		}
		return changed, false
	}
	if len(t.progressWorkers) >= protocol.ProgressMaxSources {
		return false, true
	}
	t.progressWorkers = append(t.progressWorkers, protocol.ProgressWorker{
		Session: source.Session, Member: source.Member, Delegation: source.Delegation,
		Start: start, Head: head, HandedBack: handedBack,
	})
	return true, false
}

// syncAdoptedProgressWorkersLocked carries every adopted source into the
// same Workers list, filling AdoptedBy on an existing entry or appending a
// handback entry when a recovered continuation was adopted.
func (t *team) syncAdoptedProgressWorkersLocked() {
	t.ensureProgressWorkersLocked()
	index := make(map[protocol.WorkerSource]int, len(t.progressWorkers))
	for i, w := range t.progressWorkers {
		index[w.Source()] = i
	}
	for _, r := range t.adopted {
		if r.adoptedAt == "" {
			continue
		}
		source := r.source
		if source == (protocol.WorkerSource{}) && r.id != "" && r.deleg > 0 {
			source = protocol.WorkerSource{Session: t.session, Member: r.id, Delegation: r.deleg}
		}
		if t.progressWithdrawn[source] {
			continue
		}
		if i, ok := index[source]; ok {
			if t.progressWorkers[i].AdoptedBy == "" {
				t.progressWorkers[i].AdoptedBy = r.adoptedAt
			}
			continue
		}
		full := len(t.progressWorkers) >= protocol.ProgressMaxSources
		if !full && source.Valid() && fullGitSHA(r.start) && fullGitSHA(r.head) {
			index[source] = len(t.progressWorkers)
			t.progressWorkers = append(t.progressWorkers, protocol.ProgressWorker{
				Session: source.Session, Member: source.Member, Delegation: source.Delegation,
				Start: r.start, Head: r.head, HandedBack: true, AdoptedBy: r.adoptedAt,
			})
			continue
		}
		// At capacity, record adoption of the predecessor only when its
		// original round had already handed back that exact head.
		if r.origin.Valid() && !t.progressWithdrawn[r.origin] {
			if i, ok := index[r.origin]; ok && t.progressWorkers[i].HandedBack && t.progressWorkers[i].AdoptedBy == "" {
				t.progressWorkers[i].AdoptedBy = r.adoptedAt
			}
		}
	}
}

// removeProgressWorkersLocked removes the sources named by confirmed stop
// events from the snapshot's Workers list. Removing the last entry leaves a
// valid v2 snapshot with an empty Workers list, which is still synced.
func (t *team) removeProgressWorkersLocked(sources []protocol.WorkerSource) bool {
	if len(sources) == 0 {
		return false
	}
	t.ensureProgressWorkersLocked()
	drop := make(map[protocol.WorkerSource]bool, len(sources))
	for _, s := range sources {
		if s.Valid() {
			drop[s] = true
		}
	}
	if len(drop) == 0 {
		return false
	}
	if t.progressWithdrawn == nil {
		t.progressWithdrawn = map[protocol.WorkerSource]bool{}
	}
	for s := range drop {
		t.progressWithdrawn[s] = true
	}
	kept := t.progressWorkers[:0]
	for _, w := range t.progressWorkers {
		if drop[w.Source()] {
			continue
		}
		kept = append(kept, w)
	}
	changed := len(kept) != len(t.progressWorkers)
	t.progressWorkers = kept
	return changed
}

func (t *team) noteWorkerProgressFull(member string, deleg int, head string) {
	t.note("lead", fmt.Sprintf("development progress holds %d Worker sources; cannot save continuation %s at %s",
		protocol.ProgressMaxSources, workerSourceSelector(protocol.WorkerSource{Session: t.session, Member: member, Delegation: deleg}), head))
}
