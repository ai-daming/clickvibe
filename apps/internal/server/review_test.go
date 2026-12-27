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
	s.EnableConsoleLogin()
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
	t.Parallel()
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
	t.Parallel()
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

// TestRecordRoundOnlyAppendsTheNextRound: the recorded history is
// consecutive — a record may skip ahead, arrive out of order, or leave a
// gap no more than it may rewrite a recorded round. Only the next round
// number is accepted.
func TestRecordRoundOnlyAppendsTheNextRound(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	t.Run("only the exact current recorded approval may publish", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, r := ready(t, s)
		approve := r.Review
		approve.Round, approve.Reviewer, approve.Guidance = 1, "builtin", "aa110001"
		reject := func(review p.Review, why string) {
			t.Helper()
			candidate := r
			candidate.Review = review
			if err := s.Finish(t.Context(), j.Claim, candidate); err == nil || !strings.Contains(err.Error(), why) {
				t.Fatalf("want %q, got %v", why, err)
			}
			if d, err := readDecision(t.Context(), pr, j.Issue.ID); err != nil || d.Delivery != nil || f.pr.ID != "" || f.records != 0 {
				t.Fatalf("refused review produced delivery: %+v %v", d, err)
			}
		}
		reject(approve, "never recorded")
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
		forged := approve
		forged.Message = "forged conclusion"
		reject(forged, "cannot be rewritten")
		veto := p.Review{Round: 2, Decision: "changes", Message: "the reviewer vetoed",
			Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "broken on retry"}}}
		if w := execCall(t, s, "review", j.Claim, veto); w.Code != 200 {
			t.Fatalf("the veto round: %d %s", w.Code, w.Body.String())
		}
		reject(approve, "superseded")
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
	t.Parallel()
	s, f, pr, _ := setup(t, false)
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
	t.Parallel()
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
		if err := os.MkdirAll(s.artifactDir(j.Project.Name, j.Issue.ID), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), name), data, 0o600); err != nil {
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
	if err := os.Remove(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), digest)); err != nil {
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

// TestRecordRoundKinds: the review history carries the Lead's atomic
// invitation — one record binding the whole roster before any session
// starts — and each conclusion's organizational kind is copied from its
// assignment. A consult approval is recorded over open formal findings
// without answering them — inviting a consult never adds a delivery gate —
// while a formal approval still is; a specialist or consult conclusion
// without a recorded invitation, an unknown kind, and a second conclusion
// by the same member for one invitation are all refused, and the invitation
// and kinds reach the next claim with the history.
func TestRecordRoundKinds(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)

	base := p.Review{Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	blocker := base
	blocker.Round, blocker.Decision, blocker.Message = 1, "changes", "formal blocker"
	blocker.Head, blocker.Base = cand.Head, j.Base
	blocker.Findings = []p.Finding{{ID: "F1", Severity: "blocker", Title: "races on close"}}
	if w := execCall(t, s, "review", j.Claim, blocker); w.Code != 200 {
		t.Fatalf("the formal blocker records: %d %s", w.Code, w.Body.String())
	}

	bogus := base
	bogus.Round, bogus.Decision, bogus.Message, bogus.Kind = 2, "wait", "m", "vote"
	bogus.Head = cand.Head
	if w := execCall(t, s, "review", j.Claim, bogus); w.Code != 422 {
		t.Fatalf("an unknown kind must be refused: %d %s", w.Code, w.Body.String())
	}

	// A specialist conclusion needs the recorded invitation it answers: an
	// unnumbered one and a negative invitation round are both refused.
	noInvite := base
	noInvite.Round, noInvite.Decision, noInvite.Message = 2, "approve", "scope holds"
	noInvite.Head, noInvite.Base = cand.Head, j.Base
	noInvite.Kind, noInvite.Member, noInvite.Reviewer = p.KindSpecialist, "sec", "sec"
	if w := execCall(t, s, "review", j.Claim, noInvite); w.Code != 422 || !strings.Contains(w.Body.String(), "recorded invitation") {
		t.Fatalf("a specialist conclusion without an invitation must be refused: %d %s", w.Code, w.Body.String())
	}
	negative := noInvite
	negative.Invite = -1
	if w := execCall(t, s, "review", j.Claim, negative); w.Code != 422 {
		t.Fatalf("a negative invitation round must be refused: %d %s", w.Code, w.Body.String())
	}

	// The Lead opens one review batch: one atomic invitation binding its
	// whole roster before any session starts.
	invite := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "review the release",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{
			{Member: "peer", Reviewer: "peerdef", Guidance: "gv1", Kind: p.KindConsult},
			{Member: "sec", Reviewer: "secdef", Guidance: "gv2", Kind: p.KindSpecialist, Scope: "security"},
		}}
	if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
		t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
	}

	// The consult approval records over the open formal blocker.
	consult := p.Review{Round: 3, Decision: "approve", Message: "advisory ok", Kind: p.KindConsult,
		Member: "peer", Invite: 2, Reviewer: "peerdef", Guidance: "gv1",
		Head: cand.Head, Base: j.Base, Digest: j.Digest}
	if w := execCall(t, s, "review", j.Claim, consult); w.Code != 200 {
		t.Fatalf("a consult approval records over open formal findings: %d %s", w.Code, w.Body.String())
	}

	// The default reviewer's formal approval still answers open blockers.
	formal := base
	formal.Round, formal.Decision, formal.Message = 4, "approve", "not answering the blocker"
	formal.Head, formal.Base = cand.Head, j.Base
	if w := execCall(t, s, "review", j.Claim, formal); w.Code != 422 || !strings.Contains(w.Body.String(), "unresolved") {
		t.Fatalf("a formal approval still answers open blockers: %d %s", w.Code, w.Body.String())
	}

	// The specialist approval resolving the blocker records under its
	// assignment — kind, reviewer, guidance, scope and candidate all from
	// the invitation, one conclusion per member.
	spec := p.Review{Round: 4, Decision: "approve", Message: "scope holds", Kind: p.KindSpecialist,
		Member: "sec", Invite: 2, Assigned: "security", Reviewer: "secdef", Guidance: "gv2",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "races on close", Status: p.StatusResolved, Basis: "lock added and re-run"}}}
	if w := execCall(t, s, "review", j.Claim, spec); w.Code != 200 {
		t.Fatalf("the specialist conclusion resolving the blocker records: %d %s", w.Code, w.Body.String())
	}

	// A second conclusion by the same member for the same invitation can
	// only flip the recorded verdict and is refused.
	flip := consult
	flip.Round, flip.Decision, flip.Message = 5, "changes", "actually no"
	if w := execCall(t, s, "review", j.Claim, flip); w.Code != 422 || !strings.Contains(w.Body.String(), "already concluded") {
		t.Fatalf("a verdict flip for one invitation must be refused: %d %s", w.Code, w.Body.String())
	}

	// The invitation and the kinds survive into the next claim's history.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if len(next.Rounds) != 4 || next.Rounds[0].Kind != "" || next.Rounds[1].Decision != p.DecisionInvite ||
		next.Rounds[2].Kind != p.KindConsult || next.Rounds[3].Kind != p.KindSpecialist {
		t.Fatalf("the next claim inherits the invitation and the kinds: %+v", next.Rounds)
	}
	if pr2, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(pr2.Rounds) != 4 {
		t.Fatalf("the history holds the invitation and all conclusions: %+v %v", pr2.Rounds, err)
	}
}

