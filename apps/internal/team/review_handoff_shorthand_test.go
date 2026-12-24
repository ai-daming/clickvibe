package team

import (
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// shorthandHistory builds one recorded first-round changes with an open
// blocker and an open gap, the smallest history a re-review can reference.
func shorthandHistory() (*team, *member) {
	first := p.Review{Round: 1, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g", Findings: []p.Finding{
		{ID: "F1", Severity: "blocker", Title: "races on close", Detail: "concurrent close", Status: "open"},
		{ID: "F2", Severity: "gap", Title: "missing failure log", Status: "open"},
	}}
	rev := &member{id: "review", role: "reviewer"}
	tr := &team{rounds: []p.Review{first}}
	return tr, rev
}

// TestReviewShorthandReferenceCarriesRecordedFacts: a re-review may state an
// existing finding by id with only this round's status and basis; the
// handoff fills the recorded severity and title from the history the review
// can see, and the built record is semantically identical to the legacy
// full-input record.
func TestReviewShorthandReferenceCarriesRecordedFacts(t *testing.T) {
	t.Parallel()
	tr, rev := shorthandHistory()
	shorthand := &operation{Action: "changes", Summary: "both fixed", Findings: []p.Finding{
		{ID: "F1", Status: p.StatusResolved, Basis: "mutex added at close"},
		{ID: "F2", Status: p.StatusResolved, Basis: "log captured in failure path test"},
	}}
	if err := tr.validateReviewHandoff(rev, shorthand); err != nil {
		t.Fatalf("shorthand re-review must validate: %v", err)
	}
	full := &operation{Action: "changes", Summary: "both fixed", Findings: []p.Finding{
		{ID: "F1", Severity: "blocker", Title: "races on close", Status: p.StatusResolved, Basis: "mutex added at close"},
		{ID: "F2", Severity: "gap", Title: "missing failure log", Status: p.StatusResolved, Basis: "log captured in failure path test"},
	}}
	recS, err := tr.buildReviewRecord(rev, *shorthand, "cand000", "changes")
	if err != nil {
		t.Fatalf("shorthand record: %v", err)
	}
	recF, err := tr.buildReviewRecord(rev, *full, "cand000", "changes")
	if err != nil {
		t.Fatalf("full record: %v", err)
	}
	// Same decision content: the shorthand record's findings equal the full
	// input's — same ids, severities, titles, statuses and basis.
	if !reflect.DeepEqual(recS.Findings, recF.Findings) {
		t.Fatalf("shorthand and full input must yield the same findings:\nshort: %+v\nfull:  %+v", recS.Findings, recF.Findings)
	}
	for _, f := range recS.Findings {
		if f.Severity == "" || f.Title == "" {
			t.Fatalf("the formal record stays complete: %+v", f)
		}
	}
	if recS.Findings[0].Title != "races on close" || recS.Findings[0].Severity != "blocker" {
		t.Fatalf("recorded title and severity stay traceable: %+v", recS.Findings[0])
	}
}

// TestReviewShorthandMixedNewAndExisting: one round can retire an old
// finding by id and file a new one; the new finding still needs its own
// severity and title and gets its program-assigned id after the old one.
func TestReviewShorthandMixedNewAndExisting(t *testing.T) {
	t.Parallel()
	tr, rev := shorthandHistory()
	op := &operation{Action: "changes", Summary: "F1 fixed, one new gap", Findings: []p.Finding{
		{ID: "F1", Status: p.StatusResolved, Basis: "mutex added at close"},
		{Severity: "gap", Title: "retry path untested", Status: p.StatusOpen},
	}}
	if err := tr.validateReviewHandoff(rev, op); err != nil {
		t.Fatalf("mixed shorthand round must validate: %v", err)
	}
	rec, err := tr.buildReviewRecord(rev, *op, "cand000", "changes")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if len(rec.Findings) != 2 {
		t.Fatalf("two findings recorded: %+v", rec.Findings)
	}
	if rec.Findings[0].ID != "F1" || rec.Findings[0].Severity != "blocker" || rec.Findings[0].Title != "races on close" {
		t.Fatalf("old finding keeps its recorded facts: %+v", rec.Findings[0])
	}
	if rec.Findings[1].ID != "F3" || rec.Findings[1].Severity != "gap" || rec.Findings[1].Title != "retry path untested" {
		t.Fatalf("new finding is program-numbered after the old ids: %+v", rec.Findings[1])
	}
	// A new finding without severity or title is refused — a first finding
	// must state its nature and subject explicitly.
	for _, bad := range []p.Finding{
		{Title: "no severity"},
		{Severity: "gap"},
	} {
		err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Summary: "s", Findings: []p.Finding{bad}})
		if err == nil {
			t.Fatalf("a new finding without severity and title must be refused: %+v", bad)
		}
	}
}

