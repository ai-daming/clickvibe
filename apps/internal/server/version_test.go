package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A merged or closed issue takes no more external writes — including the
// reject entry: the leftover proposal is discarded honestly, the thread is
// not written, and the body stays untouched.
func TestRejectBodyOnClosedIssueWritesNothing(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, _ := ready(t, s)
	injectProposal(t, s, pr, j.Issue.ID, j.Digest, "late correction", "")
	f.issues[0].Closed = true // closed externally while the proposal sat open
	before, _ := f.Get(ctx, j.Issue.ID)
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: id, Text: "late reject"}); err == nil ||
		!strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("the closed issue must refuse honestly: %v", err)
	}
	after, _ := f.Get(ctx, j.Issue.ID)
	if after.Body != before.Body || !after.Closed {
		t.Fatalf("the closed issue must stay untouched: %+v", after)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	for _, c := range cs {
		if c.Role == "user" && strings.Contains(c.Text, "late reject") {
			t.Fatalf("no comment may be written to a closed issue: %+v", cs)
		}
	}
	if prop := openProposal(t, s, pr, j.Issue.ID); prop != nil {
		t.Fatalf("the undecidable proposal must be resolved: %+v", prop)
	}
}

// The issue endpoint serves the platform's current body for the live claim
// and nothing to a foreign claim.
func TestIssueEndpointIsClaimScoped(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(claim string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/exec/issue", nil)
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	f.issues[0].Body = "edited on the platform"
	if w := call(j.Claim); w.Code != 200 || !strings.Contains(w.Body.String(), "edited on the platform") {
		t.Fatalf("the live claim must read the current body: %d %s", w.Code, w.Body.String())
	}
	if w := call("bad"); w.Code != 409 {
		t.Fatal("a foreign claim could read the issue", w.Code)
	}
}

// A ready candidate may not be delivered while a body correction still
// awaits the original proposer's decision: the acceptance basis is
// unresolved. Rejecting the proposal settles the basis and the delivery
// proceeds against the current body.
func TestOpenProposalBlocksReadyFinishUntilDecided(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	propose(t, s, j.Claim, j.Digest, "work", "corrected body")
	if err := s.Finish(ctx, j.Claim, r); err == nil ||
		!strings.Contains(err.Error(), "待原提出人确认") {
		t.Fatalf("an open proposal must block the delivery: %v", err)
	}
	if f.pr.ID != "" || f.merges != 0 {
		t.Fatalf("nothing may publish: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Proposal == nil || d.Delivery != nil {
		t.Fatalf("the proposal must stay decidable and no delivery appear: %+v %v", d, err)
	}
	// The proposer rejects: the basis settles and the same candidate delivers.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: d.Proposal.ID}); err != nil {
		t.Fatal(err)
	}
	cs, _ := f.Comments(ctx, j.Issue.ID)
	r.FeedbackDigest = p.FeedbackDigest(p.Transcript(cs))
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 || f.closes != 1 {
		t.Fatalf("after the decision the delivery must proceed: %v %+v", err, f)
	}
}

// A paused approval cannot merge while a correction is undecided. The
// proposer's reject entry releases the hold without any body write, and the
// approved candidate lands against the unchanged body.
func TestOpenProposalBlocksLandUntilDecided(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatalf("manual delivery must wait for approval: %v", err)
	}
	injectProposal(t, s, pr, j.Issue.ID, j.Digest, "undecided correction", "")
	id := openProposalID(t, s, pr, j.Issue.ID)
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil ||
		!strings.Contains(err.Error(), "待原提出人确认") {
		t.Fatalf("an undecided correction must block the merge: %v", err)
	}
	if f.merges != 0 || f.edits != 0 {
		t.Fatalf("nothing may land or write: %+v", f)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reject_body", Digest: id}); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err != nil || f.merges != 1 || f.closes != 1 {
		t.Fatalf("after the decision the approval must land: %v %+v", err, f)
	}
}