// TestFinishDeliveryRecomputeWithKinds: the Server recomputes the delivery
// decision from the recorded history on submission. Every consult or
// specialist conclusion answers the atomic invitation that commissioned it.
// A consult conclusion after the approval neither supersedes nor blocks it;
// a specialist blocker after the approval blocks the delivery with its
// finding named; an independent re-review — a fresh invitation — that
// overturns the blocker with basis unblocks it; and a consult approval can
// never pose as the delivery approval.
func TestFinishDeliveryRecomputeWithKinds(t *testing.T) {
	t.Parallel()
	guidance := func(j p.Job, v p.Review, round int) p.Review {
		v.Round, v.Reviewer, v.Guidance = round, "builtin", "aa110001"
		v.Base, v.Digest = j.Base, j.Digest
		return v
	}
	invite := func(j p.Job, v p.Review, round int, as ...p.ReviewAssignment) p.Review {
		return p.Review{Decision: p.DecisionInvite, Round: round, Message: "organize the review",
			Head: v.Head, Base: j.Base, Digest: j.Digest, Assignments: as}
	}
	invited := func(j p.Job, v p.Review, round, inv int, a p.ReviewAssignment, decision, message string) p.Review {
		return p.Review{Round: round, Decision: decision, Message: message, Head: v.Head, Base: j.Base, Digest: j.Digest,
			Kind: a.Kind, Member: a.Member, Invite: inv, Assigned: a.Scope, Reviewer: a.Reviewer, Guidance: a.Guidance}
	}
	t.Run("a consult conclusion after the approval neither supersedes nor blocks", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		approve := guidance(j, r.Review, 1)
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
		}
		peer := p.ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: p.KindConsult}
		if w := execCall(t, s, "review", j.Claim, invite(j, r.Review, 2, peer)); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		consult := invited(j, r.Review, 3, 2, peer, "changes", "advisory")
		consult.Findings = []p.Finding{{ID: "F1", Severity: "blocker", Title: "naming could be clearer"}}
		if w := execCall(t, s, "review", j.Claim, consult); w.Code != 200 {
			t.Fatalf("the consult conclusion records: %d %s", w.Code, w.Body.String())
		}
		if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: approve}); err != nil {
			t.Fatalf("a consult blocker must not block the delivery: %v", err)
		}
		if f.merges != 1 {
			t.Fatalf("the delivery publishes: %+v", f)
		}
	})
	t.Run("a specialist blocker stops delivery until independently overturned", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		approve := guidance(j, r.Review, 1)
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
		}
		sec := p.ReviewAssignment{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: p.KindSpecialist, Scope: "security"}
		if w := execCall(t, s, "review", j.Claim, invite(j, r.Review, 2, sec)); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		spec := invited(j, r.Review, 3, 2, sec, "changes", "scope fails")
		spec.Findings = []p.Finding{{ID: "F1", Severity: "blocker", Title: "injection in the new endpoint"}}
		if w := execCall(t, s, "review", j.Claim, spec); w.Code != 200 {
			t.Fatalf("the specialist conclusion records: %d %s", w.Code, w.Body.String())
		}
		err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: approve})
		if err == nil || !strings.Contains(err.Error(), "F1") {
			t.Fatalf("the specialist blocker blocks with the finding named: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish: %+v", f)
		}
		// An independent re-review overturns the blocker under the same claim.
		sec2 := p.ReviewAssignment{Member: "sec2", Reviewer: "secdef", Guidance: "gv", Kind: p.KindSpecialist, Scope: "security"}
		if w := execCall(t, s, "review", j.Claim, invite(j, r.Review, 4, sec2)); w.Code != 200 {
			t.Fatalf("the re-invitation records: %d %s", w.Code, w.Body.String())
		}
		overturn := invited(j, r.Review, 5, 4, sec2, "approve", "re-checked: the injection was a false alarm")
		overturn.Findings = []p.Finding{{ID: "F1", Severity: "blocker", Title: "injection in the new endpoint", Status: p.StatusOverturned, Basis: "parameterized query verified"}}
		if w := execCall(t, s, "review", j.Claim, overturn); w.Code != 200 {
			t.Fatalf("the independent re-review records: %d %s", w.Code, w.Body.String())
		}
		if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: approve}); err != nil {
			t.Fatalf("the overturn with basis reopens the delivery: %v", err)
		}
		if f.merges != 1 {
			t.Fatalf("the delivery publishes: %+v", f)
		}
	})
	t.Run("a consult approval cannot pose as the delivery approval", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		peer := p.ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: p.KindConsult}
		if w := execCall(t, s, "review", j.Claim, invite(j, r.Review, 1, peer)); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		consult := invited(j, r.Review, 2, 1, peer, "approve", "advisory ok")
		if w := execCall(t, s, "review", j.Claim, consult); w.Code != 200 {
			t.Fatalf("the consult approval records: %d %s", w.Code, w.Body.String())
		}
		err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: consult})
		if err == nil || !strings.Contains(err.Error(), "no delivery review") {
			t.Fatalf("only a delivery-kind approval publishes: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
	t.Run("the aggregate never mistakes a consult invitation for the delivery candidate", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, r := ready(t, s)
		approve := guidance(j, r.Review, 1)
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
		}
		// The Lead sends a design to a consult reviewer while the approval
		// stands: the invitation is candidate-free — it binds an archived
		// object — and opens no delivery review, so the aggregate must keep
		// reporting the approved candidate, never the invitation's empty one.
		content := []byte("the design: one queue, at-least-once delivery\n")
		sum := sha256.Sum256(content)
		od := fmt.Sprintf("%x", sum)
		if err := os.MkdirAll(s.artifactDir(j.Project.Name, j.Issue.ID), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), od), content, 0o600); err != nil {
			t.Fatal(err)
		}
		peer := p.ReviewAssignment{Member: "peer", Reviewer: "peerdef", Guidance: "gv", Kind: p.KindConsult}
		inv := invite(j, r.Review, 2, peer)
		inv.Head = ""
		inv.Object, inv.ObjectDigest = "design.md", od
		if w := execCall(t, s, "review", j.Claim, inv); w.Code != 200 {
			t.Fatalf("the consult invitation records: %d %s", w.Code, w.Body.String())
		}
		readyState, reasons := aggregate(t, s, pr.Name, j.Issue.ID)
		if !readyState || reasons != "" {
			t.Fatalf("a consult invitation never displaces the standing approval: %v %q", readyState, reasons)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("the read adds no write: %+v", f)
		}
	})
}

