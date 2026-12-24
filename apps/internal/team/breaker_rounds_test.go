package team

import (
	"context"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The hard breakers count independent review rounds, not conclusions: the
// reviewers of one invitation judged the same snapshot together, so one
// batch of rejections is one rejected round, a co-member's approval never
// offsets it, and a specialist pass never settles a design reset. After a
// human unlock, a claim with an inherited streak at the bound still gets
// its own attempt — the recorded history stays and the numbering continues.

// TestInviteUnitHaltCountsRounds: with max_consecutive_reviews = 2, two
// invited delivery reviewers rejecting together are one rejected round —
// the run continues to a second batch — and only the second rejected round
// fires the breaker.
func TestInviteUnitHaltCountsRounds(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "unit-round-digest-1"
	j.Branch = "clickvibe/halt-unit"
	invite := `{"reviewers":[{"id":"r1","specialist":"r1def"},{"id":"r2","specialist":"r2def"}],"summary":"two independent delivery reviewers"}`
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":` + invite + `}`,
		`{"name":"cv_review","arguments":` + invite + `}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reject := `{"name":"cv_changes","arguments":{"summary":"flawed","findings":[{"severity":"blocker","title":"the flaw","detail":"d"}]}}`
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, MaxConsecReviews: 2,
		Specialists: []p.Specialist{
			{ID: "r1def", Name: "First reviewer", Description: "independent", Model: fakeModelIn(t, bin, "r1", `test -f f.txt || exit 15`, []string{reject, reject})},
			{ID: "r2def", Name: "Second reviewer", Description: "independent", Model: fakeModelIn(t, bin, "r2", `test -f f.txt || exit 15`, []string{reject, reject})},
		}}
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("two rejected rounds must fire the review breaker, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "连续 2") || !strings.Contains(res.Summary, "上限 2") {
		t.Fatalf("the stop summary must count rounds, not conclusions, got %q", res.Summary)
	}
	if got := modelTurns(sink, "lead"); got != 3 {
		t.Fatalf("one invite batch must not halt (two rejections are one round): lead turns=%d", got)
	}
	for _, id := range []string{"r1", "r2"} {
		if got := modelTurns(sink, id); got != 2 {
			t.Fatalf("reviewer %s turns=%d, want 2 (both batches concluded)", id, got)
		}
	}
}

// TestHumanUnlockContinuesAfterInheritedStreak: the history a hard-stopped
// claim left behind is restored exactly, but it never re-fires the breaker
// on its own — a claim after the human's answer gets its own attempt. The
// approving round delivers, and the numbering continues from the recorded
// facts.
func TestHumanUnlockContinuesAfterInheritedStreak(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/halt-unlock"
	// Two rejected rounds stand recorded: with max_consecutive_reviews = 2
	// this claim starts exactly at the bound.
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Member: "review", Reviewer: "builtin", Message: "first rejection"},
		{Round: 2, Decision: "changes", Member: "review", Reviewer: "builtin", Message: "second rejection"},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"verified"}}`,
	})
	sink := &memSink{repo: repo}
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxConsecReviews: 2}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("the claim's own attempt must deliver after the unlock, got %q (%s)", res.Status, res.Summary)
	}
	if res.Review.Round != 3 {
		t.Fatalf("the recorded numbering must continue from history, got round %d", res.Review.Round)
	}
	if sink.hasEvent("halt", "") {
		t.Fatal("an inherited streak must not re-fire the breaker without a new rejected round")
	}
}

// TestInheritedStreakFiresOnlyOnNewRounds: a claim resumed after a human
// unlock inherits both streaks standing exactly at their bounds — the
// recorded history stays, and the inherited bound never fires on its own.
// A Lead progress restatement of a standing reset and an unrelated
// specialist pass add no counted round, so neither re-stops the job; only
// a newly counted rejection or reset round is this claim's own attempt and
// can push its streak over the bound.
func TestInheritedStreakFiresOnlyOnNewRounds(t *testing.T) {
	resetRec := func(round int, id string) p.Review {
		return p.Review{Round: round, Decision: p.DecisionReset, Member: "lead",
			Findings: []p.Finding{{ID: id, Severity: p.SeverityReset, Title: "x"}}}
	}
	veto := func(round int) p.Review {
		return p.Review{Round: round, Decision: "changes", Member: "review", Reviewer: "builtin",
			Findings: []p.Finding{{Severity: p.SeverityBlocker, Title: "flaw"}}}
	}
	tm := &team{guard: guard{maxReviews: 2, maxResets: 2}, rounds: []p.Review{
		veto(1), veto(2), resetRec(3, "F1"), resetRec(4, "F2"),
	}}
	// The Lead restates F1's progress: no counted round in either streak,
	// so the inherited bounds must not re-fire.
	tm.trackRound(resetRec(5, "F1"))
	if tm.halt != nil {
		t.Fatalf("an inherited bound must not re-fire on a progress restatement: %+v", tm.halt)
	}
	// An unrelated specialist pass: it adds no counted round either, and
	// its approval truncates the inherited review streak without firing.
	tm.trackRound(p.Review{Round: 6, Decision: "approve", Kind: p.KindSpecialist,
		Invite: 3, Member: "sp", Reviewer: "spdef", Scope: "retry semantics"})
	if tm.halt != nil {
		t.Fatalf("an inherited bound must not re-fire on an unrelated specialist pass: %+v", tm.halt)
	}
	// The claim's own new rounds can still fire: one fresh rejection stays
	// below the bound, and the next new reset round crosses the reset bound.
	tm.trackRound(veto(7))
	if tm.halt != nil {
		t.Fatalf("one new rejected round below the bound must not fire: %+v", tm.halt)
	}
	tm.trackRound(resetRec(8, "F3"))
	if tm.halt == nil || tm.halt.kind != "resets" {
		t.Fatalf("a new reset round must fire the reset breaker over the inherited bound: %+v", tm.halt)
	}
	// A claim resumed exactly at the review bound still gets its own
	// attempt: its first new rejection pushes the streak over and fires.
	tm2 := &team{guard: guard{maxReviews: 2}, rounds: []p.Review{veto(1), veto(2)}}
	tm2.trackRound(veto(3))
	if tm2.halt == nil || tm2.halt.kind != "reviews" {
		t.Fatalf("a new rejected round must fire the review breaker at the inherited bound: %+v", tm2.halt)
	}
}