// Any platform change at delivery — an acceptance checkbox tick, an
// appended evidence line, a prose edit — returns the round to the Lead with
// its exact facts. The review keeps the digest of the version it actually
// judged; the Server never rewrites it onto the newer version, nothing
// publishes over it, and the recorded plan is handed over superseded.
func TestVersionChangeAtFinishReturnsRoundWithHandoff(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	f.issues[0].Body = "goal\n- [ ] login works"
	j, r := ready(t, s)
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
		t.Fatal(err)
	}
	// The proposer ticks the delivered item on the platform mid-run.
	f.issues[0].Body = "goal\n- [x] login works"
	r.Spec = "plan v1"
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 || f.closes != 0 {
		t.Fatalf("nothing may publish over a changed version: %v %+v", err, f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery != nil || d.Detail == "" {
		t.Fatalf("the round must be returned to the Lead: %+v %v", d, err)
	}
	if d.Handoff == nil || d.Handoff.Head != r.Head || d.Handoff.Digest != j.Digest ||
		d.Handoff.Body != "goal\n- [ ] login works" || d.Handoff.Decision != "approve" {
		t.Fatalf("the handoff must keep the exact reviewed version: %+v", d.Handoff)
	}
	// The old approval is dead; the recorded plan travels superseded.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
		t.Fatal("no approval may survive the version change")
	}
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if next.Handoff == nil || next.Handoff.Digest != j.Digest || next.Handoff.Body != "goal\n- [ ] login works" {
		t.Fatalf("the next claim must read the previous round: %+v", next.Handoff)
	}
	if next.Spec != "plan v1" || next.SpecDigest != j.Digest || next.SpecDigest == next.Digest {
		t.Fatalf("the plan must travel superseded, never applicable: %+v", next)
	}
}