// TestReviewShorthandParallelInvisible: an invited reviewer judges its
// invitation-time snapshot; a finding a co-member filed after the invitation
// is unknown to this review and the reference is refused.
func TestReviewShorthandParallelInvisible(t *testing.T) {
	t.Parallel()
	tr, rev := shorthandHistory()
	coMember := p.Review{Round: 2, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g", Member: "peer", Invite: 1, Findings: []p.Finding{
		{ID: "F3", Severity: "suggestion", Title: "landed after the invitation", Status: "open"},
	}}
	rev.view = append([]p.Review(nil), tr.rounds...) // invitation-time snapshot
	tr.rounds = append(tr.rounds, coMember)          // the peer concluded meanwhile
	err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Summary: "s", Findings: []p.Finding{
		{ID: "F3", Status: p.StatusResolved, Basis: "not mine to close"},
	}})
	if err == nil || !strings.Contains(err.Error(), "unknown finding") || !strings.Contains(err.Error(), "F3") {
		t.Fatalf("a finding filed after the invitation must stay invisible: %v", err)
	}
}

// TestReviewShorthandSeverityConflictRefused: a reference that states a
// different severity is refused and names the recorded one; the recorded
// severity repeated verbatim is fine; a stated title may restate the subject.
func TestReviewShorthandSeverityConflictRefused(t *testing.T) {
	t.Parallel()
	tr, rev := shorthandHistory()
	err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Summary: "s", Findings: []p.Finding{
		{ID: "F1", Severity: "suggestion", Status: p.StatusResolved, Basis: "downgrade attempt"},
	}})
	if err == nil || !strings.Contains(err.Error(), "F1") || !strings.Contains(err.Error(), "blocker") {
		t.Fatalf("a severity restatement cannot downgrade a blocker: %v", err)
	}
	op := &operation{Action: "changes", Summary: "retitle only", Findings: []p.Finding{
		{ID: "F1", Severity: "blocker", Title: "races on concurrent close", Status: p.StatusOpen},
	}}
	if err := tr.validateReviewHandoff(rev, op); err != nil {
		t.Fatalf("the recorded severity verbatim with a new title must validate: %v", err)
	}
	rec, err := tr.buildReviewRecord(rev, *op, "cand000", "changes")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if rec.Findings[0].Title != "races on concurrent close" || rec.Findings[0].Severity != "blocker" {
		t.Fatalf("explicit full input keeps its semantics: %+v", rec.Findings[0])
	}
}

// TestReviewShorthandApprovalEquivalence: an approval may retire every open
// gating finding by id in the shorthand; missing the basis, an unknown id
// and staying silent about an open blocker are all refused, and no refused
// handoff leaves a record.
func TestReviewShorthandApprovalEquivalence(t *testing.T) {
	t.Parallel()
	tr, rev := shorthandHistory()
	// Missing basis for a resolution keeps the explicit refusal.
	err := tr.validateReviewHandoff(rev, &operation{Action: "approve", Summary: "s", Findings: []p.Finding{
		{ID: "F1", Status: p.StatusResolved},
	}})
	if err == nil || !strings.Contains(err.Error(), "basis") {
		t.Fatalf("a resolution without this round's basis is refused: %v", err)
	}
	// Silence about an open blocker still blocks the approval.
	err = tr.validateReviewHandoff(rev, &operation{Action: "approve", Summary: "s", Findings: []p.Finding{
		{ID: "F2", Status: p.StatusResolved, Basis: "log added"},
	}})
	if err == nil || !strings.Contains(err.Error(), "unresolved") || !strings.Contains(err.Error(), "F1") {
		t.Fatalf("silence never closes a finding: %v", err)
	}
	// The full shorthand approval answers both open findings and is
	// equivalent to the legacy full-input approval.
	shorthand := &operation{Action: "approve", Summary: "all settled", Findings: []p.Finding{
		{ID: "F1", Status: p.StatusResolved, Basis: "mutex added"},
		{ID: "F2", Status: p.StatusResolved, Basis: "log added"},
	}}
	full := &operation{Action: "approve", Summary: "all settled", Findings: []p.Finding{
		{ID: "F1", Severity: "blocker", Title: "races on close", Status: p.StatusResolved, Basis: "mutex added"},
		{ID: "F2", Severity: "gap", Title: "missing failure log", Status: p.StatusResolved, Basis: "log added"},
	}}
	if err := tr.validateReviewHandoff(rev, shorthand); err != nil {
		t.Fatalf("shorthand approval must validate: %v", err)
	}
	recS, err := tr.buildReviewRecord(rev, *shorthand, "cand000", "approve")
	if err != nil {
		t.Fatalf("shorthand approval record: %v", err)
	}
	recF, err := tr.buildReviewRecord(rev, *full, "cand000", "approve")
	if err != nil {
		t.Fatalf("full approval record: %v", err)
	}
	if !reflect.DeepEqual(recS.Findings, recF.Findings) {
		t.Fatalf("shorthand and full approval must yield the same findings:\nshort: %+v\nfull:  %+v", recS.Findings, recF.Findings)
	}
	if err := recS.Validate(); err != nil {
		t.Fatalf("the formal approval record stays complete: %v", err)
	}
}
