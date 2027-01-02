package server

import (
	"context"
	"log/slog"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Issue run timing (issue #677, 口径 B): the accumulated actually-executing
// time across all of an issue's run rounds. The clock follows execution
// facts, not the mere existence of a lease:
//   - A Team round starts at the Team's start event (lease Started), never
//     at claim admission: the starting phase is not execution.
//   - An open Lead question stops the clock while the lease is retained;
//     answering it resumes the clock from the answer instant.
//   - A merge-queue verification has no Team start event: its lease is
//     admitted inside the Runner's claim request and begins executing at
//     once. The lane wait before dispatch holds no lease and never counts.
//   - A late renewal of an expired lease counts the old segment only up to
//     the lease's own Until and resumes at the renewal instant, so the
//     expired gap is never charged. Every release or expiry reclaim settles
//     at the latest lease Until boundary.
//
// A lease keeps its closed segments and the start of its open segment so a
// restart resumes the same clock. Those fields ride only the existing rare
// lease writes (start, question/answer, renewal) — never a new heartbeat
// decision write. At a round boundary the lease's total folds into
// decision.RunSeconds through the decision's existing atomic CAS save
// before the lease is removed; RunSettled names the settled round token so
// an ambiguous save or a crash between the save and the lease removal is
// idempotent and recoverable without double counting.

// roundSeconds measures one closed segment. A boundary before the segment
// start (clock skew, a zero stamp) contributes nothing rather than ever
// producing a negative delta or losing an already-settled total.
func roundSeconds(start, end time.Time) int {
	if start.IsZero() || !end.After(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}

// leaseExecuting reports whether the lease is currently in an executing
// phase: a Team has confirmed its start and has no open question, or this
// is a mechanical queue verification (which has no Lead turn to start).
func leaseExecuting(l *lease) bool {
	if l == nil || l.Released || l.QuestionID != "" {
		return false
	}
	if l.Job.Queue != nil {
		return true
	}
	return l.Started
}

// runOpenStart reports when the lease's open executing segment began, or
// zero when no segment is open (unstarted, or stopped on an open question).
// A lease persisted by an older Server has no run tracking: once it had
// actually started, its claim stamp is the best available start.
func runOpenStart(l *lease) time.Time {
	if l == nil || l.QuestionID != "" {
		return time.Time{}
	}
	if !l.RunAt.IsZero() {
		return l.RunAt
	}
	if l.RunTracked {
		return time.Time{}
	}
	if l.Started || l.Job.Queue != nil {
		if !l.ClaimedAt.IsZero() {
			return l.ClaimedAt
		}
	}
	return time.Time{}
}

// leaseHasTiming reports whether this lease ever entered an executing
// phase. An unstarted Team claim (still in the starting phase) carries no
// run time and closing it must not create a decision write.
func leaseHasTiming(l *lease) bool {
	if l == nil {
		return false
	}
	return l.RunTracked || l.Started || l.Job.Queue != nil || l.RunSeconds != 0 || !l.RunAt.IsZero()
}

// closeLeaseRun closes the lease's open segment at end, truncated at the
// lease's own latest expiry line. It is idempotent once RunAt is cleared.
func closeLeaseRun(l *lease, end time.Time) {
	if l == nil {
		return
	}
	if start := runOpenStart(l); !start.IsZero() {
		if !l.Until.IsZero() && end.After(l.Until) {
			end = l.Until
		}
		if l.RunSeconds < 0 {
			l.RunSeconds = 0
		}
		l.RunSeconds += roundSeconds(start, end)
		l.RunTracked = true
	}
	l.RunAt = time.Time{}
}

// openLeaseRun starts the lease's open segment at now when the lease is
// executing and still live. A paused or expired lease opens no segment.
func openLeaseRun(l *lease, now time.Time) {
	if l == nil || !leaseExecuting(l) || !l.RunAt.IsZero() {
		return
	}
	if !l.Until.IsZero() && !now.Before(l.Until) {
		return
	}
	l.RunAt = now.UTC()
	l.RunTracked = true
}

// leaseRoundSeconds settles one ended round: the lease's closed segments
// plus its open segment, truncated at the lease's latest expiry line so a
// late release, a reaped replacement or downtime after the lease died can
// never charge past the boundary the lease itself recorded.
func leaseRoundSeconds(l *lease, end time.Time) int {
	if l == nil {
		return 0
	}
	if !l.Until.IsZero() && end.After(l.Until) {
		end = l.Until
	}
	total := l.RunSeconds
	if total < 0 {
		total = 0
	}
	if start := runOpenStart(l); !start.IsZero() {
		total += roundSeconds(start, end)
	}
	return total
}

// projectItemRun exposes one issue clock. An expired lease contributes
// through its expiry even before a writer has folded it into RunSeconds.
func projectItemRun(it *p.Item, d decision, l *lease, now time.Time, canExecute bool) {
	it.RunSeconds = max(0, d.RunSeconds)
	if !leaseHasTiming(l) || l.Job.Claim == "" || d.RunSettled == l.runToken() {
		return
	}
	if l.Released || !now.Before(l.Until) {
		it.RunSeconds += leaseRoundSeconds(l, now)
		return
	}
	it.RunSeconds += max(0, l.RunSeconds)
	if canExecute && leaseExecuting(l) {
		if start := runOpenStart(l); !start.IsZero() {
			start, until := start.UTC(), l.Until.UTC()
			it.RunStartedAt, it.RunUntil = &start, &until
		}
	}
}

// runToken names the lease's current unsettled round. Every claim starts a
// fresh token; a lease revived after its previous token was already settled
// (a failed replacement or a crash between settlement and lease removal)
// rotates to a new token so continuation time can be counted again.
func (l *lease) runToken() string {
	if l == nil {
		return ""
	}
	if l.RunID != "" {
		return l.RunID
	}
	return l.Job.Claim
}

// settledRun holds only the public session association and its measured
// contribution. A continued legacy session can have an unrecorded prefix.
type settledRun struct {
	Session    string `json:"session"`
	Seconds    int    `json:"seconds"`
	Incomplete bool   `json:"incomplete,omitempty"`
}

// applyLeaseRun folds one lease round into d at end. The RunSettled marker
// makes the fold idempotent: an already-settled token is never added again,
// and a corrupt negative legacy total never subtracts.
func applyLeaseRun(d *decision, l *lease, end time.Time) bool {
	if d == nil || l == nil || !leaseHasTiming(l) {
		return false
	}
	token := l.runToken()
	if token == "" || d.RunSettled == token {
		return false
	}
	if d.RunSeconds < 0 {
		d.RunSeconds = 0
	}
	delta := leaseRoundSeconds(l, end)
	d.RunSeconds += delta
	d.RunSettled = token
	session := p.RunSession(l.Job.Claim)
	for i := range d.RunRounds {
		if d.RunRounds[i].Session == session {
			d.RunRounds[i].Seconds += delta
			return true
		}
	}
	d.RunRounds = append(d.RunRounds, settledRun{
		Session: session, Seconds: delta,
		// A rotated token proves an earlier settlement for this same
		// claim. If it has no breakdown, only the continuation is known.
		Incomplete: l.RunID != "",
	})
	return true
}

// settleRunDecision persists one ended round into the decision through the
// decision's atomic CAS save. The decision is re-read on every attempt and
// the RunSettled marker makes retries idempotent, so an ambiguous write can
// never double count. Caller holds the issue's keyed lock when it exists.
func (s *Server) settleRunDecision(ctx context.Context, pr p.Project, id string, l *lease, end time.Time) (decision, error) {
	if l == nil || !leaseHasTiming(l) {
		return decision{}, nil
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return decision{}, err
		}
		d, err := readDecision(ctx, pr, id)
		if err != nil {
			return decision{}, err
		}
		if !applyLeaseRun(&d, l, end) {
			return d, nil
		}
		if s.runSaveFault != nil {
			if err := s.runSaveFault(pr.Name, id); err != nil {
				lastErr = err
				continue
			}
		}
		if err := d.save(ctx, pr, id); err != nil {
			lastErr = err
			continue
		}
		return d, nil
	}
	return decision{}, lastErr
}

// leaseSnapshot returns a copy of the active lease under the lease lock.
func (s *Server) leaseSnapshot(key string) (lease, bool) {
	if key == "" {
		return lease{}, false
	}
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil {
		return lease{}, false
	}
	return *l, true
}

// applyLeaseRunToDecision folds an active lease's elapsed time into a
// decision transition the caller is about to save, keeping one atomic
// decision write for the transition. The same save records that this
// ordinary task lease's round ended here (#1024 F2): a crash before the
// lease file is removed must not let the same claim settle again, while a
// timing-only settleRunDecision (no ended transition) never sets the
// marker and keeps lease renewal recovery intact.
func (s *Server) applyLeaseRunToDecision(d *decision, key string, end time.Time) {
	if d == nil || key == "" {
		return
	}
	l, ok := s.leaseSnapshot(key)
	if !ok {
		return
	}
	applyLeaseRun(d, &l, end)
	if l.Job.Queue == nil {
		d.LeaseSettled = leaseSettledMarker(key)
	}
}

// leaseSettledMarker is the opaque decision marker for one ended ordinary
// task lease: a hash, never the claim credential itself.
func leaseSettledMarker(key string) string {
	return hash("lease-settled", key)
}

// leaseRoundEnded reports whether decision d already records an ended
// round for this ordinary task lease, so no replayed finish or late
// renewal may act for it again (#1024 F2). The explicit marker is
// authoritative. Older records saved before it existed carry only
// RunSettled: it counts only together with a terminal decision state, so
// a timing-only settlement of a still-running lease remains recoverable
// through the existing run-token rotation.
func taskLeaseSettled(d decision, l lease) bool {
	return d.Hold != "" || leaseRoundEnded(d, l)
}

func leaseRoundEnded(d decision, l lease) bool {
	if l.Job.Claim == "" || l.Job.Queue != nil {
		return false
	}
	if d.LeaseSettled != "" && d.LeaseSettled == leaseSettledMarker(l.Job.Claim) {
		return true
	}
	if d.EnvGap != nil && d.EnvGap.Unconfirmed && d.Wait != nil && d.Wait.Kind == "env" {
		// Older live unconfirmed-handoff records are already conservatively
		// blocked from every automatic claim; an old lease residue for one
		// must not replay finish or revive through expiry either.
		return true
	}
	if d.RunSettled != l.runToken() {
		return false
	}
	return d.Wait != nil || d.Hold != "" || d.Handoff != nil || d.Lane != nil ||
		(d.Delivery != nil && (d.Delivery.Pending != "" || d.Delivery.PR.Head != ""))
}

// revokeLeaseTombstone keeps a lease that could not be settled or removed
// as an expired, non-renewable residue carrying its timing. A later
// reclaim or restart settles it through the idempotent decision marker and
// then deletes it. The lease is already unusable by its former Team.
// Caller holds the claim's writer; the published state is replaced with
// the tombstone regardless of the persist outcome, mirroring the previous
// fail-closed memory behavior.
func (s *Server) revokeLeaseTombstone(key string, end time.Time) {
	l, ok := s.leaseSnapshot(key)
	if !ok {
		return
	}
	cp := l
	cp.Released = true
	cp.Until = end
	s.publishLease(&cp)
	if err := s.persist(&cp); err != nil {
		slog.Warn("run timing lease revocation failed", "project", cp.Job.Project.Name, "issue", cp.Job.Issue.ID, "err", Safe(err))
	}
}
