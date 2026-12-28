package server

import (
	"encoding/json"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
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
	// The per-issue Intake evidence projection carries the same version
	// anchor, so cv_issues answers stay checkable against the delivered
	// round even after the conversation's history window was trimmed.
	raw, err := s.IntakeIssueEvidence(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatalf("per-issue evidence: %v", err)
	}
	var probe struct {
		Delivery *struct {
			PRURL    string `json:"pr_url"`
			PRHead   string `json:"pr_head"`
			PRBase   string `json:"pr_base"`
			PRMerged bool   `json:"pr_merged"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("decode per-issue evidence: %v", err)
	}
	if probe.Delivery == nil || probe.Delivery.PRHead != "head-1" || probe.Delivery.PRBase != j.Base || !probe.Delivery.PRMerged {
		t.Fatalf("per-issue anchor missing: %s", raw)
	}
	// Unknown issue and empty ID: bare entries, nothing invented.
	if out[1].IssueID != "999" || out[1].IssueURL != "" || out[1].PRHead != "" || out[1].Tests != "" {
		t.Fatalf("unknown issue invented facts: %+v", out[1])
	}
	if out[2].IssueID != "" || out[2].IssueURL != "" || out[2].PRHead != "" || out[2].Tests != "" ||
		len(out[2].Unknowns) != 0 || out[2].Description != "" || out[2].Models != "" {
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

// Models facts come from #952's actual-observation projection and are
// attributed only when the issue has its own delivered-run record; the
// description is the delivered round's own recorded summary, never
// inferred. An unknown model, an unreadable journal or a missing
// delivery record each stays an explicit, distinct unknown.
func TestDeliveryItemEvidenceDescriptionModels958(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	s.projects[pr.Name] = pr
	j, r := ready(t, s)
	_ = r
	session := p.RunSession(j.Claim)
	body := runtimeUsageBody(t, []usage.Fact{runtimeFact("req-1", "2026-03-01T02:03:00Z", "zai/glm-5.3", "zai", 20, 4)}, 1, 0)
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "dev", "worker", "inst-a", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:04:00Z", body)
	seedDecision(t, pr, j.Issue.ID, decision{
		Hold: "closed",
		Delivery: &delivery{
			Issue: j.Issue.ID, Summary: "修复了渲染问题并补充字段",
			Evidence: "go test ./... passed",
			PR:       p.PR{ID: "pr-1", Head: "head-1", Base: j.Base, Merged: true},
		},
	})

	e := s.DeliveryItemEvidence(ctx, pr.Name, []string{j.Issue.ID})[0]
	if e.Description != "修复了渲染问题并补充字段" || !strings.Contains(e.Models, "zai/glm-5.3") {
		t.Fatalf("description/models projection: %+v", e)
	}
	if len(e.Unknowns) != 0 {
		t.Fatalf("fully evidenced item reported unknowns: %+v", e.Unknowns)
	}

	// Delivered record but no reported usage facts: model stays unknown.
	f.mu.Lock()
	f.issues = append(f.issues, p.Issue{ID: "issue-nomodel"})
	f.mu.Unlock()
	seedDecision(t, pr, "issue-nomodel", decision{
		Hold: "closed",
		Delivery: &delivery{
			Issue: "issue-nomodel", Summary: "s", PR: p.PR{Head: "head-nm", Base: j.Base, Merged: true},
		},
	})
	e = s.DeliveryItemEvidence(ctx, pr.Name, []string{"issue-nomodel"})[0]
	if e.Models != "" || len(e.Unknowns) != 1 || !strings.Contains(e.Unknowns[0], "实际模型未知") {
		t.Fatalf("missing model facts not explicit: %+v", e)
	}

	// No delivery record: a launch label alone proves nothing, and the
	// whole run attribution stays unknown — the observations could
	// belong to an undelivered state.
	runtimeLaunch(t, s, j.Claim, pr.Name, "issue-norun", session, "dev", "worker", "inst-b", 2,
		"2026-03-01T03:00:00Z", "2026-03-01T03:04:00Z", body)
	e = s.DeliveryItemEvidence(ctx, pr.Name, []string{"issue-norun"})[0]
	if e.PRHead != "" || e.Models != "" || e.Description != "" ||
		len(e.Unknowns) != 1 || !strings.Contains(e.Unknowns[0], "没有本地交付记录") {
		t.Fatalf("undelivered run attributed: %+v", e)
	}
	_ = f
}

// Facts never cross between delivered versions: each entry carries only
// its own record's head/base, description, tests and models; a rework
// whose review judged a newer head still cites the delivered round's own
// anchor; a sibling whose decision record cannot be read stays a bare
// entry with an explicit unknown and no leakage from the healthy one.
func TestDeliveryItemEvidenceNoCrossUse958(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f, pr, _ := setup(t, false)
	s.projects[pr.Name] = pr
	j, r := ready(t, s)
	_ = r
	seedDecision(t, pr, j.Issue.ID, decision{
		Hold: "closed",
		Delivery: &delivery{
			Issue: j.Issue.ID, Summary: "one",
			Evidence: "tests for head-1",
			PR:       p.PR{ID: "pr-1", URL: "https://example/pr-1", Head: "head-1", Base: j.Base, Merged: true},
			Review:   p.Review{Decision: "approve", Head: "review-head-3", Base: j.Base},
		},
	})
	f.mu.Lock()
	f.issues[0].URL = "https://example/issue-" + j.Issue.ID
	f.mu.Unlock()

	// A second issue whose decision record does not exist: the hosted
	// read succeeds, the decision read fails — a partial read failure.
	f.mu.Lock()
	f.issues = append(f.issues, p.Issue{ID: "issue-other", URL: "https://example/issue-other"})
	f.failGet = 1 // partial read failure: the sibling's hosted read is lost
	f.mu.Unlock()

	// The failing read is the first entry's; the healthy entry must not
	// lose any of its own facts.
	out := s.DeliveryItemEvidence(ctx, pr.Name, []string{"issue-other", j.Issue.ID})
	if len(out) != 2 {
		t.Fatalf("entries = %d, want 2", len(out))
	}
	a, b := out[1], out[0]
	if a.PRHead != "head-1" || a.IssueURL == "" || a.Description != "one" || !strings.Contains(a.Tests, "tests for head-1") {
		t.Fatalf("healthy entry facts: %+v", a)
	}
	// The rework's review head never rewrites the delivered anchor.
	if strings.Contains(a.Tests, "review-head-3") {
		t.Fatalf("review version leaked into delivered facts: %+v", a)
	}
	if b.IssueID != "issue-other" || b.IssueURL != "" {
		t.Fatalf("failed hosted read must lose its anchor honestly: %+v", b)
	}
	if b.PRHead != "" || b.Tests != "" || b.Description != "" || b.Models != "" ||
		len(b.Unknowns) != 1 || !strings.Contains(b.Unknowns[0], "没有本地交付记录") {
		t.Fatalf("failed read must stay explicit and bare: %+v", b)
	}
}
