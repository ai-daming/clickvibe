package team

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The reset hard stop counts independent review rounds that leave a design
// reset newly standing — one round however many resets it opened, whichever
// of one invitation's reviewers raised them, and whether the record came
// from the Lead or a formal reviewer — while a record that only restates
// the standing resets' state never counts again. A round that deals with
// nothing but resets is a reset round: it never counts into the normal
// review streak, and a normal veto never counts into the reset streak.

// TestResetStreakCountsRoundsNotFindings: one round stating two new resets
// is one reset round, and two reviewers of one invitation raising resets
// are one round too — the finding count never reaches the breaker. A Lead
// cv_reset that only restates a standing reset's progress adds nothing.
func TestResetStreakCountsRoundsNotFindings(t *testing.T) {
	resets := func(ids ...string) []p.Finding {
		var fs []p.Finding
		for _, id := range ids {
			fs = append(fs, p.Finding{ID: id, Severity: p.SeverityReset, Title: "x"})
		}
		return fs
	}
	// One formal round, two new reset findings: one round, not two.
	rounds := []p.Review{
		{Round: 1, Decision: "changes", Findings: resets("F1", "F2")},
	}
	if got := consecResets(rounds); got != 1 {
		t.Fatalf("two new resets in one round are one reset round, got %d", got)
	}
	if got := consecNoApprove(rounds); got != 0 {
		t.Fatalf("a round holding only resets must not count into the review streak, got %d", got)
	}
	// Two reviewers of one invitation both raising resets: one round.
	invite := p.Review{Round: 2, Decision: p.DecisionInvite, Assignments: []p.ReviewAssignment{{Member: "r1"}, {Member: "r2"}}}
	rounds = append(rounds, invite,
		p.Review{Round: 3, Decision: "changes", Invite: 2, Member: "r1", Findings: resets("F3")},
		p.Review{Round: 4, Decision: "changes", Invite: 2, Member: "r2", Findings: resets("F4")})
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("an invitation's resets are one round, got %d", got)
	}
	if got := consecNoApprove(rounds); got != 0 {
		t.Fatalf("reset-only rounds must not count into the review streak, got %d", got)
	}
	// The Lead restating F1's progress opens nothing: the count stands.
	rounds = append(rounds, p.Review{Round: 5, Decision: p.DecisionReset, Member: "lead",
		Message: "progress", Findings: resets("F1")})
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("a Lead progress restatement must not count again, got %d", got)
	}
	// A normal veto round does not touch the reset streak.
	rounds = append(rounds, p.Review{Round: 6, Decision: "changes",
		Findings: []p.Finding{{Severity: p.SeverityBlocker, Title: "plain flaw"}}})
	if got := consecResets(rounds); got != 2 {
		t.Fatalf("a normal veto must not advance the reset streak, got %d", got)
	}
	if got := consecNoApprove(rounds); got != 1 {
		t.Fatalf("a normal veto is one rejected review round, got %d", got)
	}
	// A settling delivery approval lifts every reset: the streak truncates.
	settles := p.Review{Round: 7, Decision: "approve", Findings: []p.Finding{
		{ID: "F1", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "redesigned"},
		{ID: "F2", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "redesigned"},
		{ID: "F3", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "redesigned"},
		{ID: "F4", Severity: p.SeverityReset, Status: p.StatusResolved, Basis: "redesigned"},
	}}
	rounds = append(rounds, settles)
	if got := consecResets(rounds); got != 0 {
		t.Fatalf("a settling release round truncates the reset streak, got %d", got)
	}
	if got := consecNoApprove(rounds); got != 0 {
		t.Fatalf("an approving release round resets the review streak, got %d", got)
	}
}

// TestReviewerResetCountsImmediately: a formal reviewer's changes or wait
// that opens a design reset counts toward the reset breaker as soon as the
// record lands — no Lead cv_reset is needed — and the breaker fires the
// moment the recorded rounds reach the bound. A Lead restatement of an
// already-counting round stays below the bound.
func TestReviewerResetCountsImmediately(t *testing.T) {
	tm := &team{guard: guard{maxResets: 2}}
	// One formal round opening two resets: one round.
	tm.trackRound(p.Review{Round: 1, Decision: "changes", Findings: []p.Finding{
		{ID: "F1", Severity: p.SeverityReset, Title: "x"},
		{ID: "F2", Severity: p.SeverityReset, Title: "y"},
	}})
	if tm.halt != nil {
		t.Fatalf("one reset round must not fire a bound of two: %v", tm.halt)
	}
	// The Lead restates F1's progress: still one round.
	tm.trackRound(p.Review{Round: 2, Decision: p.DecisionReset, Member: "lead",
		Message: "progress", Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "x"}}})
	if tm.halt != nil {
		t.Fatalf("a progress restatement must not fire the breaker: %v", tm.halt)
	}
	// A formal reviewer opens a new reset with changes: the second round
	// fires immediately, with the reset wording — not the review breaker.
	tm.trackRound(p.Review{Round: 3, Decision: "wait", Findings: []p.Finding{
		{ID: "F3", Severity: p.SeverityReset, Title: "z"},
	}})
	if tm.halt == nil || tm.halt.kind != "resets" {
		t.Fatalf("a reviewer's new reset must count as a reset round and fire the reset breaker: %+v", tm.halt)
	}
	if !strings.Contains(tm.halt.detail, "轮") {
		t.Fatalf("the reset stop must count rounds, got %q", tm.halt.detail)
	}
}

// TestReviewerResetFiresResetBreakerEndToEnd: with max_consecutive_resets
// = 1, a reviewer whose changes conclusion carries a design-reset finding
// stops the job with the reset summary right after the record lands — the
// run never starts another Lead turn, and the review breaker stays silent:
// the round held nothing but the reset.
func TestReviewerResetFiresResetBreakerEndToEnd(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/reset-reviewer"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unreachable"}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"the approach is systematically wrong","findings":[{"severity":"reset","title":"retry rule broken"}]}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxConsecResets: 1}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("a reviewer-stated reset at the bound must pause the job, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "设计重置") || !strings.Contains(res.Summary, "retry rule broken") {
		t.Fatalf("the reset stop must name the reset and the finding, got %q", res.Summary)
	}
	if got := modelTurns(sink, "lead"); got != 2 {
		t.Fatalf("the reset breaker must fire before any further Lead turn, lead turns=%d", got)
	}
	if got := modelTurns(sink, "review"); got != 1 {
		t.Fatalf("reviewer turns=%d, want 1", got)
	}
}
