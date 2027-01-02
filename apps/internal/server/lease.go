package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// This refusal means the operation never ran. The Runner may tick the
// retained lease and retry the original request after a successful renewal.
var errLeaseExpired = fmt.Errorf("%w: lease expired", ErrStale)

type claimRunnerKey struct{}

// claimObservationKey carries one authenticated claim poll's optional,
// validated environment observation (Issue #1025 wave 2). It is evidence
// about the polling machine's environment as of this poll; the lease's
// authenticated RunnerID stays the machine identity. A poll without a body
// or with an invalid observation carries no value here.
type claimObservationKey struct{}

type runnerIdentity struct {
	id, name string
}

// claimObservationOf reads the authenticated poll's optional environment
// observation; nil when none traveled or none survived validation.
func claimObservationOf(ctx context.Context) *p.EnvObservation {
	obs, _ := ctx.Value(claimObservationKey{}).(*p.EnvObservation)
	return obs
}

// claimRunnerOf reads the authenticated poll's Runner identity; the zero
// value when none traveled.
func claimRunnerOf(ctx context.Context) runnerIdentity {
	r, _ := ctx.Value(claimRunnerKey{}).(runnerIdentity)
	return r
}

func (l *lease) matchesIssue(project, issue string) bool {
	return l.Job.Project.Name == project && l.Job.Issue.ID == issue
}

// issueLeaseKey includes an expired lease so explicit decisions revoke it.
func (s *Server) issueLeaseKey(project, issue string) string {
	s.leases.Lock()
	defer s.leases.Unlock()
	for k, l := range s.active {
		if l.matchesIssue(project, issue) {
			return k
		}
	}
	return ""
}

