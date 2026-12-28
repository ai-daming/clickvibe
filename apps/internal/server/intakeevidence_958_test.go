package server

import (
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// DeliveryItemEvidence anchors each summary item to the delivered round's
// own PR head/base and the recorded test basis, scoped to the project and
// without inventing facts for unknown issues or undelivered ones.
func TestDeliveryItemEvidenceAnchors958(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	s.projects[pr.Name] = pr
	j, r := ready(t, s)
	_ = r
	seedDecision(t, pr, j.Issue.ID, decision{
		Hold: "closed",
		Delivery: &delivery{
			Issue: j.Issue.ID, Summary: "merged summary",
			Evidence: "go test ./... passed; deployment not performed",
			PR:       p.PR{ID: "pr-1", URL: "https://example/pr-1", Head: "head-1", Base: j.Base, Merged: true},
			Review:   p.Review{Decision: "approve", Head: "head-1", Base: j.Base, Evidence: "review-verified unit tests"},
		},
	})
	f.mu.Lock()
	f.issues[0].URL = "https://example/issue-" + j.Issue.ID
	f.mu.Unlock()

	out := s.DeliveryItemEvidence(ctx, pr.Name, []string{j.Issue.ID, "999", ""})
	if len(out) != 3 {
		t.Fatalf("entries = %d, want 3", len(out))
	}
	e := out[0]
	if e.IssueID != j.Issue.ID || e.IssueURL == "" || e.PRURL != "https://example/pr-1" ||
		e.PRHead != "head-1" || e.PRBase != j.Base || !e.Merged {
		t.Fatalf("delivered anchors: %+v", e)
	}
	if !strings.Contains(e.Tests, "go test ./... passed") || strings.Contains(e.Tests, "review-verified") {
		t.Fatalf("test basis: %q", e.Tests)
	}
	// Unknown issue and empty ID: bare entries, nothing invented.
	if out[1].IssueID != "999" || out[1].IssueURL != "" || out[1].PRHead != "" || out[1].Tests != "" {
		t.Fatalf("unknown issue invented facts: %+v", out[1])
	}
	if out[2] != (p.DeliveryItemEvidence{}) {
		t.Fatalf("empty id entry: %+v", out[2])
	}

	// Unknown project: bare entry, never another project's facts.
	if got := s.DeliveryItemEvidence(ctx, "no-such-project", []string{j.Issue.ID})[0]; got.PRHead != "" || got.Tests != "" {
		t.Fatalf("unknown project leaked facts: %+v", got)
	}
}

// The anchor is the delivered round's own PR record — not anything derived
// from the issue's live state — and an undelivered-evidence round claims no
// tests. A moved current PR can never rewrite the delivered head/base.
func TestDeliveryItemEvidenceVersionAnchor958(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	s.projects[pr.Name] = pr
	j, r := ready(t, s)
	_ = r
	seedDecision(t, pr, j.Issue.ID, decision{
		Hold: "needs_input",
		Delivery: &delivery{
			Issue: j.Issue.ID,
			PR:    p.PR{ID: "pr-1", Head: "head-1", Base: j.Base, Merged: false},
		},
	})
	f.mu.Lock()
	f.issues[0].URL = "https://example/issue-live"
	f.mu.Unlock()

	e := s.DeliveryItemEvidence(ctx, pr.Name, []string{j.Issue.ID})[0]
	if e.PRHead != "head-1" || e.PRBase != j.Base || e.Merged {
		t.Fatalf("anchor followed moved PR: %+v", e)
	}
	if e.Tests != "" {
		t.Fatalf("no evidence recorded but tests claimed: %+v", e)
	}
}
