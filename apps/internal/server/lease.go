package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// This refusal means the operation never ran. The Runner may tick the
// retained lease and retry the original request after a successful renewal.
var errLeaseExpired = fmt.Errorf("%w: lease expired", ErrStale)

type claimRunnerKey struct{}

type runnerIdentity struct {
	id, name string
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

// dropLeaseLocked removes permission from disk before publishing the
// removal in memory. The caller holds the project and lease locks.
func (s *Server) dropLeaseLocked(key string) error {
	if err := os.Remove(filepath.Join(s.root, "leases", key+".json")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.active, key)
	return nil
}

// Stage the successor before retiring the old lease. The old file must
// be gone before the new one becomes visible, so a restart can never
// resurrect a preempted claim after its successor finishes.
func (s *Server) replaceLeaseLocked(old, next *lease) error {
	path := filepath.Join(s.root, "leases", next.Job.Claim+".json")
	staged, err := tempwrite.Stage(path, filepath.Join(s.root, "tmp"), 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(next)
	})
	if err != nil {
		return err
	}
	defer func() { tempwrite.Note(staged.Cancel()) }()
	key := old.Job.Claim
	if err := s.dropLeaseLocked(key); err != nil {
		return err
	}
	if err := staged.Commit(); err != nil {
		if restoreErr := s.persist(old); restoreErr != nil {
			return errors.Join(err, restoreErr)
		}
		s.active[key] = old
		return err
	}
	return nil
}

func (s *Server) renewLeaseLocked(l *lease, runner runnerIdentity) error {
	n := *l
	// The claim remains the credential. A heartbeat identity can fill
	// in legacy ownership or refresh its name, but cannot move a lease
	// to a different Runner.
	if runner.id != "" && (n.RunnerID == "" || n.RunnerID == runner.id) {
		n.RunnerID, n.RunnerName = runner.id, runner.name
	}
	n.Until = s.now().Add(ttl).UTC()
	if err := s.persist(&n); err != nil {
		return err
	}
	*l = n
	return nil
}

func (s *Server) tick(ctx context.Context, key string, runner runnerIdentity) error {
	s.leases.Lock()
	l := s.active[key]
	if l == nil {
		s.leases.Unlock()
		return ErrStale
	}
	if s.now().Before(l.Until) {
		// Keep an active Team's heartbeat independent of slow project I/O.
		err := s.renewLeaseLocked(l, runner)
		s.leases.Unlock()
		return err
	}
	job := l.Job
	s.leases.Unlock()

	unlock, err := s.lockIssue(ctx, job.Project.Name, job.Issue.ID)
	if err != nil {
		return err
	}
	defer unlock()

	s.leases.Lock()
	l = s.active[key]
	if l == nil {
		s.leases.Unlock()
		return ErrStale
	}
	if s.now().Before(l.Until) {
		err := s.renewLeaseLocked(l, runner)
		s.leases.Unlock()
		return err
	}
	now := s.now()
	for other, lease := range s.active {
		if other != key && lease.matchesIssue(job.Project.Name, job.Issue.ID) && now.Before(lease.Until) {
			s.leases.Unlock()
			return ErrStale
		}
	}
	s.leases.Unlock()

	pr := s.projects[job.Project.Name]
	info, err := os.Lstat(filepath.Join(s.root, "leases", key+".json"))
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

	s.leases.Lock()
	defer s.leases.Unlock()
	// The issue lock prevents a claim, revocation or decision from
	// changing ownership between the check and this write.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.renewLeaseLocked(l, runner); err != nil {
		return err
	}
	l.snapshot = nil
	s.progressChanged(pr.Name, fresh, l.Started)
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
		if l.Job.Project.Name == project && !now.Before(l.Until) {
			expired[l.Job.Issue.ID] = key
		}
	}
	return expired
}

func (s *Server) dropLease(key string) error {
	if key == "" {
		return nil
	}
	s.leases.Lock()
	l := s.active[key]
	err := s.dropLeaseLocked(key)
	s.leases.Unlock()
	if err == nil && l != nil {
		// The drop is this lease's run-round boundary: settle its elapsed
		// time into the decision at the lease's own expiry line, so downtime
		// after the lease died never charges the issue. Every dropLease caller
		// holds the issue's keyed lock, and the failed settlement never fails
		// the drop. The lease is already gone, so a later release of the same
		// lease can never count the interval again.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		end := l.Until
		if now := s.now(); end.After(now) {
			end = now
		}
		s.settleRoundBestEffort(ctx, l.Job.Project, l.Job.Issue.ID, l, end)
	}
	return err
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