func (s *Server) tick(ctx context.Context, key string, runner runnerIdentity) error {
	// An active heartbeat only needs its own claim writer.
	unlockLease, err := s.lockLeaseWriteContext(ctx, key)
	if err != nil {
		return err
	}
	l, ok := s.leaseSnapshot(key)
	if !ok || l.Released {
		unlockLease()
		return ErrStale
	}
	if s.now().Before(l.Until) {
		// Keep an active Team's heartbeat independent of slow project I/O.
		err := s.renewLease(&l, runner)
		unlockLease()
		return err
	}
	job := l.Job
	// The expired branch releases the claim writer before waiting for the
	// issue's authority, then reacquires it for the committed recovery
	// write below.
	unlockLease()

	unlock, err := s.lockIssue(ctx, job.Project.Name, job.Issue.ID)
	if err != nil {
		return err
	}
	defer unlock()

	unlockLease, err = s.lockLeaseWriteContext(ctx, key)
	if err != nil {
		return err
	}
	l, ok = s.leaseSnapshot(key)
	if !ok || l.Released {
		unlockLease()
		return ErrStale
	}
	if s.now().Before(l.Until) {
		err := s.renewLease(&l, runner)
		unlockLease()
		return err
	}
	unlockLease()
	expired := l
	now := s.now()
	s.leases.Lock()
	for other, lease := range s.active {
		if other != key && lease.matchesIssue(job.Project.Name, job.Issue.ID) && now.Before(lease.Until) {
			s.leases.Unlock()
			return ErrStale
		}
	}
	s.leases.Unlock()

	pr := s.projects[job.Project.Name]
	info, err := os.Lstat(leasePath(s.root, key))
	if errors.Is(err, os.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if policy(pr) != policy(job.Project) {
		return ErrStale
	}
	d, err := readDecision(ctx, pr, job.Issue.ID)
	if err != nil {
		return err
	}
	if job.Queue != nil {
		if d.Hold != "queue" || d.Lane == nil || d.Lane.Stage != laneVerify || d.Lane.Claim != key {
			return ErrStale
		}
	} else if d.Hold != "" || (d.Delivery != nil && d.Delivery.Pending != "") {
		return ErrStale
	} else if leaseRoundEnded(d, expired) {
		// The round already settled terminally but its lease file stayed on
		// disk. Never rotate the token and revive it as a live renewal;
		// leave the residue for dispatch's expired-lease replacement so a
		// fresh lease can continue normally.
		return ErrStale
	}
	fresh, err := s.hosts[pr.Name].Get(ctx, job.Issue.ID)
	if errors.Is(err, p.ErrIssueNotFound) {
		return ErrStale
	}
	if err != nil {
		return err
	}
	if fresh.ID != job.Issue.ID || !admits(pr, fresh) {
		return ErrStale
	}
	if err := s.eligible(ctx, pr, fresh); err != nil {
		if errors.Is(err, errBlocked) {
			return ErrStale
		}
		return err
	}

	// The issue lock prevents a claim, revocation or decision from
	// changing ownership between the check and this write; the claim
	// writer serializes the committed mutation itself.
	if err := ctx.Err(); err != nil {
		return err
	}
	unlockW, err := s.lockLeaseWriteContext(ctx, key)
	if err != nil {
		return err
	}
	defer unlockW()
	l, ok = s.leaseSnapshot(key)
	if !ok || l.Released {
		return ErrStale
	}
	cp := l
	if d.RunSettled == l.runToken() {
		// The previous round token was already settled before an
		// interrupted removal (a failed replacement or a crash between
		// the decision save and lease deletion). Rotate to a fresh token
		// and resume from this renewal instant so continuation time is
		// counted again without ever repeating the settled segment.
		cp.RunSeconds = 0
		cp.RunAt = time.Time{}
		cp.RunTracked = true
		cp.RunID = token()
	}
	cp.snapshot = nil
	if err := s.renewLease(&cp, runner); err != nil {
		return err
	}
	s.progressChanged(pr.Name, fresh, cp.Started)
	return nil
}

// expiredLeases is an issue-to-claim index for a single project scan.
// It is only a snapshot: claim admission re-checks each lease under the
// issue's keyed lock, so a lease may legitimately renew or disappear
// while the scan decides which tier to consider.
func (s *Server) expiredLeases(project string) map[string]string {
	s.leases.Lock()
	defer s.leases.Unlock()
	expired := map[string]string{}
	now := s.now()
	for key, l := range s.active {
		if l.Job.Project.Name == project && (l.Released || !now.Before(l.Until)) {
			expired[l.Job.Issue.ID] = key
		}
	}
	return expired
}

// dropLease settles and removes one claim's lease. Ownership changes run
// under the claim's own writer (plus the issue authority every caller
// already holds), so a live heartbeat can never renew a lease that is
// being settled concurrently, and other claims stay untouched.
func (s *Server) dropLease(key string) error {
	if key == "" {
		return nil
	}
	unlockLease := s.lockLeaseWrite(key)
	defer unlockLease()
	l, ok := s.leaseSnapshot(key)
	if !ok {
		return s.dropLeaseCommitted(key)
	}
	if !leaseHasTiming(&l) {
		// Starting phase only: no execution was counted; drop directly.
		return s.dropLeaseCommitted(key)
	}
	// Mark the lease unusable while settling so a live heartbeat cannot
	// renew it concurrently. Every dropLease caller holds the issue's keyed
	// lock.
	l.Released = true
	s.publishLease(&l)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	end := s.now()
	if l.Until.Before(end) {
		end = l.Until
	}
	// Persist the round into the decision BEFORE removing the lease. A
	// failed save keeps the lease as a revoked residue carrying its timing
	// so a later reclaim or restart retries idempotently instead of losing
	// the round; an already-settled token only needs the removal.
	if _, err := s.settleRunDecision(ctx, l.Job.Project, l.Job.Issue.ID, &l, end); err != nil {
		s.revokeLeaseTombstone(key, end)
		return err
	}
	if err := s.dropLeaseCommitted(key); err != nil {
		s.revokeLeaseTombstone(key, end)
		return err
	}
	return nil
}

// A host's open-issue listing can omit closed issues and issues that
// lost the required label. Check retained claims directly before relying
// on the list. A failed host read is no evidence of ineligibility. Each
// candidate takes its own keyed issue lock, nonblockingly: a busy issue
// is left to its holder, and the decision is reloaded under the lock so
// a concurrent renewal or revocation decides first.
func (s *Server) cleanIneligibleLeases(ctx context.Context, pr p.Project, expired map[string]string) error {
	var failures error
	for id, key := range expired {
		unlock, ok := s.tryLockIssue(ctx, pr.Name, id)
		if !ok {
			continue
		}
		d, err := readDecision(ctx, pr, id)
		if err != nil {
			unlock()
			failures = errors.Join(failures, err)
			continue
		}
		if d.Hold != "paused" && d.Hold != "cancelled" && d.Hold != "closed" {
			fresh, err := s.hosts[pr.Name].Get(ctx, id)
			if !errors.Is(err, p.ErrIssueNotFound) && (err != nil || fresh.ID != id || admits(pr, fresh)) {
				failures = errors.Join(failures, err)
				unlock()
				continue
			}
		}
		// The expired snapshot may predate a successful tick: revalidate
		// under the held issue authority that the exact key is still the
		// issue's lease and still expired before dropping it — a renewed
		// lease keeps its Runner and is left to its holder.
		if !s.retainedExpired(pr.Name, id, key) {
			unlock()
			continue
		}
		// The drop inside s.dropLease settles this expired lease's round at
		// the lease's own expiry line: the reclaim can neither lose the round
		// nor charge the downtime after it.
		if err := s.dropLease(key); err != nil {
			failures = errors.Join(failures, err)
			unlock()
			continue
		}
		delete(expired, id)
		unlock()
	}
	return failures
}
