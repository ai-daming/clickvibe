package server

// Issue #958 evidence read and version anchoring for the per-start
// delivery summary. The connector owns the StartGroup facts and the DTO;
// this file is the Server-side projection that turns each item's actual
// issue into the checkable evidence anchors the shared renderer cites:
// the issue/PR references and the delivered Head/Base recorded by this
// round's own delivery record, plus the bounded redacted test basis.
// Everything here reads records this Server already persists (decisions,
// the hosted issue read); nothing is inferred, nothing is fetched beyond
// the existing per-issue host read, and deployment is deliberately absent
// — the Server has no deployment records, so a merged PR never passes as
// deployed.

import (
	"context"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// intakeEvidenceClip bounds the echoed test-evidence line per item; the
// redaction itself is p.Diagnostic, this only keeps the summary short.
const intakeEvidenceClip = 500

// DeliveryItemEvidence projects the checkable evidence of one start
// group's items (#958) for the shared renderer. The order follows the
// caller's issue IDs; an unknown project or issue yields an entry with
// only the issue ID and no invented facts.
func (s *Server) DeliveryItemEvidence(ctx context.Context, name string, issueIDs []string) []p.DeliveryItemEvidence {
	out := make([]p.DeliveryItemEvidence, 0, len(issueIDs))
	for _, id := range issueIDs {
		ev := p.DeliveryItemEvidence{IssueID: id}
		if name == "" || id == "" {
			out = append(out, ev)
			continue
		}
		h := s.hosts[name]
		if h == nil {
			out = append(out, ev)
			continue
		}
		// The hosted read gives the issue's own record URL; failures keep
		// the anchor empty instead of guessing.
		if it, err := h.Get(ctx, id); err == nil {
			ev.IssueURL = it.URL
		}
		d, err := readDecision(ctx, s.projects[name], id)
		if err != nil || d.Delivery == nil {
			out = append(out, ev)
			continue
		}
		// Version anchor: the delivered round's own PR head/base — not the
		// issue's current PR, which may have moved on (a later rework opens
		// a new candidate; the summary must keep pointing at what was
		// actually delivered).
		ev.PRURL = d.Delivery.PR.URL
		ev.PRHead = d.Delivery.PR.Head
		ev.PRBase = d.Delivery.PR.Base
		ev.Merged = d.Delivery.PR.Merged
		// Test basis: the delivery record's verified evidence; the review
		// record may carry the round's stated verification basis instead.
		if t := p.Diagnostic(d.Delivery.Evidence); t != "" {
			ev.Tests = clipIntakeEvidence(t)
		} else if r := d.Delivery.Review; r.Evidence != "" {
			ev.Tests = clipIntakeEvidence(p.Diagnostic(r.Evidence))
		}
		out = append(out, ev)
	}
	return out
}

func clipIntakeEvidence(t string) string {
	r := []rune(t)
	if len(r) <= intakeEvidenceClip {
		return t
	}
	return string(r[:intakeEvidenceClip]) + "…"
}