// The same rule between approval and merge: a changed version stops the
// landing, the approval never lands over a version the review did not
// judge, and the round's facts travel to the next claim.
func TestVersionChangeBeforeLandReturnsRound(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	f.issues[0].Body = "goal\n- [ ] export works"
	j, r := ready(t, s)
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body = "goal\n- [x] export works"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil || f.merges != 0 || f.closes != 0 {
		t.Fatalf("the approval must not land over a changed version: %v %+v", err, f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery != nil || d.Handoff == nil ||
		d.Handoff.Digest != j.Digest || d.Handoff.Body != "goal\n- [ ] export works" {
		t.Fatalf("the withdrawn round must be handed over: %+v %v", d, err)
	}
}

// A semantic platform change returns the round to the Lead with its facts
// preserved: the next claim reads the previous candidate, review, evidence
// and the exact issue version the round was judged against, and no approval
// survives the return.
func TestSemanticEditReturnsRoundWithHandoff(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	f.issues[0].Body = "goal\n- [ ] login works"
	j, r := ready(t, s)
	r.Summary = "delivered login"
	r.Evidence = "candidate e2e passed"
	f.issues[0].Body = "goal\n- [ ] login works with SSO"
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
		t.Fatalf("a semantic change must return the round: %v", err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
		t.Fatal("no approval may survive the return")
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery != nil || d.Detail == "" {
		t.Fatalf("the round must be visible as returned: %+v %v", d, err)
	}
	if d.Handoff == nil || d.Handoff.Head != r.Head || d.Handoff.Decision != "approve" ||
		d.Handoff.Evidence != r.Evidence || d.Handoff.Digest != j.Digest ||
		d.Handoff.Body != "goal\n- [ ] login works" {
		t.Fatalf("the returned round's facts must be preserved: %+v", d.Handoff)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if next.Handoff == nil || next.Handoff.Head != r.Head || next.Handoff.Body != "goal\n- [ ] login works" {
		t.Fatalf("the next claim must carry the previous round: %+v", next.Handoff)
	}
	if next.Spec != "" {
		t.Fatalf("no plan was recorded, none may be delivered: %+v", next)
	}
}

// A merge receipt lost while the proposer ticks an item on the platform:
// recovery reads the actual remote state, confirms the merge happened once,
// and refuses to close over the changed version — the change is reported
// honestly, and no recovery attempt ever issues a second merge.
func TestRecoveredMergeWithVersionChangeReportsHonestly(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	f.issues[0].Body = "goal\n- [ ] login works"
	j, r := ready(t, s)
	f.loseAck = true              // the merge lands but its receipt is lost
	f.failLookupOnceMerged = true // and the confirming lookup fails once
	if err := s.Finish(ctx, j.Claim, r); err == nil || !strings.Contains(err.Error(), "merge") {
		t.Fatalf("the unresolved merge must refuse: %v", err)
	}
	f.issues[0].Body = "goal\n- [x] login works"
	if _, err := s.Claim(ctx); err == nil || !strings.Contains(err.Error(), "issue changed after merge") {
		t.Fatalf("recovery must report the changed version: %v", err)
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("the confirmed merge must stand, unclosed over a changed version: %+v", f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Hold != "needs_input" || !strings.Contains(d.Detail, "issue changed after merge") {
		t.Fatalf("the change must be reported honestly: %+v %v", d, err)
	}
	// A recovery attempt re-checks the actual state without merging again.
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "resume"}); err == nil {
		t.Fatal("the changed version must keep refusing the closure")
	}
	if f.merges != 1 {
		t.Fatalf("recovery must never merge twice: %+v", f)
	}
}

// The delivered plan and the recorded plan must never diverge silently: a
// differing or dropped plan is refused with the recorded plan kept.
func TestFinishValidatesSpecAgainstRecord(t *testing.T) {
	t.Run("conflict", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
			t.Fatal(err)
		}
		r.Spec = "a different plan"
		if err := s.Finish(ctx, j.Claim, r); err == nil ||
			!strings.Contains(err.Error(), "does not match the plan recorded") {
			t.Fatalf("a diverging plan must be refused: %v", err)
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("nothing may publish: %+v", f)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Spec != "plan v1" || d.SpecDigest != j.Digest || d.Delivery != nil {
			t.Fatalf("the recorded plan stays authoritative: %+v", d)
		}
	})
	t.Run("dropped", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
			t.Fatal(err)
		}
		if err := s.Finish(ctx, j.Claim, r); err == nil ||
			!strings.Contains(err.Error(), "drops the plan recorded") {
			t.Fatalf("a dropped plan must be refused: %v", err)
		}
		if f.merges != 0 {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
	t.Run("superseded record replaced by delivered plan", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, _ := ready(t, s)
		if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
			t.Fatal(err)
		}
		s.now = func() time.Time { return time.Now().Add(time.Hour) }
		f.issues[0].Body = "revised acceptance"
		next, r := ready(t, s)
		if next.Spec != "plan v1" || next.SpecDigest == next.Digest {
			t.Fatalf("the takeover must see the old plan as superseded: %+v", next)
		}
		r.Spec = "plan v2"
		if err := s.Finish(ctx, next.Claim, r); err != nil || f.merges != 1 {
			t.Fatalf("the delivered plan must be adopted: %v", err)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Spec != "plan v2" || d.SpecDigest != next.Digest {
			t.Fatalf("the delivered plan must replace the superseded record: %+v", d)
		}
	})
}

// A delivered result carries the exact issue version its review judged. The
// Server verifies the pairing: a tampered body is refused as a forged
// pairing, and a round returned after a second change hands over the
// version it was actually judged against — never the claimed original.
func TestCarriedVersionIsVerifiedAndHandedOver(t *testing.T) {
	t.Run("forged pairing refused", func(t *testing.T) {
		s, f, _, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		r.IssueTitle, r.IssueBody = j.Issue.Title, "tampered acceptance"
		if err := s.Finish(ctx, j.Claim, r); err == nil ||
			!strings.Contains(err.Error(), "does not match the reviewed version digest") {
			t.Fatalf("a forged version pairing must be refused: %v", err)
		}
		if f.merges != 0 || f.pr.ID != "" {
			t.Fatalf("nothing may publish: %+v", f)
		}
	})
	t.Run("honest pairing delivers", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		r.IssueTitle, r.IssueBody = j.Issue.Title, j.Issue.Body
		if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 {
			t.Fatalf("an honest pairing must deliver: %v", err)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Delivery == nil || d.Delivery.IssueBody != j.Issue.Body {
			t.Fatalf("the delivery must snapshot the reviewed version: %+v", d.Delivery)
		}
	})
	t.Run("handoff carries the adopted version", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		// The team adopted a mid-run edit and reviewed against it; another
		// edit lands before Finish. The handoff must keep the adopted,
		// reviewed version — not the claimed original.
		adopted := p.Issue{ID: j.Issue.ID, Title: j.Issue.Title, Body: "adopted acceptance"}
		r.IssueTitle, r.IssueBody = adopted.Title, adopted.Body
		r.Review.Digest = p.Digest(adopted)
		f.issues[0].Body = "second edit before finish"
		if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
			t.Fatalf("the second change must return the round: %v", err)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Handoff == nil || d.Handoff.Digest != p.Digest(adopted) || d.Handoff.Body != "adopted acceptance" {
			t.Fatalf("the handoff must carry the reviewed version: %+v", d.Handoff)
		}
	})
}

// A correction the proposer can no longer decide — bound to a body the
// platform no longer holds, or bound to none — cannot block a delivery: the
// basis moved on. A proposal still bound to the current body keeps blocking.
func TestStaleProposalReleasesDelivery(t *testing.T) {
	t.Run("expired proposal at finish", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		injectProposal(t, s, pr, j.Issue.ID, "digest-of-an-older-body", "stale correction", "")
		if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 || f.closes != 1 {
			t.Fatalf("an expired proposal must release the delivery: %v %+v", err, f)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Proposal != nil {
			t.Fatalf("the expired proposal must not survive the delivery: %+v", d)
		}
	})
	t.Run("unbound proposal at finish", func(t *testing.T) {
		s, f, pr, _ := setup(t, false)
		ctx := t.Context()
		j, r := ready(t, s)
		injectProposal(t, s, pr, j.Issue.ID, "", "unbound leftover", "")
		if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 {
			t.Fatalf("an unbound proposal must release the delivery: %v %+v", err, f)
		}
	})
	t.Run("expired proposal at land", func(t *testing.T) {
		s, f, pr, _ := setup(t, true)
		ctx := t.Context()
		j, r := ready(t, s)
		if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 0 {
			t.Fatalf("manual delivery must wait for approval: %v", err)
		}
		injectProposal(t, s, pr, j.Issue.ID, "digest-of-an-older-body", "stale correction", "")
		id := openProposalID(t, s, pr, j.Issue.ID)
		if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err != nil || f.merges != 1 || f.closes != 1 {
			t.Fatalf("the expired proposal must release the merge: %v %+v", err, f)
		}
		d, _ := readDecision(ctx, pr, j.Issue.ID)
		if d.Proposal != nil && d.Proposal.ID == id {
			t.Fatalf("the expired proposal must be resolved: %+v", d)
		}
	})
}

// Spec comparison normalizes surrounding whitespace on both sides, so a
// delivery carrying the recorded plan with different padding matches the
// record exactly and stores it trimmed.
func TestFinishComparesSpecTrimmed(t *testing.T) {
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	j, r := ready(t, s)
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
		t.Fatal(err)
	}
	r.Spec = "  plan v1  "
	if err := s.Finish(ctx, j.Claim, r); err != nil || f.merges != 1 {
		t.Fatalf("an identically trimmed plan must deliver: %v", err)
	}
	d, _ := readDecision(ctx, pr, j.Issue.ID)
	if d.Spec != "plan v1" || d.Delivery.Spec != "plan v1" {
		t.Fatalf("the plan must be stored trimmed: %+v", d)
	}
}

// The spec endpoint binds a delivered plan to the issue version named in
// the query: the live claim records it against the platform's current
// version, a stale digest is refused, and a foreign claim cannot write.
func TestSpecEndpointVerifiesVersion(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(claim, query, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/exec/spec"+query, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer private")
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if w := call(j.Claim, "?digest="+j.Digest, `"plan v1"`); w.Code != 200 {
		t.Fatalf("the live version must record: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Spec != "plan v1" || d.SpecDigest != j.Digest {
		t.Fatalf("the plan must bind to the presented version: %+v %v", d, err)
	}
	if w := call(j.Claim, "?digest=stale", `"plan v2"`); w.Code != 422 {
		t.Fatalf("a stale digest must be refused: %d %s", w.Code, w.Body.String())
	}
	if w := call("bad", "?digest="+j.Digest, `"x"`); w.Code != 409 {
		t.Fatal("a foreign claim cannot record a plan", w.Code)
	}
}
