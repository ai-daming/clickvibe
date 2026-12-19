package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// execCall posts one execution-API request the way a runner does.
func execCall(t *testing.T, s *Server, op, claim string, in any) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	r := httptest.NewRequest("POST", "/api/v1/exec/"+op, strings.NewReader(string(b)))
	r.Header.Set("Authorization", "Bearer private")
	r.Header.Set("X-ClickVibe-Claim", claim)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// TestRecordRoundPersistsHistoryWhileLive: the execution API accepts one
// formal review conclusion at a time, under the live claim. The record must
// be complete and well-formed, bind this claim's issue version (or the
// platform's current one), and become part of the issue's history that the
// next claim receives. Duplicates are accepted silently; rewriting an
// existing round is refused.
func TestRecordRoundPersistsHistoryWhileLive(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s) // claims and prepares a branch; Finish is not called yet

	good := p.Review{Round: 1, Decision: "changes", Message: "the export must stream",
		Head: "cafe000", Base: j.Base, Digest: j.Digest,
		Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows"}}}
	if w := execCall(t, s, "review", j.Claim, good); w.Code != 200 {
		t.Fatalf("a valid record must be accepted: %d %s", w.Code, w.Body.String())
	}
	// The same record again is an idempotent duplicate, not a second entry.
	if w := execCall(t, s, "review", j.Claim, good); w.Code != 200 {
		t.Fatalf("an identical duplicate must be accepted: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || len(d.Rounds) != 1 {
		t.Fatalf("the history must hold exactly one round: %+v %v", d, err)
	}

	// Rewriting a recorded round is history tampering.
	conflict := good
	conflict.Message = "rewritten conclusion"
	if w := execCall(t, s, "review", j.Claim, conflict); w.Code != 422 {
		t.Fatalf("a different record under a recorded round must be refused: %d", w.Code)
	}

	for _, bad := range []struct {
		name string
		r    p.Review
	}{
		{"unknown decision", p.Review{Round: 2, Decision: "maybe", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g"}},
		{"empty conclusion", p.Review{Round: 2, Decision: "wait", Message: "  ", Digest: j.Digest, Reviewer: "r", Guidance: "g"}},
		{"missing round", p.Review{Decision: "wait", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g"}},
		{"missing identity", p.Review{Round: 2, Decision: "wait", Message: "x", Digest: j.Digest, Guidance: "g"}},
		{"foreign version", p.Review{Round: 2, Decision: "wait", Message: "x", Digest: "deadbeef", Reviewer: "r", Guidance: "g"}},
		{"bad severity", p.Review{Round: 2, Decision: "changes", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g",
			Findings: []p.Finding{{Severity: "catastrophic", Title: "boom"}}}},
		{"resolution without basis", p.Review{Round: 2, Decision: "approve", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g",
			Findings: []p.Finding{{Severity: "suggestion", Title: "docs", Status: "resolved"}}}},
		{"approval carries a blocker", p.Review{Round: 2, Decision: "approve", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g",
			Findings: []p.Finding{{Severity: "blocker", Title: "still broken"}}}},
		{"approval carries a gap", p.Review{Round: 2, Decision: "approve", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g",
			Findings: []p.Finding{{Severity: "gap", Title: "unknown"}}}},
		{"object digest without object", p.Review{Round: 2, Decision: "wait", Message: "x", Digest: j.Digest, Reviewer: "r", Guidance: "g", ObjectDigest: "0123"}},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.r); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if len(d.Rounds) != 1 {
		t.Fatalf("refused records must not enter the history: %+v", d.Rounds)
	}

	// A review of the platform's current version is acceptable even when the
	// claim still carries the older one — the Team adopts edits mid-run.
	f.issues[0].Body = "revised acceptance"
	current := p.Review{Round: 2, Decision: "wait", Message: "judging the revised text",
		Head: cand.Head, Base: j.Base, Digest: p.Digest(f.issues[0]), Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", j.Claim, current); w.Code != 200 {
		t.Fatalf("an adopted-version record must be accepted: %d %s", w.Code, w.Body.String())
	}

	// A revoked or unknown claim can never write history.
	if w := execCall(t, s, "review", "stolen-claim", good); w.Code != 409 {
		t.Fatalf("a claim the Server does not hold must be refused: %d", w.Code)
	}

	// The next claim, after the lease expired, receives the whole recorded
	// history.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if len(next.Rounds) != 2 || next.Rounds[0].Message != "the export must stream" || next.Rounds[1].Round != 2 {
		t.Fatalf("the next claim must inherit the recorded history: %+v", next.Rounds)
	}
}

// TestFinishKeepsReviewHistory: the delivered round's review enters the same
// history, an old client's unnumbered review is numbered by the Server, and
// a round the Server returns to the Lead keeps both its handoff facts and
// the history for the next claim.
func TestFinishKeepsReviewHistory(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)

	// The live team records an intermediate conclusion first.
	if w := execCall(t, s, "review", j.Claim, p.Review{Round: 1, Decision: "wait", Message: "need the bench log",
		Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{{ID: "F1", Severity: "gap", Title: "no bench evidence"}}}); w.Code != 200 {
		t.Fatalf("mid-run record: %d %s", w.Code, w.Body.String())
	}

	// A late comment returns the round to the Lead instead of publishing.
	a := p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "进度如何"}
	if err := s.Act(ctx, a); err != nil {
		t.Fatal(err)
	}
	// The approving round is the one the claim recorded, and it answers the
	// still-open gap from round 1: only that recorded conclusion may publish.
	r.Review = p.Review{Round: 2, Decision: "approve", Message: "bench log attached",
		Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{{ID: "F1", Severity: "gap", Title: "no bench evidence", Status: "resolved", Basis: "the run log is archived"}}}
	if w := execCall(t, s, "review", j.Claim, r.Review); w.Code != 200 {
		t.Fatalf("the approving record: %d %s", w.Code, w.Body.String())
	}
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatalf("an unread comment must stop the publish: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Rounds) != 2 || d.Rounds[0].Decision != "wait" || d.Rounds[1].Decision != "approve" || d.Rounds[1].Round != 2 || d.Rounds[1].Findings[0].Status != "resolved" {
		t.Fatalf("the returned round's conclusion joins the history: %+v", d.Rounds)
	}
	if d.Handoff == nil || d.Handoff.Decision != "approve" {
		t.Fatalf("the returned round keeps its facts: %+v", d.Handoff)
	}

	// The next claim continues with the full history, and an old client's
	// unnumbered approving review is numbered by the Server without
	// overwriting the recorded rounds.
	second, err := s.Claim(ctx)
	if err != nil || second.Claim == "" || len(second.Rounds) != 2 {
		t.Fatalf("the next claim must inherit the history: %+v %v", second, err)
	}
	h := gitTest(t, second.Project.Path, "commit-tree", gitTest(t, second.Project.Path, "rev-parse", "HEAD^{tree}"), "-p", second.Base, "-m", "candidate")
	gitTest(t, second.Project.Path, "update-ref", "refs/heads/"+second.Branch, h)
	old := p.Result{Status: "ready", Summary: "done", Head: h,
		Review: p.Review{Decision: "approve", Message: "old client", Head: h, Base: second.Base, Digest: second.Digest}}
	if err := s.Finish(ctx, second.Claim, old); err != nil {
		t.Fatal(err)
	}
	d, _ = readDecision(ctx, pr, j.Issue.ID)
	if len(d.Rounds) != 3 || d.Rounds[2].Round != 3 || d.Rounds[2].Message != "old client" {
		t.Fatalf("the old client's review must be numbered and kept: %+v", d.Rounds)
	}
}

// TestRecordRoundRefusedAfterClaimLost: when the claim is gone — expired,
// revoked or already finished — a late record attempt can never enter the
// history, so an interrupted run cannot leave conclusions that no live
// execution owns.
func TestRecordRoundRefusedAfterClaimLost(t *testing.T) {
	s, f, pr, _ := setup(t, true) // manual: the round parks on the approval hold
	j, r := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if w := execCall(t, s, "review", j.Claim, p.Review{Round: 9, Decision: "changes", Message: "late",
		Digest: j.Digest, Reviewer: "r", Guidance: "g"}); w.Code != 409 {
		t.Fatalf("a finished claim must not write history: %d", w.Code)
	}
	d, _ := readDecision(t.Context(), pr, j.Issue.ID)
	if len(d.Rounds) != 1 || d.Rounds[0].Message != "ok" {
		t.Fatalf("only the delivered review may be in the history, never the late record: %+v", d.Rounds)
	}
	_ = f
}

// TestRecordRoundOnlyAppendsTheNextRound: the recorded history is
// consecutive — a record may skip ahead, arrive out of order, or leave a
// gap no more than it may rewrite a recorded round. Only the next round
// number is accepted.
func TestRecordRoundOnlyAppendsTheNextRound(t *testing.T) {
	s, _, _, _ := setup(t, false)
	j, cand := ready(t, s)
	mk := func(round int, msg string) p.Review {
		return p.Review{Round: round, Decision: "wait", Message: msg,
			Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	}
	for _, bad := range []struct {
		name string
		r    p.Review
	}{
		{"skip ahead", mk(2, "skipping round one")},
		{"far ahead", mk(9, "far ahead")},
		{"zero falls back to legacy", p.Review{Decision: "wait", Message: "unnumbered", Digest: j.Digest, Reviewer: "r", Guidance: "g"}},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.r); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	if w := execCall(t, s, "review", j.Claim, mk(1, "first")); w.Code != 200 {
		t.Fatalf("the first round is accepted: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j.Claim, mk(1, "first again, different content")); w.Code != 422 {
		t.Fatalf("rewriting round one must be refused: %d", w.Code)
	}
	if w := execCall(t, s, "review", j.Claim, mk(3, "gap after one")); w.Code != 422 {
		t.Fatalf("a gap must be refused: %d", w.Code)
	}
	if w := execCall(t, s, "review", j.Claim, mk(2, "second")); w.Code != 200 {
		t.Fatalf("the next consecutive round is accepted: %d %s", w.Code, w.Body.String())
	}
	// The same record resubmitted under this claim is an idempotent duplicate.
	if w := execCall(t, s, "review", j.Claim, mk(2, "second")); w.Code != 200 {
		t.Fatalf("an identical duplicate is accepted: %d %s", w.Code, w.Body.String())
	}
	// Under a later claim the very same record is a refused re-ownership:
	// a recorded conclusion belongs to the claim that made it.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, cand := ready(t, s)
	old := mk(2, "second")
	old.Head = cand.Head
	if w := execCall(t, s, "review", next.Claim, old); w.Code != 422 {
		t.Fatalf("another claim's identical record must not be re-owned: %d %s", w.Code, w.Body.String())
	}
}

// TestRecordRoundApprovalAnswersRecordedFindings: an approval recorded into
// the history is validated against the same replay the Team uses — an open
// blocker or gap survives only if this round resolves or overturns it with
// its basis; restating it as open or as a lesser severity never closes it,
// and a reference to a finding nobody recorded is refused.
func TestRecordRoundApprovalAnswersRecordedFindings(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, cand := ready(t, s)
	ctx := t.Context()
	round := func(decision string, findings []p.Finding) p.Review {
		return p.Review{Round: 1, Decision: decision, Message: "m",
			Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: findings}
	}
	if w := execCall(t, s, "review", j.Claim, round("changes", []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows"}})); w.Code != 200 {
		t.Fatalf("the blocking round: %d %s", w.Code, w.Body.String())
	}
	next := func(decision string, findings []p.Finding) p.Review {
		r := round(decision, findings)
		r.Round = 2
		return r
	}
	for _, bad := range []struct {
		name string
		r    p.Review
	}{
		{"approval ignores the blocker", next("approve", nil)},
		{"approval restates it open", next("approve", []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Status: "open"}})},
		{"approval downgrades it to a suggestion", next("approve", []p.Finding{{ID: "F1", Severity: "suggestion", Title: "export drops rows", Status: "open"}})},
		{"approval claims a resolution without basis", next("approve", []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Status: "resolved"}})},
		{"approval references an unknown finding", next("approve", []p.Finding{{ID: "F7", Severity: "blocker", Title: "ghost", Status: "resolved", Basis: "b"}})},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.r); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	ok := next("approve", []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Status: "resolved", Basis: "streamed the 10k fixture"}})
	if w := execCall(t, s, "review", j.Claim, ok); w.Code != 200 {
		t.Fatalf("the answering approval is recorded: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || len(d.Rounds) != 2 || d.Rounds[1].Decision != "approve" {
		t.Fatalf("only the answering approval is recorded: %+v %v", d.Rounds, err)
	}
}

