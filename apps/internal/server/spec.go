package server

import (
	"context"
	"errors"
	"strings"
)

// recordSpec persists the Lead's implementation plan for the issue version
// the Lead actually saw. The Team presents that version's digest; the
// Server accepts it only while it is still the platform's current version,
// so a plan written for a moved body can never masquerade as current, and
// an older record can never keep applying under a new acceptance basis.
// Text is compared and stored trimmed, so both sides normalize identically.
// The decision ref is the single authoritative copy: the same text under
// the same digest is accepted silently, never rewritten.
func (s *Server) recordSpec(ctx context.Context, key, version, spec string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, err := s.current(key, false)
	if err != nil {
		return err
	}
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return errors.New("empty spec")
	}
	fresh, err := s.hosts[j.Project.Name].Get(ctx, j.Issue.ID)
	if err != nil {
		return err
	}
	if version == "" || digest(fresh) != version {
		return errors.New("the plan must be recorded for the issue version the Lead actually saw; the platform holds a different version — read the current issue and record the plan against it")
	}
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	if d.Spec == spec && d.SpecDigest == version {
		return nil
	}
	d.Spec, d.SpecDigest = spec, version
	return d.save(ctx, j.Project, j.Issue.ID)
}
