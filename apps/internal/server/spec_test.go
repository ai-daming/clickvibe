package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A recorded plan belongs to the issue, not to the process: after the claim
// ends, the next claim hands the same plan to the next Lead and Reviewer,
// bound to the issue version it was recorded against.
func TestClaimCarriesRecordedSpec(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if j.Spec != "" || j.SpecDigest != "" {
		t.Fatalf("a fresh claim carries no plan: %+v", j)
	}
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Spec != "plan v1" || d.SpecDigest != j.Digest {
		t.Fatal(d, err)
	}
	// A plan is accepted only for the version the platform currently holds:
	// a missing or unknown digest never binds, so a new-version plan cannot
	// masquerade as an old one and an old plan cannot continue under a new
	// acceptance basis.
	if err := s.recordSpec(ctx, j.Claim, "", "plan v1"); err == nil || !strings.Contains(err.Error(), "actually saw") {
		t.Fatalf("an unbound plan must be refused: %v", err)
	}
	if err := s.recordSpec(ctx, j.Claim, "digest-unknown", "plan v1"); err == nil || !strings.Contains(err.Error(), "different version") {
		t.Fatalf("a plan for a foreign version must be refused: %v", err)
	}
	rev := d.revision
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
		t.Fatal(err)
	}
	if d2, _ := readDecision(ctx, pr, j.Issue.ID); d2.revision != rev {
		t.Fatal("an identical plan rewrote the decision")
	}
	if err := s.recordSpec(ctx, "foreign-claim", j.Digest, "x"); err == nil {
		t.Fatal("accepted a spec outside the active claim")
	}
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "   "); err == nil {
		t.Fatal("accepted an empty spec")
	}
	// The claim expires (a stopped team or lost runner): the recorded plan
	// survives in the decision and the next takeover reads it.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if next.Spec != "plan v1" || next.SpecDigest != next.Digest {
		t.Fatalf("claim lost the applicable plan: %+v", next)
	}
}

// After a platform edit of the body, the recorded plan is handed over with
// the digest it was recorded against, so the taking-over Team can tell that
// it predates the current requirements.
func TestIssueEditSupersedesRecordedSpec(t *testing.T) {
	s, f, _, _ := setup(t, false)
	ctx := t.Context()
	j, err := s.Claim(ctx)
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	if err := s.recordSpec(ctx, j.Claim, j.Digest, "plan v1"); err != nil {
		t.Fatal(err)
	}
	oldDigest := j.Digest
	// The claim expires; the platform edit happens before the next takeover.
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	f.issues[0].Body = "revised acceptance"
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	// The moved body refuses the old binding: the taking-over Lead can only
	// record a plan against the version it actually sees.
	if err := s.recordSpec(ctx, next.Claim, oldDigest, "late plan"); err == nil ||
		!strings.Contains(err.Error(), "different version") {
		t.Fatalf("the stale digest must not bind after the edit: %v", err)
	}
	if err := s.recordSpec(ctx, next.Claim, next.Digest, "plan v2"); err != nil {
		t.Fatal(err)
	}
	d, _ := readDecision(ctx, s.projects[next.Project.Name], next.Issue.ID)
	if d.Spec != "plan v2" || d.SpecDigest != next.Digest {
		t.Fatalf("only the plan for the current version may bind: %+v", d)
	}
	if next.Spec != "plan v1" {
		t.Fatalf("the superseded plan must still be handed over as context: %+v", next)
	}
	if next.SpecDigest != oldDigest || next.Digest == oldDigest {
		t.Fatalf("the plan must be detectably stale: %+v", next)
	}
}

// A submitted result re-binds the decision's plan to the delivered issue
// version, so the delivered spec and the stored spec never diverge.
func TestFinishBindsSubmittedSpec(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	j, r := ready(t, s)
	r.Spec = "final plan"
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Spec != "final plan" || d.SpecDigest != j.Digest {
		t.Fatal(d, err)
	}
	if d.Delivery == nil || d.Delivery.Spec != "final plan" {
		t.Fatalf("delivery must carry the submitted spec: %+v", d.Delivery)
	}
}

// An edit between approval and merge withdraws the delivery. The plan stays
// recorded but marked with the old digest, and the next takeover can tell it
// no longer matches the current acceptance criteria.
func TestIssueEditBeforeMergeRetiresSpecBinding(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	r.Spec = "plan v1"
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	f.issues[0].Body = "changed acceptance"
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "approve", Head: r.Head}); err == nil {
		t.Fatal("approval survived an acceptance change")
	}
	if f.merges != 0 || f.closes != 0 {
		t.Fatal(f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery != nil || d.Detail == "" {
		t.Fatalf("the withdrawn delivery must be visible to the next Lead: %+v %v", d, err)
	}
	if d.Spec != "plan v1" || d.SpecDigest != j.Digest {
		t.Fatalf("the plan must stay recorded with its original digest: %+v", d)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if next.Spec != "plan v1" || next.SpecDigest == next.Digest {
		t.Fatalf("takeover must see the plan as superseded: %+v", next)
	}
}

// A requester correction arriving as a reply while the candidate waits for
// approval withdraws the delivery without touching the issue body: the next
// takeover keeps the plan applicable and reads the correction from the
// comment thread.
func TestRequesterCorrectionKeepsSpecApplicable(t *testing.T) {
	s, f, pr, _ := setup(t, true)
	ctx := t.Context()
	j, r := ready(t, s)
	r.Spec = "plan v1"
	if err := s.Finish(ctx, j.Claim, r); err != nil {
		t.Fatal(err)
	}
	if err := s.Act(ctx, p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", Text: "actually use the dark variant"}); err != nil {
		t.Fatal(err)
	}
	if f.merges != 0 {
		t.Fatal(f)
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || d.Delivery != nil || d.Spec != "plan v1" || d.SpecDigest != j.Digest {
		t.Fatalf("the correction must withdraw only the delivery: %+v %v", d, err)
	}
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal(err, next)
	}
	if next.Spec != "plan v1" || next.SpecDigest != next.Digest {
		t.Fatalf("a comment correction must not supersede the plan: %+v", next)
	}
	_, cs, err := s.Discussion(ctx, pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range cs {
		if c.Role == "user" && strings.Contains(c.Text, "dark variant") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the next Lead must read the correction from the thread: %v", cs)
	}
}

func TestSpecEndpointIsClaimScoped(t *testing.T) {
	s, _, pr, _ := setup(t, false)
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(query, body, token, claim string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/exec/spec"+query, strings.NewReader(body))
		if token == "admin" {
			r.SetBasicAuth("admin", "pass")
		} else {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" {
		t.Fatal(err, j)
	}
	// A plan without a version binding is never accepted: it could not be
	// told apart from a plan recorded for a moved body.
	if w := call("", `"plan via http"`, "private", j.Claim); w.Code != 422 {
		t.Fatal("an unbound plan must be refused", w.Code, w.Body.String())
	}
	if w := call("?digest="+j.Digest, `"plan via http"`, "private", j.Claim); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil || d.Spec != "plan via http" || d.SpecDigest != j.Digest {
		t.Fatal(d, err)
	}
	if w := call("?digest="+j.Digest, `"x"`, "private", "bad"); w.Code != 409 {
		t.Fatal("invalid claim could record a spec", w.Code)
	}
	if w := call("?digest="+j.Digest, `"x"`, "admin", j.Claim); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("?digest="+j.Digest, `"  "`, "private", j.Claim); w.Code != 422 {
		t.Fatal("an empty plan must be refused", w.Code)
	}
}