// TestRecordRoundInvitationBinding: a conclusion is bound to the recorded
// invitation it answers. The invitation event must sit in the history under
// the live claim — never in an earlier execution's snapshot — and the
// conclusion must answer it under its own assignment: the invited member,
// definition, guidance version, kind, formal scope and the exact candidate
// or object binding are all copied from the invitation, never from the
// reviewer's word, and no invitation can commission a reserved participant
// name. A forged member id, a borrowed assignment, a slipped-in object, an
// orphaned invitation round, a verdict flip by the same member and a
// default conclusion covering a group that has not spoken all refuse; a
// late answer a newer invitation or an independent conclusion already
// superseded is refused after the idempotent tail check — a slow member of
// an older batch can never override the newer organization's veto; the
// exact tail resubmitted is the idempotent retry, a late record after the
// claim is lost never enters the history, and the next execution
// re-organizes the review instead of answering an inherited invitation.
func TestRecordRoundInvitationBinding(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)

	invite := p.Review{Decision: p.DecisionInvite, Round: 1, Message: "review the candidate together",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{
			{Member: "a", Reviewer: "x", Guidance: "gv"},
			{Member: "b", Reviewer: "x", Guidance: "gv"},
			{Member: "c", Reviewer: "y", Guidance: "gv2"},
		}}
	if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
		t.Fatalf("the roster invitation records before any session starts: %d %s", w.Code, w.Body.String())
	}
	// A built-in participant name is never commissionable: no invitation can
	// poach the Lead's or the reserved reviewer's identity, whatever else is
	// well-formed about the record.
	for _, reserved := range []string{"lead", "review"} {
		poach := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "impersonating a reserved participant",
			Head: cand.Head, Base: j.Base, Digest: j.Digest,
			Assignments: []p.ReviewAssignment{{Member: reserved, Reviewer: "x", Guidance: "gv"}}}
		if w := execCall(t, s, "review", j.Claim, poach); w.Code != 422 || !strings.Contains(w.Body.String(), "reserved or unsafe") {
			t.Fatalf("a reserved member id %q must be refused: %d %s", reserved, w.Code, w.Body.String())
		}
	}
	concl := func(round int, member, decision, message string) p.Review {
		a := invite.Assignment(member)
		return p.Review{Round: round, Decision: decision, Message: message, Head: cand.Head, Base: j.Base,
			Digest: j.Digest, Member: member, Invite: 1, Reviewer: a.Reviewer, Guidance: a.Guidance}
	}

	// A member id the invitation never commissioned cannot borrow the batch.
	ghost := concl(2, "a", "approve", "ok")
	ghost.Member = "ghost"
	if w := execCall(t, s, "review", j.Claim, ghost); w.Code != 422 || !strings.Contains(w.Body.String(), "binds no reviewer") {
		t.Fatalf("a forged member id must be refused: %d %s", w.Code, w.Body.String())
	}
	for _, bad := range []struct {
		name string
		mut  func(p.Review) p.Review
	}{
		{"foreign reviewer", func(r p.Review) p.Review { r.Reviewer = "other"; return r }},
		{"foreign guidance", func(r p.Review) p.Review { r.Guidance = "other-version"; return r }},
		{"slipped kind", func(r p.Review) p.Review { r.Kind = p.KindSpecialist; return r }},
		{"assigned scope", func(r p.Review) p.Review { r.Assigned = "security"; return r }},
		{"other candidate", func(r p.Review) p.Review { r.Head = "cafe000"; return r }},
		{"other baseline", func(r p.Review) p.Review { r.Base = "other"; return r }},
		{"unarchived object in candidate batch", func(r p.Review) p.Review { r.Object, r.ObjectDigest = "note.md", "aa"; return r }},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.mut(concl(2, "a", "approve", "ok"))); w.Code != 422 {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	// A conclusion answering an invitation the history does not record is
	// refused outright.
	orphan := concl(2, "a", "approve", "ok")
	orphan.Invite = 7
	if w := execCall(t, s, "review", j.Claim, orphan); w.Code != 422 {
		t.Fatalf("a conclusion without its recorded invitation must be refused: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 1 {
		t.Fatalf("refused conclusions record nothing beyond the invitation: %+v %v", d.Rounds, err)
	}

	// The first approval records, and the exact tail resubmitted is an
	// idempotent duplicate, not a second entry.
	aOK := concl(2, "a", "approve", "ok")
	if w := execCall(t, s, "review", j.Claim, aOK); w.Code != 200 {
		t.Fatalf("the first approval records: %d %s", w.Code, w.Body.String())
	}
	if w := execCall(t, s, "review", j.Claim, aOK); w.Code != 200 {
		t.Fatalf("the idempotent retry of the recorded tail is accepted: %d %s", w.Code, w.Body.String())
	}
	// A second conclusion by the same member under a new round number can
	// only flip the recorded verdict and is refused.
	flip := concl(3, "a", "changes", "actually no")
	if w := execCall(t, s, "review", j.Claim, flip); w.Code != 422 || !strings.Contains(w.Body.String(), "already concluded") {
		t.Fatalf("a verdict flip by the same member must be refused: %d %s", w.Code, w.Body.String())
	}
	// The default single reviewer cannot step in front of the open group.
	defaultVote := p.Review{Round: 3, Decision: "approve", Message: "covering the group alone",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", j.Claim, defaultVote); w.Code != 422 || !strings.Contains(w.Body.String(), "still open") {
		t.Fatalf("a default conclusion must not cover the open invitation: %d %s", w.Code, w.Body.String())
	}
	bOK := concl(3, "b", "approve", "fine")
	if w := execCall(t, s, "review", j.Claim, bOK); w.Code != 200 {
		t.Fatalf("the second approval records: %d %s", w.Code, w.Body.String())
	}

	// A second invitation re-organizes the review: batch A is superseded and
	// its conclusions can no longer arrive. Otherwise a slow member of batch
	// A could record an approval after batch B's veto already stands later
	// in the history and override it — the newest organization decides.
	invite2 := p.Review{Decision: p.DecisionInvite, Round: 4, Message: "a second batch takes over the review",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{{Member: "d", Reviewer: "x", Guidance: "gv"}}}
	if w := execCall(t, s, "review", j.Claim, invite2); w.Code != 200 {
		t.Fatalf("the second invitation records: %d %s", w.Code, w.Body.String())
	}
	veto := p.Review{Round: 5, Decision: "changes", Message: "not this version", Head: cand.Head, Base: j.Base,
		Digest: j.Digest, Member: "d", Invite: 4, Reviewer: "x", Guidance: "gv"}
	if w := execCall(t, s, "review", j.Claim, veto); w.Code != 200 {
		t.Fatalf("the second batch's veto records: %d %s", w.Code, w.Body.String())
	}
	late := concl(6, "c", "approve", "batch A answers after the re-organization")
	if w := execCall(t, s, "review", j.Claim, late); w.Code != 422 || !strings.Contains(w.Body.String(), "re-organized") {
		t.Fatalf("a late answer to a superseded batch must be refused: %d %s", w.Code, w.Body.String())
	}

	// The default single reviewer decides after the completed second unit;
	// a consult-only invitation opens no delivery review and never
	// displaces that decision — and once the independent conclusion stands,
	// an invited conclusion of an older batch can no longer arrive either.
	independent := p.Review{Round: 6, Decision: "approve", Message: "independent re-review",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", j.Claim, independent); w.Code != 200 {
		t.Fatalf("the independent conclusion records after the completed unit: %d %s", w.Code, w.Body.String())
	}
	q := p.Review{Decision: p.DecisionInvite, Round: 7, Message: "a consult look",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{{Member: "q", Reviewer: "y", Guidance: "gv2", Kind: p.KindConsult}}}
	if w := execCall(t, s, "review", j.Claim, q); w.Code != 200 {
		t.Fatalf("the consult invitation records: %d %s", w.Code, w.Body.String())
	}
	still := p.Review{Round: 8, Decision: "approve", Message: "the independent conclusion stands",
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", j.Claim, still); w.Code != 200 {
		t.Fatalf("the default reviewer still decides after a consult invitation: %d %s", w.Code, w.Body.String())
	}
	qLate := p.Review{Round: 9, Decision: "approve", Message: "the consult answers late", Kind: p.KindConsult,
		Head: cand.Head, Base: j.Base, Digest: j.Digest, Member: "q", Invite: 7, Reviewer: "y", Guidance: "gv2"}
	if w := execCall(t, s, "review", j.Claim, qLate); w.Code != 422 || !strings.Contains(w.Body.String(), "independent conclusion") {
		t.Fatalf("a conclusion superseded by the independent conclusion is refused: %d %s", w.Code, w.Body.String())
	}
	// An invitation whose reviewer has not concluded stays open and keeps
	// guarding the default reviewer.
	invite3 := p.Review{Decision: p.DecisionInvite, Round: 9, Message: "one more reviewer joins",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{{Member: "e", Reviewer: "x", Guidance: "gv"}}}
	if w := execCall(t, s, "review", j.Claim, invite3); w.Code != 200 {
		t.Fatalf("the open invitation records: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 9 {
		t.Fatalf("refused late answers record nothing: %+v %v", d.Rounds, err)
	}

	// The claim is lost: a late record can never enter the history, and the
	// next execution cannot answer an invitation it only inherited — it
	// re-organizes the review instead.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	if w := execCall(t, s, "review", j.Claim, concl(10, "c", "approve", "late")); w.Code != 409 {
		t.Fatalf("a late record under the lost claim must be refused: %d", w.Code)
	}
	next, _ := ready(t, s)
	if len(next.Rounds) != 9 {
		t.Fatalf("the next claim inherits the whole recorded history: %+v", next.Rounds)
	}
	if w := execCall(t, s, "review", next.Claim, concl(10, "c", "approve", "answering an inherited invitation")); w.Code != 422 || !strings.Contains(w.Body.String(), "earlier execution") {
		t.Fatalf("the invitation of an earlier execution is never answered by this one: %d %s", w.Code, w.Body.String())
	}
	// The open inherited invitation still guards the default reviewer of
	// the new execution: it re-invites instead of covering the group.
	inherited := defaultVote
	inherited.Round = 10
	if w := execCall(t, s, "review", next.Claim, inherited); w.Code != 422 || !strings.Contains(w.Body.String(), "still open") {
		t.Fatalf("the inherited open invitation still blocks a default conclusion: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 9 {
		t.Fatalf("nothing entered the history across the claim boundary: %+v %v", d.Rounds, err)
	}
}

// TestRecordRoundInvitationObjectBatchBinding: an object batch binds the
// invitation's archived object, its content digest and the invitation's
// baseline and issue version — every conclusion of the batch, no
// exceptions. The invitation may bind the platform's current version (the
// mid-run edit the review adopted); a conclusion still carrying the
// claim-time version then passes the outer version check but refuses on
// the batch binding, as does a conclusion on other archived bytes or on
// another baseline. Only really archived content concludes at all.
func TestRecordRoundInvitationObjectBatchBinding(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)

	content := []byte("the design: one queue, at-least-once delivery\n")
	sum := sha256.Sum256(content)
	od := fmt.Sprintf("%x", sum)
	if err := os.MkdirAll(s.artifactDir(j.Project.Name, j.Issue.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), od), content, 0o600); err != nil {
		t.Fatal(err)
	}
	// The review adopts the mid-run edit, so the invitation binds the
	// platform's current issue version while the claim still carries the
	// older one.
	f.issues[0].Body = "revised acceptance"
	fresh := p.Digest(f.issues[0])
	inv := p.Review{Decision: p.DecisionInvite, Round: 1, Message: "review the design",
		Base: j.Base, Digest: fresh, Object: "design.md", ObjectDigest: od,
		Assignments: []p.ReviewAssignment{{Member: "o", Reviewer: "x", Guidance: "gv"}}}
	if w := execCall(t, s, "review", j.Claim, inv); w.Code != 200 {
		t.Fatalf("the object invitation records: %d %s", w.Code, w.Body.String())
	}
	concl := func(digest, base, objDigest string) p.Review {
		return p.Review{Round: 2, Decision: "approve", Message: "the design holds",
			Base: base, Digest: digest, Member: "o", Invite: 1,
			Reviewer: "x", Guidance: "gv", Object: "design.md", ObjectDigest: objDigest}
	}
	for _, bad := range []struct {
		name string
		rec  p.Review
		want string
	}{
		{"claim-time version", concl(j.Digest, j.Base, od), "exactly that baseline and version"},
		{"other baseline", concl(fresh, "other", od), "exactly that baseline and version"},
		{"other bytes", concl(fresh, j.Base, fmt.Sprintf("%x", sha256.Sum256([]byte("an older draft\n")))), "binds that object and its archived content"},
	} {
		if w := execCall(t, s, "review", j.Claim, bad.rec); w.Code != 422 || !strings.Contains(w.Body.String(), bad.want) {
			t.Fatalf("%s must be refused: %d %s", bad.name, w.Code, w.Body.String())
		}
	}
	if w := execCall(t, s, "review", j.Claim, concl(fresh, j.Base, od)); w.Code != 200 {
		t.Fatalf("the conclusion on the invited object, baseline and version records: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 2 ||
		d.Rounds[1].Object != "design.md" || d.Rounds[1].Digest != fresh || d.Rounds[1].Head != "" {
		t.Fatalf("only the exactly bound conclusion entered the history: %+v %v", d.Rounds, err)
	}
}

// TestFinishDeliveryWaitsForInvitedGroup: one invitation's invited delivery
// reviewers stand together. Two approvals plus one summary-only wait block
// the delivery in every ordering — the wait vetoes the unit's approvals
// whichever side of them it lands on — a member that never concluded is a
// missing vote that the decision aggregate reports, a complete unit of
// three approvals publishes, an approval recorded before the invitation
// cannot stand behind the group it displaced, and an independent re-review
// by the default reviewer decides after the unit.
func TestFinishDeliveryWaitsForInvitedGroup(t *testing.T) {
	t.Parallel()
	members := []p.ReviewAssignment{
		{Member: "a", Reviewer: "x", Guidance: "gv"},
		{Member: "b", Reviewer: "x", Guidance: "gv"},
		{Member: "c", Reviewer: "x", Guidance: "gv"},
	}
	open := func(t *testing.T, s *Server, j p.Job, r p.Result) p.Review {
		t.Helper()
		invite := p.Review{Decision: p.DecisionInvite, Round: 1, Message: "review the candidate together",
			Head: r.Head, Base: j.Base, Digest: j.Digest, Assignments: members}
		if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		return invite
	}
	concl := func(invite *p.Review, round int, member, decision, message string) p.Review {
		a := invite.Assignment(member)
		return p.Review{Round: round, Decision: decision, Message: message, Head: invite.Head,
			Base: invite.Base, Digest: invite.Digest, Member: member, Invite: invite.Round,
			Reviewer: a.Reviewer, Guidance: a.Guidance}
	}
	for _, order := range []struct {
		name  string
		steps [][2]string // member, decision
	}{
		{"wait lands after the approvals", [][2]string{{"a", "approve"}, {"b", "approve"}, {"c", "wait"}}},
		{"wait lands before the approvals", [][2]string{{"c", "wait"}, {"a", "approve"}, {"b", "approve"}}},
		{"wait lands between the approvals", [][2]string{{"a", "approve"}, {"c", "wait"}, {"b", "approve"}}},
	} {
		t.Run(order.name, func(t *testing.T) {
			s, f, _, _ := setup(t, false)
			j, r := ready(t, s)
			invite := open(t, s, j, r)
			var lastOK p.Review
			round := 2
			for _, step := range order.steps {
				rec := concl(&invite, round, step[0], step[1], step[1]+" summary")
				if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
					t.Fatalf("the conclusion of %s records: %d %s", step[0], w.Code, w.Body.String())
				}
				if step[1] == "approve" {
					lastOK = rec
				}
				round++
			}
			err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: lastOK})
			if err == nil || !strings.Contains(err.Error(), "same invitation") {
				t.Fatalf("the summary-only wait vetoes the unit's approvals: %v", err)
			}
			if f.pr.ID != "" || f.records != 0 {
				t.Fatalf("nothing may publish: %+v", f)
			}
			// An independent re-review by the default reviewer decides after
			// the unit and publishes.
			review := p.Review{Round: round, Decision: "approve", Message: "re-reviewed independently",
				Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
			if w := execCall(t, s, "review", j.Claim, review); w.Code != 200 {
				t.Fatalf("the independent re-review records: %d %s", w.Code, w.Body.String())
			}
			if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: review}); err != nil {
				t.Fatalf("the independent re-review publishes: %v", err)
			}
			if f.merges != 1 {
				t.Fatalf("the delivery publishes: %+v", f)
			}
		})
	}
	t.Run("a missing vote blocks and the aggregate reports it", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		j, r := ready(t, s)
		invite := open(t, s, j, r)
		aOK := concl(&invite, 2, "a", "approve", "ok")
		bOK := concl(&invite, 3, "b", "approve", "fine")
		for _, rec := range []p.Review{aOK, bOK} {
			if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
				t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
			}
		}
		ready, reasons := aggregate(t, s, pr.Name, j.Issue.ID)
		if ready || !strings.Contains(reasons, `"c"`) || !strings.Contains(reasons, "not concluded") {
			t.Fatalf("the aggregate reports the missing vote: %v %q", ready, reasons)
		}
		err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: bOK})
		if err == nil || !strings.Contains(err.Error(), "not concluded") {
			t.Fatalf("a member that never concluded is a missing vote: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
	t.Run("two approvals complete the three-reviewer unit", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		invite := open(t, s, j, r)
		for round, member := range []string{"a", "b", "c"} {
			rec := concl(&invite, round+2, member, "approve", "ok")
			if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
				t.Fatalf("the approval of %s records: %d %s", member, w.Code, w.Body.String())
			}
			if member != "c" {
				continue
			}
			if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: rec}); err != nil {
				t.Fatalf("the complete unit publishes with its latest approval: %v", err)
			}
		}
		if f.merges != 1 {
			t.Fatalf("the delivery publishes: %+v", f)
		}
	})
	t.Run("an approval recorded before the invitation cannot stand behind the group", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		j, r := ready(t, s)
		approve := p.Review{Round: 1, Decision: "approve", Message: "earlier approval",
			Head: r.Head, Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
		if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
			t.Fatalf("the earlier approval records: %d %s", w.Code, w.Body.String())
		}
		roster := members[:2]
		invite := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "a fresh group reviews the same candidate",
			Head: r.Head, Base: j.Base, Digest: j.Digest, Assignments: roster}
		if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		err := s.Finish(t.Context(), j.Claim, p.Result{Status: "ready", Summary: "done", Head: r.Head, Review: approve})
		if err == nil || !strings.Contains(err.Error(), "not concluded") {
			t.Fatalf("the displaced approval cannot stand behind the pending group: %v", err)
		}
		if f.pr.ID != "" || f.records != 0 {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
}

