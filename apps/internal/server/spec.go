package server

import (
	"context"
	"errors"
	"strings"
)

// recordSpec persists the Lead's implementation plan for the claimed issue.
// The plan is bound to the issue digest the claim started from, so a later
// takeover can tell whether the plan still matches the current body. The
// decision ref is the single authoritative copy: the same text under the
// same digest is accepted silently, never rewritten.
func (s *Server) recordSpec(ctx context.Context, key, spec string) error {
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
	d, err := readDecision(ctx, j.Project, j.Issue.ID)
	if err != nil {
		return err
	}
	if d.Spec == spec && d.SpecDigest == j.Digest {
		return nil
	}
	d.Spec, d.SpecDigest = spec, j.Digest
	return d.save(ctx, j.Project, j.Issue.ID)
}
