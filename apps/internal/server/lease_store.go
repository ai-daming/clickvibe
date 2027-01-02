package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
)

// Claim writers serialize lease mutations without holding the lease table
// across I/O. Acquire the issue authority first whenever both are needed.
// The lease table protects the published snapshots, which are immutable.
func (s *Server) lockLeaseWriteContext(ctx context.Context, claim string) (func(), error) {
	return s.leaseWrites.acquire(ctx, lockKey{id: claim})
}

func (s *Server) lockLeaseWrite(claim string) func() {
	// A background context cannot cancel the wait.
	unlock, _ := s.lockLeaseWriteContext(context.Background(), claim)
	return unlock
}

// publishLease installs a snapshot under the table lock. The caller holds
// the claim writer and must leave the published snapshot immutable.
func (s *Server) publishLease(l *lease) {
	s.leases.Lock()
	s.active[l.Job.Claim] = l
	s.leases.Unlock()
}

// saveLease persists one mutated candidate and publishes it as the
// claim's committed state. The caller holds the claim's writer; a failed
// persist leaves the previously published state untouched.
func (s *Server) saveLease(l *lease) error {
	if err := s.persist(l); err != nil {
		return err
	}
	s.publishLease(l)
	return nil
}

// renewLease extends and commits a private candidate under the claim writer.
func (s *Server) renewLease(l *lease, runner runnerIdentity) error {
	now := s.now()
	// The claim remains the credential. A heartbeat identity can fill
	// in legacy ownership or refresh its name, but cannot move a lease
	// to a different Runner.
	if runner.id != "" && (l.RunnerID == "" || l.RunnerID == runner.id) {
		l.RunnerID, l.RunnerName = runner.id, runner.name
	}
	if !now.Before(l.Until) {
		// A late renewal resumes an expired lease: close the old open
		// segment at the lease's own expiry line so the expired gap is
		// never charged, then resume execution at this renewal instant.
		closeLeaseRun(l, l.Until)
		if leaseExecuting(l) {
			l.RunAt = now.UTC()
		}
	}
	l.Until = now.Add(ttl).UTC()
	return s.saveLease(l)
}

func leasePath(root, key string) string {
	return filepath.Join(root, "leases", key+".json")
}

func removeLeaseFile(root, key string) error {
	if err := os.Remove(leasePath(root, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// dropLeaseCommitted removes one claim's permission from disk before
// publishing the removal in memory. The caller holds the claim's writer;
// the table lock is held only for the pointer removal, never during the
// file I/O.
func (s *Server) dropLeaseCommitted(key string) error {
	if err := removeLeaseFile(s.root, key); err != nil {
		return err
	}
	s.leases.Lock()
	delete(s.active, key)
	s.leases.Unlock()
	return nil
}

// replaceLease stages the successor before retiring the old lease, then
// publishes the table swap atomically. The caller holds the old claim's
// writer and the issue's authority; the old file must be gone before the
// new one becomes visible, so a restart can never resurrect a preempted
// claim after its successor finishes. A failed commit restores the old
// JSON; a failed restoration joins the errors and keeps the table entry
// of the unrestorable old claim cleared.
func (s *Server) replaceLease(old, next *lease) error {
	staged, err := tempwrite.Stage(leasePath(s.root, next.Job.Claim), filepath.Join(s.root, "tmp"), 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(next)
	})
	if err != nil {
		return err
	}
	defer func() { tempwrite.Note(staged.Cancel()) }()
	key := old.Job.Claim
	if err := removeLeaseFile(s.root, key); err != nil {
		return err
	}
	if err := staged.Commit(); err != nil {
		if restoreErr := s.persist(old); restoreErr != nil {
			s.leases.Lock()
			delete(s.active, key)
			s.leases.Unlock()
			return errors.Join(err, restoreErr)
		}
		return err
	}
	s.leases.Lock()
	delete(s.active, key)
	s.active[next.Job.Claim] = next
	s.leases.Unlock()
	return nil
}
