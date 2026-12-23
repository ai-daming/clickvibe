package server

import (
	"log/slog"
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
// this claim's live lease. It never revives an expired or replaced lease and
// never records a foreign or failed read.
func (s *Server) recordIssuedVersion(key string, j p.Job, issue p.Issue) {
	if issue.ID == "" || issue.ID != j.Issue.ID {
		return
	}
	version := digest(issue)
	s.leases.Lock()
	defer s.leases.Unlock()
	l := s.active[key]
	if l == nil || l.Job.Claim != key || !l.matchesIssue(j.Project.Name, j.Issue.ID) || !s.now().Before(l.Until) {
		return
	}
	if version == l.Job.Digest || slices.Contains(l.IssuedDigests, version) {
		return
	}
	l.IssuedDigests = append(l.IssuedDigests, version)
	if err := s.persist(l); err != nil {
		slog.Error("issued requirement version persist failed", "err", Safe(err))
	}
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