// TestFinishVerifiesRecordedRound: the delivered approval must be exactly
// the latest conclusion recorded under this claim — a never-recorded round,
// a rewritten round and an approval a later recorded round superseded all
// refuse, and a legacy unnumbered approval must not publish over the
// history's still-open findings.
func TestFinishVerifiesRecordedRound(t *testing.T) {
	t.Run("never recorded", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		r.Review.Round, r.Review.Reviewer, r.Review.Guidance = 1, "builtin", "aa110001"
		if err := s.Finish(t.Context(), j.Claim, r); err == nil || !strings.Contains(err.Error(), "never recorded") {
			t.Fatalf("an unrecorded round must not publish: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
	})
	t.Run("different content under the recorded round", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, r := ready(t, s)
		recorded := r.Review
		recorded.Round, recorded.Reviewer, recorded.Guidance = 1, "builtin", "aa110001"
		if w := execCall(t, s, "review", j.Claim, recorded); w.Code != 200 {
			t.Fatalf("the live record: %d %s", w.Code, w.Body.String())
		}
		r.Review = recorded
		r.Review.Message = "forged conclusion"
		if err := s.Finish(t.Context(), j.Claim, r); err == nil || !strings.Contains(err.Error(), "cannot be rewritten") {
			t.Fatalf("a rewritten round must not publish: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
		if d, err := readDecision(t.Context(), pr, j.Issue.ID); err != nil || d.Delivery != nil {
			t.Fatalf("no delivery may be recorded: %+v %v", d, err)
		}
	})
	t.Run("superseded by a later recorded conclusion", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		approve := r.Review
		approve.Round, approve.Reviewer, approve.Guidance = 1, "builtin", "aa110001"
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the approval round: %d %s", w.Code, w.Body.String())
		}
		veto := p.Review{Round: 2, Decision: "changes", Message: "the reviewer vetoed",
			Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "broken on retry"}}}
		if w := execCall(t, s, "review", j.Claim, veto); w.Code != 200 {
			t.Fatalf("the veto round: %d %s", w.Code, w.Body.String())
		}
		r.Review = approve
		if err := s.Finish(t.Context(), j.Claim, r); err == nil || !strings.Contains(err.Error(), "superseded") {
			t.Fatalf("an approval a later round superseded must not publish: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
	})
	t.Run("an older claim's approval cannot be replayed", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		approve := r.Review
		approve.Round, approve.Reviewer, approve.Guidance = 1, "builtin", "aa110001"
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the approval round: %d %s", w.Code, w.Body.String())
		}
		// The claim expires and a new execution takes over. Replaying the
		// recorded approval under the new claim publishes nothing: the
		// round is part of the snapshot the new claim received, so it is
		// never the new claim's own conclusion.
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		next, cand := ready(t, s)
		replay := r
		replay.Review = approve
		// The delivery itself is self-consistent — the replay presents the
		// recorded round bound to the exact candidate this claim delivers —
		// so the claim-time snapshot gate, not the candidate binding, is
		// what refuses it.
		replay.Head, replay.Review.Head = cand.Head, cand.Head
		if err := s.Finish(t.Context(), next.Claim, replay); err == nil ||
			!strings.Contains(err.Error(), "claim-time snapshot") {
			t.Fatalf("an older claim's approval must not be replayed: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
		// The new claim's own recorded conclusion is the one that publishes.
		own := approve
		own.Round, own.Head = 2, cand.Head
		own.Message = "reviewed afresh"
		if w := execCall(t, s, "review", next.Claim, own); w.Code != 200 {
			t.Fatalf("the new claim's record: %d %s", w.Code, w.Body.String())
		}
		if err := s.Finish(t.Context(), next.Claim, p.Result{Status: "ready", Summary: "done", Head: cand.Head, Review: own}); err != nil {
			t.Fatalf("the new claim's own approval publishes: %v", err)
		}
	})
	t.Run("legacy approval stops at open findings", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, _ := ready(t, s)
		// A previous claim recorded an open blocker; a legacy client's
		// unnumbered approval cannot answer it and must not publish.
		gap := p.Review{Round: 1, Decision: "changes", Message: "the export must stream",
			Head: "cafe000", Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows"}}}
		if w := execCall(t, s, "review", j.Claim, gap); w.Code != 200 {
			t.Fatalf("the history round: %d %s", w.Code, w.Body.String())
		}
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		next, cand := ready(t, s)
		if err := s.Finish(t.Context(), next.Claim, p.Result{Status: "ready", Summary: "done", Head: cand.Head,
			Review: p.Review{Decision: "approve", Message: "old client", Head: cand.Head, Base: next.Base, Digest: next.Digest}}); err == nil ||
			!strings.Contains(err.Error(), "unresolved findings") {
			t.Fatalf("a legacy approval must not publish over an open blocker: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
		// Once the claim itself has recorded a structured conclusion, its
		// deliveries go through the recorded round: an unnumbered approval
		// can no longer pose as a legacy record.
		answered := p.Review{Round: 2, Decision: "approve", Message: "streaming added",
			Head: cand.Head, Base: next.Base, Digest: next.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Status: "resolved", Basis: "streamed"}}}
		if w := execCall(t, s, "review", next.Claim, answered); w.Code != 200 {
			t.Fatalf("the answering record: %d %s", w.Code, w.Body.String())
		}
		if err := s.Finish(t.Context(), next.Claim, p.Result{Status: "ready", Summary: "done", Head: cand.Head,
			Review: p.Review{Decision: "approve", Message: "old client", Head: cand.Head, Base: next.Base, Digest: next.Digest}}); err == nil ||
			!strings.Contains(err.Error(), "already recorded structured review rounds") {
			t.Fatalf("a claim that recorded rounds must deliver the recorded round, not a legacy approval: %v", err)
		}
		d, err := readDecision(t.Context(), pr, j.Issue.ID)
		if err != nil || len(d.Rounds) != 2 || d.Rounds[1].Round != 2 || d.Rounds[1].Message != "streaming added" {
			t.Fatalf("the refused legacy delivery recorded nothing: %+v %v", d.Rounds, err)
		}
	})
	t.Run("a modern field or negative round cannot pose as legacy", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, cand := ready(t, s)
		for _, bad := range []struct {
			name string
			v    p.Review
		}{
			{"member bound", p.Review{Decision: "approve", Message: "old client", Head: cand.Head, Base: j.Base, Digest: j.Digest, Member: "review"}},
			{"reviewer bound", p.Review{Decision: "approve", Message: "old client", Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin"}},
			{"negative round", p.Review{Round: -1, Decision: "approve", Message: "old client", Head: cand.Head, Base: j.Base, Digest: j.Digest}},
		} {
			res := p.Result{Status: "ready", Summary: "done", Head: cand.Head, Review: bad.v}
			if err := s.Finish(t.Context(), j.Claim, res); err == nil || !strings.Contains(err.Error(), "not a legacy record") {
				t.Fatalf("%s must deliver through its recorded round: %v", bad.name, err)
			}
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish or record a review: %+v", f)
		}
	})
}

// TestReviewLogServesRecordedHistory: the console's authenticated reader can
// query the recorded review history read-only under /api/logs/*, per issue;
// an unauthenticated request and an unknown project find nothing.
func TestReviewLogServesRecordedHistory(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, cand := ready(t, s)
	rec := p.Review{Round: 1, Decision: "wait", Message: "need the bench log",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
		Findings: []p.Finding{{ID: "F1", Severity: "gap", Title: "no bench evidence"}}}
	if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
		t.Fatalf("the record: %d %s", w.Code, w.Body.String())
	}
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	get := func(user, pass, project, issue string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "/api/logs/review?project="+project+"&issue="+issue, nil)
		if user != "" {
			r.SetBasicAuth(user, pass)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := get("", "", pr.Name, j.Issue.ID); w.Code != 401 {
		t.Fatalf("without console credentials the history is closed: %d", w.Code)
	}
	w := get("admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != 200 {
		t.Fatalf("the console reader must see the history: %d %s", w.Code, w.Body.String())
	}
	var rounds []p.Review
	if err := json.Unmarshal(w.Body.Bytes(), &rounds); err != nil || len(rounds) != 1 || rounds[0].Message != "need the bench log" {
		t.Fatalf("the recorded round is served: %s %v", w.Body.String(), err)
	}
	if w := get("admin", "pass", pr.Name, "other-issue"); w.Code != 200 {
		t.Fatalf("another issue queries fine: %d", w.Code)
	} else if strings.Contains(w.Body.String(), "bench log") {
		t.Fatalf("one issue's history never leaks into another's query: %s", w.Body.String())
	}
	if w := get("admin", "pass", "no-such-project", j.Issue.ID); w.Code != 404 {
		t.Fatalf("an unknown project finds nothing: %d", w.Code)
	}
}

// TestNewClaimCarriesNoOtherIssueHistory: a newly created issue's claim
// receives no other issue's review history or handoff — recorded material
// stays scoped to its own issue.
func TestNewClaimCarriesNoOtherIssueHistory(t *testing.T) {
	s, f, _, _ := setup(t, false)
	j, cand := ready(t, s)
	rec := p.Review{Round: 1, Decision: "wait", Message: "need the bench log",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
		t.Fatalf("the record: %d %s", w.Code, w.Body.String())
	}
	// The first issue leaves the queue, so the newly created one claims.
	f.issues[0].Closed = true
	f.issues = append(f.issues, p.Issue{ID: "fresh", Title: "other work", Body: "another goal"})
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(t.Context())
	if err != nil || next.Claim == "" || next.Issue.ID != "fresh" {
		t.Fatalf("the new issue claims: %+v %v", next, err)
	}
	if len(next.Rounds) != 0 || next.Handoff != nil || len(next.Spec) != 0 {
		t.Fatalf("a new issue carries no other task's private material: %+v", next)
	}
}

// TestRecordRoundFindingRefContracts: a persisted record's findings are
// fully identified — an empty tracker ID cannot enter, a known finding
// cannot restate the severity it was recorded with, and a brand-new finding
// arrives open under exactly the next tracker ID. A partial approval of a
// non-code object records without a Git candidate, but only for content
// this task's artifact archive really holds — a fabricated, foreign,
// corrupted or missing digest refuses the record — and its delivery is
// refused outright: a partial pass never publishes the candidate.
func TestRecordRoundFindingRefContracts(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	j, cand := ready(t, s)
	ctx := t.Context()
	round := func(decision string, findings []p.Finding) p.Review {
		return p.Review{Round: 1, Decision: decision, Message: "m",
			Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: findings}
	}
	for _, bad := range []struct {
		name string
		r    p.Review
	}{
		{"empty tracker id", round("changes", []p.Finding{{Severity: "blocker", Title: "unidentified"}})},
		{"unknown tracker id", round("changes", []p.Finding{{ID: "F3", Severity: "blocker", Title: "skips F1"}})},
		{"new id arrives resolved", round("changes", []p.Finding{{ID: "F1", Severity: "blocker", Title: "x", Status: "resolved", Basis: "b"}})},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.r); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 0 {
		t.Fatalf("refused findings record nothing: %+v %v", d.Rounds, err)
	}
	if w := execCall(t, s, "review", j.Claim, round("changes", []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows"}})); w.Code != 200 {
		t.Fatalf("the first blocker enters the tracker as F1: %d %s", w.Code, w.Body.String())
	}
	down := round("wait", []p.Finding{{ID: "F1", Severity: "suggestion", Title: "export drops rows"}})
	down.Round = 2
	if w := execCall(t, s, "review", j.Claim, down); w.Code != 422 {
		t.Fatalf("a restated severity must be refused: %d %s", w.Code, w.Body.String())
	}
	// A partial approval of a non-code object records without a Git
	// candidate — but only for content this task's artifact archive really
	// holds: the stated digest must be the SHA-256 of an archived file.
	content := []byte("bench 10x, all green\n")
	sum := sha256.Sum256(content)
	digest := fmt.Sprintf("%x", sum)
	writeArchive := func(name string, data []byte) {
		t.Helper()
		if err := os.MkdirAll(j.ArtifactDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(j.ArtifactDir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	object := func(d string) p.Review {
		return p.Review{Round: 2, Decision: "approve", Message: "the report is sound",
			Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Object: "bench-log.md", ObjectDigest: d}
	}
	for _, bad := range []struct{ name, digest string }{
		{"fabricated digest", strings.Repeat("ab", 32)},
		{"digest of another version", fmt.Sprintf("%x", sha256.Sum256([]byte("an older draft\n")))},
		{"uppercase digest", strings.ToUpper(digest)},
		{"short digest", "cafe"},
	} {
		if w := execCall(t, s, "review", j.Claim, object(bad.digest)); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	// A corrupted archive entry — the right name, different bytes — is
	// refused, and so is a missing one.
	writeArchive(digest, []byte("tampered\n"))
	if w := execCall(t, s, "review", j.Claim, object(digest)); w.Code != 422 {
		t.Fatalf("a corrupt archive entry must be refused: %d %s", w.Code, w.Body.String())
	}
	if err := os.Remove(filepath.Join(j.ArtifactDir, digest)); err != nil {
		t.Fatal(err)
	}
	if w := execCall(t, s, "review", j.Claim, object(digest)); w.Code != 422 {
		t.Fatalf("a missing archive entry must be refused: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 1 {
		t.Fatalf("refused objects record nothing beyond the tracked blocker: %+v %v", d.Rounds, err)
	}
	writeArchive(digest, content)
	partial := object(digest)
	if w := execCall(t, s, "review", j.Claim, partial); w.Code != 200 {
		t.Fatalf("a partial approval of really archived content records without head or baseline: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 2 ||
		d.Rounds[1].Object != "bench-log.md" || d.Rounds[1].ObjectDigest != digest || d.Rounds[1].Head != "" {
		t.Fatalf("the partial pass is recorded with its object and no candidate: %+v %v", d.Rounds, err)
	}
	deliver := p.Result{Status: "ready", Summary: "done", Head: cand.Head, Review: partial}
	deliver.Review.Head, deliver.Review.Base = cand.Head, j.Base // a full approval rebuilt over the partial record
	if err := s.Finish(ctx, j.Claim, deliver); err == nil || !strings.Contains(err.Error(), "never publishes") {
		t.Fatalf("a partial approval must not deliver: %v", err)
	}
	if f.pr.ID != "" || f.records != 0 {
		t.Fatalf("nothing may publish or record a review: %+v", f)
	}
}
