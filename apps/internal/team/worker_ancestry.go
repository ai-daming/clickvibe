package team

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recordWorkerHandback validates the round ancestry, records the done event
// and writes the handed-back v2 progress entry as one serialized transition.
// The caller holds t.workerProgressMu across the whole call so an
// observation, withdrawal or adoption cannot change the evidence between
// validation and mutation. Git commands and event I/O still run outside
// t.mu.
func (t *team) recordWorkerHandback(ctx context.Context, m *member, res *workResult,
	recoveredHead, summary, workerDigest string, commits []string) error {
	source := protocol.WorkerSource{Session: t.session, Member: m.id, Delegation: res.deleg}

	t.mu.Lock()
	stopped := m.stopped || m.deleg != res.deleg
	withdrawn := t.progressWithdrawn[source]
	progressEnabled := t.job.Queue == nil && t.progressSaver != nil &&
		t.progressV2EnabledLocked() && m.role == "worker" && !m.stopped &&
		m.wt != "" && m.deleg == res.deleg
	t.ensureProgressWorkersLocked()
	idx := progressWorkerIndex(t.progressWorkers, source)
	entryExists := idx >= 0
	entryStart, entryHead := "", ""
	entryHandedBack := false
	if entryExists {
		entryStart = t.progressWorkers[idx].Start
		entryHead = t.progressWorkers[idx].Head
		entryHandedBack = t.progressWorkers[idx].HandedBack
	}
	t.mu.Unlock()

	if withdrawn || stopped {
		return t.handbackFailure("Worker handback rejected: round %s was stopped before handback at head %s",
			workerSourceSelector(source), res.head)
	}
	if entryExists && entryStart != res.start {
		return t.handbackFailure("Worker handback rejected: active round start %q differs from handback start %s for head %s",
			entryStart, res.start, res.head)
	}
	if entryExists && entryHandedBack && entryHead != res.head {
		return t.handbackFailure("Worker handback rejected: confirmed round head %s cannot move to head %s",
			entryHead, res.head)
	}
	if recoveredHead != "" {
		if err := t.verifyContinuationHead(ctx, res, recoveredHead); err != nil {
			return t.handbackFailure("%s", err.Error())
		}
	}
	observedHead := ""
	if entryExists {
		observedHead = entryHead
	}
	if err := t.verifyWorkerRoundAncestry(ctx, res.start, res.head, observedHead); err != nil {
		return err
	}
	// The result record carries the exact delivered commits, so the adoption
	// and the projection can bind them without parsing the summary.
	if err := t.logEvent(ctx, protocol.Event{Agent: m.id, Role: m.role, Delegation: res.deleg,
		Kind: "done", Text: summary, Commits: commits, WorkerDigest: workerDigest}); err != nil {
		return fmt.Errorf("record Worker handback: %w", err)
	}
	if !progressEnabled {
		return nil
	}

	t.mu.Lock()
	start, head := res.start, res.head
	if start == "" {
		start = m.start
	}
	if head == "" {
		head = start
	}
	if _, full := t.upsertProgressWorkerLocked(source, start, head, true); full {
		origin := res.origin
		if !origin.Valid() {
			origin = source
		}
		res.progressFullNote = fmt.Sprintf("development progress holds %d Worker sources; cannot save continuation %s at %s",
			protocol.ProgressMaxSources, workerSourceSelector(origin), head)
	}
	res.progressRecorded = true
	t.mu.Unlock()
	return nil
}

// verifyWorkerRoundAncestry checks the immutable round start and any active
// observed round head against the handed-back head in the trusted repo. It
// must run without holding t.mu.
func (t *team) verifyWorkerRoundAncestry(ctx context.Context, start, head, observedHead string) error {
	if !fullGitSHA(head) {
		return t.handbackFailure("Worker handback rejected: current head %q is not a full commit SHA", head)
	}
	requirements := []struct{ role, oid string }{{"round start", start}}
	if observedHead != "" {
		requirements = append(requirements, struct{ role, oid string }{"observed round head", observedHead})
	}
	for _, req := range requirements {
		if !fullGitSHA(req.oid) {
			return t.handbackFailure("Worker handback rejected: required %s %q is not a valid full commit SHA for head %s",
				req.role, req.oid, head)
		}
		kind, err := runCmd(ctx, []string{"git", "-C", t.repo, "cat-file", "-t", req.oid}, t.dir, "")
		if err != nil || strings.TrimSpace(kind) != "commit" {
			return t.handbackFailure("Worker handback rejected: required %s %s is not present as a commit in the claim repository (head %s)",
				req.role, req.oid, head)
		}
		ok, err := gitIsAncestor(ctx, t.repo, req.oid, head)
		if err != nil {
			return t.handbackFailure("Worker handback rejected: cannot verify required %s %s is an ancestor of head %s: %v",
				req.role, req.oid, head, err)
		}
		if !ok {
			return t.handbackFailure("Worker handback rejected: required %s %s is not an ancestor of head %s",
				req.role, req.oid, head)
		}
	}
	return nil
}

// handbackFailure renders a bounded, single-line, redacted handback error.
func (t *team) handbackFailure(format string, args ...any) error {
	return errors.New(oneLine(t.failureCauseText(fmt.Sprintf(format, args...))))
}