// TestHumanUnlockRecoveryContinuesPastHistoricalBound: after a human
// unlock the claim resumes with the reset streak standing exactly at its
// bound, and the recorded history stays. The Lead's progress restatement
// and an unrelated formal specialist pass add no counted round, so neither
// re-fires the breaker; the claim continues its own journey and delivers —
// the delivery review settles the standing resets, and the numbering
// continues from the recorded facts.
func TestHumanUnlockRecoveryContinuesPastHistoricalBound(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "unlock-recovery-digest-1"
	j.Branch = "clickvibe/halt-unlock-recovery"
	// Two Lead reset rounds stand recorded: with max_consecutive_resets = 2
	// this claim resumes exactly at the bound.
	j.Rounds = []p.Review{
		{Round: 1, Decision: p.DecisionReset, Member: "lead",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "retry rule broken"}}},
		{Round: 2, Decision: p.DecisionReset, Member: "lead",
			Findings: []p.Finding{{ID: "F2", Severity: p.SeverityReset, Title: "queue drain broken"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_reset","arguments":{"summary":"rework underway: F1 covered","findings":[{"id":"F1","severity":"reset","title":"retry rule broken"}]}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sp","kind":"specialist","specialist":"spdef","scope":"retry semantics"}],"summary":"formal specialist recheck"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sp := fakeModelIn(t, bin, "sp", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"retry semantics hold in my scope"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"rework verified","findings":[{"id":"F1","severity":"reset","title":"retry rule broken","status":"resolved","basis":"redesigned"},{"id":"F2","severity":"reset","title":"queue drain broken","status":"resolved","basis":"redesigned"}]}}`,
	})
	models := p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30, MaxConsecResets: 2,
		Specialists: []p.Specialist{
			{ID: "spdef", Name: "Retry specialist", Description: "rechecks retry semantics", Model: sp},
		}}
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" {
		t.Fatalf("the inherited reset bound must not re-fire on a restatement and a specialist pass; the claim must deliver, got %q (%s)", res.Status, res.Summary)
	}
	if res.Review.Round != 6 {
		t.Fatalf("the recorded numbering must continue from history, got round %d", res.Review.Round)
	}
	if got := modelTurns(sink, "lead"); got != 4 {
		t.Fatalf("no breaker may stop the claim before its own delivery, lead turns=%d", got)
	}
	if sink.hasEvent("halt", "") {
		t.Fatal("an inherited bound must not fire without a new counted round")
	}
}

// TestSpecialistApprovalKeepsResetStreak: a specialist pass of its own
// scope never settles a design reset, so the standing reset streak survives
// it and the next reset record crosses the bound.
func TestSpecialistApprovalKeepsResetStreak(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "specialist-streak-digest-1"
	j.Branch = "clickvibe/halt-specialist"
	// One design reset stands recorded; with max_consecutive_resets = 2 the
	// next reset record fires.
	j.Rounds = []p.Review{
		{Round: 1, Decision: p.DecisionReset, Member: "lead",
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityReset, Title: "retry rule broken"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"dev","task":"add it"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sp","kind":"specialist","specialist":"spdef","scope":"retry semantics"}],"summary":"formal specialist recheck"}}`,
		`{"name":"cv_reset","arguments":{"summary":"still systematic","findings":[{"severity":"reset","title":"retry rule still broken"}]}}`,
	})
	worker := fakeModelIn(t, bin, "dev", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sp := fakeModelIn(t, bin, "sp", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"retry semantics hold in my scope"}}`,
	})
	models := p.Models{Lead: lead, Worker: worker, TimeoutSeconds: 30, MaxConsecResets: 2,
		Specialists: []p.Specialist{
			{ID: "spdef", Name: "Retry specialist", Description: "rechecks retry semantics", Model: sp},
		}}
	sink := &memSink{repo: repo}
	res, err := Run(context.Background(), j, models, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "needs_input" {
		t.Fatalf("the specialist pass must not clear the reset streak: the second reset must halt, got %q (%s)", res.Status, res.Summary)
	}
	if !strings.Contains(res.Summary, "设计重置") {
		t.Fatalf("the reset breaker must fire, got %q", res.Summary)
	}
	if got := modelTurns(sink, "lead"); got != 3 {
		t.Fatalf("the breaker must fire right after the second reset record, lead turns=%d", got)
	}
	if !sink.hasEvent("halt", "") {
		t.Fatal("halt event missing from the execution log")
	}
}
