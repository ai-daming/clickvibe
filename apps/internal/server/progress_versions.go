package server

import (
	"slices"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Requirement versions actually issued to one claim (#689): the claim-time
// Job.Digest is always valid, and every issue version a successful /exec/issue
// read returned to this exact live lease is recorded on the lease. Progress
// saves validate against that claim-scoped set, never the platform's current
// text, so an async save for an earlier issued edit still lands after
// a later edit while an unknown digest stays refused. The list travels with
// the persisted lease and is discarded with it on expiry or replacement.

// recordIssuedVersion records the digest of an issue version returned to
// this claim's live lease. It never revives an expired or released lease
// and ignores foreign reads. The issue read propagates a lease write error.
func (s *Server) recordIssuedVersion(key string, j p.Job, issue p.Issue) error {
	if issue.ID == "" || issue.ID != j.Issue.ID {
		return nil
	}
	version := digest(issue)
	unlock := s.lockLeaseWrite(key)
	defer unlock()
	cur, ok := s.leaseSnapshot(key)
	if !ok || cur.Released || cur.Job.Claim != key || !cur.matchesIssue(j.Project.Name, j.Issue.ID) || !s.now().Before(cur.Until) {
		return nil
	}
	if version == cur.Job.Digest || slices.Contains(cur.IssuedDigests, version) {
		return nil
	}
	n := cur
	n.IssuedDigests = append(slices.Clone(cur.IssuedDigests), version)
	return s.saveLease(&n)
}

// claimIssuedVersions snapshots the extra requirement versions issued to
// this exact live lease. The caller already holds the issue lock and
// rechecked the claim through locked; a lease gone by now is stale.
func (s *Server) claimIssuedVersions(key string, j p.Job) ([]string, error) {
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || l.Job.Claim != key || !l.matchesIssue(j.Project.Name, j.Issue.ID) {
		return nil, ErrStale
	}
	if !s.now().Before(l.Until) {
		return nil, errLeaseExpired
	}
	return slices.Clone(l.IssuedDigests), nil
}