// aggregate queries the console's decision aggregate for the issue.
func aggregate(t *testing.T, s *Server, project, issue string) (bool, string) {
	t.Helper()
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	req := httptest.NewRequest("GET", "/api/logs/review?project="+project+"&issue="+issue+"&decision=1", nil)
	req.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("the decision aggregate: %d %s", w.Code, w.Body.String())
	}
	var agg struct {
		Ready   bool     `json:"ready"`
		Reasons []string `json:"reasons"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &agg); err != nil {
		t.Fatal(err)
	}
	return agg.Ready, strings.Join(agg.Reasons, "; ")
}

// TestDeliveryBlocksOnMissingSpecialistAfterRestart: an execution approves,
// invites a formal specialist and dies. The next execution inherits the
// invitation: the decision aggregate reports the missing specialist as the
// blocking reason, a legacy unnumbered approval can never bypass the newer
// gates, and the new execution recovers by re-inviting the scope — the
// fresh specialist approval and its own approval publish.
func TestDeliveryBlocksOnMissingSpecialistAfterRestart(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	approve := r.Review
	approve.Round, approve.Reviewer, approve.Guidance = 1, "builtin", "aa110001"
	if w := execCall(t, s, "review", j.Claim, approve); w.Code != 200 {
		t.Fatalf("the approval records: %d %s", w.Code, w.Body.String())
	}
	invite := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "security review of the candidate",
		Head: r.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{{Member: "sec", Reviewer: "secdef", Guidance: "gv", Kind: p.KindSpecialist, Scope: "security"}}}
	if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
		t.Fatalf("the specialist invitation records: %d %s", w.Code, w.Body.String())
	}

	// The execution is lost; the next one inherits the whole history.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, cand := ready(t, s)
	if len(next.Rounds) != 2 || next.Rounds[1].Decision != p.DecisionInvite {
		t.Fatalf("the next claim inherits the invitation: %+v", next.Rounds)
	}

	// The aggregate reports the missing specialist as the blocking reason.
	readyState, reasons := aggregate(t, s, pr.Name, j.Issue.ID)
	if readyState || !strings.Contains(reasons, `"security"`) || !strings.Contains(reasons, `"sec"`) {
		t.Fatalf("the aggregate reports the unmet formal scope: %v %q", readyState, reasons)
	}

	// A legacy unnumbered approval of an old team cannot bypass the newer
	// gates: the history holds records the legacy contract cannot answer.
	legacy := p.Result{Status: "ready", Summary: "done", Head: cand.Head,
		Review: p.Review{Decision: "approve", Message: "old client", Head: cand.Head, Base: next.Base, Digest: next.Digest}}
	if err := s.Finish(t.Context(), next.Claim, legacy); err == nil || !strings.Contains(err.Error(), "cannot answer") {
		t.Fatalf("a legacy approval must not publish over the newer records: %v", err)
	}

	// The new execution re-invites the scope; the fresh specialist approval
	// satisfies it, and the new execution's own approval publishes.
	reinvite := p.Review{Decision: p.DecisionInvite, Round: 3, Message: "the specialist never answered; re-invite the scope",
		Head: cand.Head, Base: next.Base, Digest: next.Digest,
		Assignments: []p.ReviewAssignment{{Member: "sec2", Reviewer: "secdef", Guidance: "gv", Kind: p.KindSpecialist, Scope: "security"}}}
	if w := execCall(t, s, "review", next.Claim, reinvite); w.Code != 200 {
		t.Fatalf("the re-invitation records: %d %s", w.Code, w.Body.String())
	}
	spec := p.Review{Round: 4, Decision: "approve", Message: "scope holds", Kind: p.KindSpecialist,
		Member: "sec2", Invite: 3, Assigned: "security", Reviewer: "secdef", Guidance: "gv",
		Head: cand.Head, Base: next.Base, Digest: next.Digest}
	if w := execCall(t, s, "review", next.Claim, spec); w.Code != 200 {
		t.Fatalf("the fresh specialist approval records: %d %s", w.Code, w.Body.String())
	}
	own := p.Review{Round: 5, Decision: "approve", Message: "approved afresh",
		Head: cand.Head, Base: next.Base, Digest: next.Digest, Reviewer: "builtin", Guidance: "aa110001"}
	if w := execCall(t, s, "review", next.Claim, own); w.Code != 200 {
		t.Fatalf("the new approval records: %d %s", w.Code, w.Body.String())
	}
	if readyState, reasons := aggregate(t, s, pr.Name, j.Issue.ID); !readyState {
		t.Fatalf("the re-invited scope completes the delivery: %v %q", readyState, reasons)
	}
	if err := s.Finish(t.Context(), next.Claim, p.Result{Status: "ready", Summary: "done", Head: cand.Head, Review: own}); err != nil {
		t.Fatalf("the recovered delivery publishes: %v", err)
	}
	_ = ctx
}

// TestReviewReadbackAllKindsAcrossClaim: every formal record kind —
// invitation, invited delivery changes, consult wait, Lead design reset and
// the complete-candidate approval — is readable under the live claim in its
// original ownership and round order, and survives a lost claim into the next
// claim's snapshot and readback. A missing or revoked claim reads nothing.
func TestReviewReadbackAllKindsAcrossClaim(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)
	base := func(round int, decision, message string) p.Review {
		return p.Review{Round: round, Decision: decision, Message: message,
			Head: cand.Head, Base: j.Base, Digest: j.Digest}
	}
	invite := base(1, p.DecisionInvite, "review the candidate")
	invite.Assignments = []p.ReviewAssignment{
		{Member: "alice", Reviewer: "builtin", Guidance: "g1"},
		{Member: "bob", Reviewer: "builtin", Guidance: "g1", Kind: p.KindConsult},
	}
	changes := base(2, "changes", "needs a guard")
	changes.Member, changes.Invite, changes.Reviewer, changes.Guidance = "alice", 1, "builtin", "g1"
	changes.Findings = []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "missing guard"}}
	wait := base(3, "wait", "need the bench log")
	wait.Member, wait.Invite, wait.Reviewer, wait.Guidance, wait.Kind = "bob", 1, "builtin", "g1", p.KindConsult
	reset := base(4, p.DecisionReset, "systemic rework across entries")
	reset.Member = "lead"
	reset.Findings = []p.Finding{{ID: "F2", Severity: p.SeverityReset, Title: "same rule fails"}}
	approve := base(5, "approve", "guard and shared rule verified")
	approve.Reviewer, approve.Guidance = "builtin", "g1"
	approve.Findings = []p.Finding{
		{ID: "F1", Severity: p.SeverityBlocker, Title: "missing guard", Status: p.StatusResolved, Basis: "guard test re-run"},
		{ID: "F2", Severity: p.SeverityReset, Title: "same rule fails", Status: p.StatusResolved, Basis: "shared rule checked across entry points"},
	}
	want := []p.Review{invite, changes, wait, reset, approve}
	for _, r := range want {
		if w := execCall(t, s, "review", j.Claim, r); w.Code != 200 {
			t.Fatalf("record round %d (%s): %d %s", r.Round, r.Decision, w.Code, w.Body.String())
		}
	}
	read := func(claim string) *httptest.ResponseRecorder {
		return execCall(t, s, "reviews", claim, nil)
	}
	w := read(j.Claim)
	if w.Code != 200 {
		t.Fatalf("live claim readback: %d %s", w.Code, w.Body.String())
	}
	var got []p.Review
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != len(want) {
		t.Fatalf("readback rounds: %+v %v", got, err)
	}
	for i := range want {
		if !sameReview(got[i], want[i]) {
			t.Fatalf("round %d readback changed ownership or fields: got %+v want %+v", i+1, got[i], want[i])
		}
	}
	if w := read("stolen-claim"); w.Code != 409 {
		t.Fatalf("a claim the Server does not hold cannot read history: %d %s", w.Code, w.Body.String())
	}

	// The claim expires and a new execution takes over: the snapshot and the
	// readback both carry the complete recorded history, and the old claim
	// can no longer read it.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatalf("next claim: %+v %v", next, err)
	}
	if len(next.Rounds) != len(want) {
		t.Fatalf("the new claim must inherit every recorded round: %+v", next.Rounds)
	}
	for i := range want {
		if !sameReview(next.Rounds[i], want[i]) {
			t.Fatalf("inherited round %d changed: %+v", i+1, next.Rounds[i])
		}
	}
	if w := read(j.Claim); w.Code != 409 {
		t.Fatalf("an expired claim cannot read history: %d %s", w.Code, w.Body.String())
	}
	if w := read(next.Claim); w.Code != 200 {
		t.Fatalf("the new claim reads the inherited history: %d %s", w.Code, w.Body.String())
	} else {
		got = nil
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != len(want) {
			t.Fatalf("new claim readback: %+v %v", got, err)
		}
	}

	// No claim header reads nothing as well.
	r := httptest.NewRequest("POST", "/api/v1/exec/reviews", strings.NewReader("null"))
	r.Header.Set("Authorization", "Bearer private")
	w = httptest.NewRecorder()
	s.Handler("private", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })).ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatalf("unclaimed readback must be refused: %d %s", w.Code, w.Body.String())
	}
	_ = pr
}
