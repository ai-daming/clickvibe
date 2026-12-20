package team

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// promptOf reads one fake model session's saved stdin payload: line n of
// member <name>'s transcript, the way the fake scripts consumed them.
func promptOf(t *testing.T, bin, name string, n int) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(bin, name+".lines.in-"+fmt.Sprint(n)+".md"))
	if err != nil {
		t.Fatalf("read prompt %s session %d: %v", name, n, err)
	}
	return string(b)
}

// TestMultiReviewerBlockerGatesDeliveryConsultDoesNot: the Lead organizes
// one review with two named reviewers in parallel — a formal security
// specialist and an advisory consult — while the delivery reviewer is the
// default. The roster is recorded as one atomic invitation event before any
// session starts, and both reviewers judge the same frozen snapshot without
// seeing each other's conclusions: their first sessions really overlap, each
// waits for the other to arrive in its own workspace, compares the two
// working directories and only then continues, failing the run explicitly on
// a bounded timeout. Every reviewer keeps its own member ID and independent
// session. The specialist's blocker blocks the delivery and the consult's
// advisory opinion never gates; a delivery approval alone still cannot
// deliver — the invited formal scope must carry its own specialist approval
// — and the specialist-only re-review records its pass but runs no delivery:
// a roster with no complete-candidate reviewer returns to the Lead with the
// missing item named, and only the Lead's fresh complete delivery approval
// publishes. Nothing publishes before that re-confirmation.
func TestMultiReviewerBlockerGatesDeliveryConsultDoesNot(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "multi-digest-1"
	j.Branch = "clickvibe/multi-review"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","specialist":"secdef","scope":"security of the new endpoint"},{"id":"peer","kind":"consult","specialist":"peerdef","scope":"general design advice"}],"summary":"organize the reviews"}}`,
		`{"name":"cv_review","arguments":{"summary":"delivery review"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec2","kind":"specialist","specialist":"secdef","scope":"security of the new endpoint"}],"summary":"independent specialist pass"}}`,
		`{"name":"cv_review","arguments":{"summary":"re-confirm the complete delivery"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	// The specialist script branches on its own counter: session one blocks
	// with the tracked finding, session two — the re-invited independent
	// specialist — passes. The consult answers an advisory changes with no
	// findings, so the recording order of the two parallel sessions cannot
	// change which tracked finding exists. The first sessions of both
	// reviewers prove real parallelism instead of trusting goroutine
	// counts: each writes its working directory, raises its own ready file
	// under its own fixture bin, waits — bounded, with an explicit failure
	// — for the other's ready file, refuses a shared workspace and only
	// then continues.
	secScript := fmt.Sprintf(`#!/bin/sh
sd=%q
pd=%q
n=$(cat "$sd.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$sd.n"
test -f f.txt || exit 15
cat > "$sd.in-$n.md"
if [ "$n" = 1 ]; then
  pwd > "$sd.pwd"
  : > "$sd.ready"
  i=0
  while [ ! -f "$pd.ready" ] && [ $i -lt 240 ]; do sleep 0.05; i=$((i+1)); done
  [ -f "$pd.ready" ] || { echo "peer reviewer session never arrived" >&2; exit 31; }
  if [ "$(cat "$sd.pwd")" = "$(cat "$pd.pwd")" ]; then echo "the two reviewers share one workspace" >&2; exit 32; fi
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_changes","arguments":{"summary":"the endpoint trusts input","findings":[{"severity":"blocker","title":"unvalidated input reaches the handler"}]}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
else
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"the endpoint validates input now"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo done
`, filepath.Join(bin, "sec.lines"), filepath.Join(bin, "peer.lines"))
	if err := os.WriteFile(filepath.Join(bin, "sec"), []byte(secScript), 0o755); err != nil {
		t.Fatal(err)
	}
	sec := []string{filepath.Join(bin, "sec")}
	peerScript := fmt.Sprintf(`#!/bin/sh
sd=%q
pd=%q
n=$(cat "$sd.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$sd.n"
test -f f.txt || exit 15
cat > "$sd.in-$n.md"
pwd > "$sd.pwd"
: > "$sd.ready"
i=0
while [ ! -f "$pd.ready" ] && [ $i -lt 240 ]; do sleep 0.05; i=$((i+1)); done
[ -f "$pd.ready" ] || { echo "specialist reviewer session never arrived" >&2; exit 31; }
if [ "$(cat "$sd.pwd")" = "$(cat "$pd.pwd")" ]; then echo "the two reviewers share one workspace" >&2; exit 32; fi
curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_changes","arguments":{"summary":"advisory: the naming could be clearer, no functional concern"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
echo done
`, filepath.Join(bin, "peer.lines"), filepath.Join(bin, "sec.lines"))
	if err := os.WriteFile(filepath.Join(bin, "peer"), []byte(peerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	peer := []string{filepath.Join(bin, "peer")}
	// The default delivery reviewer: the first session approves while
	// resolving the specialist's blocker, the second approves with nothing
	// left open after the independent specialist pass, and the third is the
	// fresh complete delivery approval that finally publishes.
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","severity":"blocker","title":"unvalidated input reaches the handler","status":"resolved","basis":"validation added and re-run"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"still ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"delivery confirmed"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	// Each invited reviewer runs with its own frozen specialist definition
	// and model command, so two reviewers in parallel never share a session
	// or a judgment.
	models := p.Models{
		Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "secdef", Name: "Security review", Description: "security specialist", Model: sec},
			{ID: "peerdef", Name: "Peer consult", Description: "design peer", Model: peer},
		},
	}
	r := runOK(t, t.Context(), j, models, dir, sink)
	rec := rounds(sink)
	if len(rec) != 7 {
		t.Fatalf("one atomic invitation per roster, one conclusion per reviewer, the blocked delivery review, the re-invitation, the specialist pass and the re-confirmed delivery approval: %+v", rec)
	}
	// The whole roster is one atomic invitation event recorded before any
	// session starts: no record-level member, kind, scope or reviewer —
	// every reviewer's frozen identity, kind and scope lives in its own
	// assignment, and the event binds the candidate, baseline and issue
	// version it opens review for.
	inv := rec[0]
	if inv.Decision != p.DecisionInvite || inv.Kind != "" || inv.Member != "" || inv.Reviewer != "" || inv.Guidance != "" || inv.Scope != "" || inv.Assigned != "" || inv.Invite != 0 || len(inv.Findings) != 0 {
		t.Fatalf("the invitation states no judgment and carries no record-level identity: %+v", inv)
	}
	if len(inv.Assignments) != 2 {
		t.Fatalf("the invitation freezes the whole roster: %+v", inv)
	}
	secA, peerA := inv.Assignments[0], inv.Assignments[1]
	if secA.Member != "sec" || secA.Kind != "specialist" || secA.Scope != "security of the new endpoint" || secA.Reviewer != "secdef" || secA.Guidance == "" {
		t.Fatalf("the specialist assignment binds identity, kind and formal scope: %+v", secA)
	}
	if peerA.Member != "peer" || peerA.Kind != "consult" || peerA.Scope != "general design advice" || peerA.Reviewer != "peerdef" || peerA.Guidance == "" {
		t.Fatalf("the consult assignment binds its own identity: %+v", peerA)
	}
	if inv.Head == "" || inv.Base != j.Base || inv.Digest != j.Digest {
		t.Fatalf("the invitation binds the exact candidate, baseline and issue version: %+v", inv)
	}
	// The two invited conclusions land in recording order; both answer the
	// same invitation round under their own assignment.
	var secRec, peerRec *p.Review
	for i := 1; i <= 2; i++ {
		switch rec[i].Member {
		case "sec":
			secRec = &rec[i]
		case "peer":
			peerRec = &rec[i]
		}
	}
	if secRec == nil || peerRec == nil || secRec.Invite != 1 || peerRec.Invite != 1 || secRec.Round == peerRec.Round {
		t.Fatalf("both invited conclusions answer invitation round 1, one verdict each: %+v", rec[1:3])
	}
	if secRec.Kind != "specialist" || secRec.Assigned != secA.Scope || secRec.Reviewer != secA.Reviewer || secRec.Guidance != secA.Guidance || secRec.Head != inv.Head || secRec.Base != inv.Base || secRec.Digest != inv.Digest {
		t.Fatalf("the specialist conclusion is bound to its assignment and the invited candidate: %+v", *secRec)
	}
	if secRec.Decision != "changes" || len(secRec.Findings) != 1 || secRec.Findings[0].ID != "F1" || secRec.Findings[0].Severity != "blocker" {
		t.Fatalf("the specialist records the tracked blocker: %+v", *secRec)
	}
	if peerRec.Kind != "consult" || peerRec.Decision != "changes" || len(peerRec.Findings) != 0 {
		t.Fatalf("the consult conclusion stays advisory: %+v", *peerRec)
	}
	// The first delivery approval resolved the specialist's blocker but
	// could not deliver: the invited formal scope had no specialist approval.
	blocked := false
	for _, ev := range sink.events {
		if ev.Kind == "note" && strings.Contains(ev.Text, "still awaits a specialist approval of the candidate being delivered") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatal("the delivery is blocked until the invited scope carries its own specialist approval", sink.kinds())
	}
	// The delivery review recorded the fourth round under its own identity.
	if rec[3].Kind != "" || rec[3].Member != "review" || rec[3].Round != 4 || rec[3].Invite != 0 {
		t.Fatalf("the delivery review records the fourth round: %+v", rec[3])
	}
	// The re-invited independent specialist passes the same scope; its
	// conclusion satisfies the requirement the latest invitation recorded.
	if rec[4].Decision != p.DecisionInvite || len(rec[4].Assignments) != 1 || rec[4].Assignments[0].Member != "sec2" || rec[4].Assignments[0].Kind != "specialist" || rec[4].Assignments[0].Scope != secA.Scope || rec[4].Round != 5 {
		t.Fatalf("the re-invitation is recorded as its own atomic event: %+v", rec[4])
	}
	if rec[5].Kind != "specialist" || rec[5].Member != "sec2" || rec[5].Round != 6 || rec[5].Invite != 5 || rec[5].Assigned != secA.Scope || rec[5].Decision != "approve" {
		t.Fatalf("the independent specialist pass records its own approval: %+v", rec[5])
	}
	// The specialist-only roster ran no delivery: the lead is told the
	// complete-candidate reviewer is missing, and the missing-reviewer note
	// lands before the run's only publish — nothing published over the
	// specialist pass, the run returned for a fresh delivery review.
	if !sink.hasEvent("note", "no complete-candidate reviewer") {
		t.Fatal("a roster without a complete-candidate reviewer must return to the lead with the missing item named", sink.kinds())
	}
	noteAt, pubAt := -1, -1
	sink.mu.Lock()
	for i, ev := range sink.events {
		switch {
		case ev.Kind == "note" && strings.Contains(ev.Text, "no complete-candidate reviewer"):
			noteAt = i
		case ev.Kind == "publish":
			pubAt = i
		}
	}
	sink.mu.Unlock()
	if noteAt == -1 || pubAt == -1 || noteAt > pubAt {
		t.Fatalf("nothing may publish before the complete delivery approval is re-confirmed: note %d, publish %d", noteAt, pubAt)
	}
	// The re-confirmed delivery approval records the seventh round under
	// its own identity and is the round that publishes.
	if rec[6].Kind != "" || rec[6].Member != "review" || rec[6].Round != 7 || rec[6].Invite != 0 || rec[6].Decision != "approve" {
		t.Fatalf("the re-confirmed delivery review records the seventh round: %+v", rec[6])
	}
	// The delivery publishes despite the consult advisory still recorded:
	// consult conclusions never gate, and the history now satisfies every
	// invited formal scope.
	if r.Status != "ready" || r.Head == "" {
		t.Fatalf("the resolved delivery review publishes: %+v %v", r, sink.kinds())
	}
	if n := len(publishes(&sink.memSink)); n != 1 {
		t.Fatalf("exactly one publish: %d", n)
	}
	if r.Review.Round != 7 || r.Review.Member != "review" {
		t.Fatalf("the published result carries the re-confirmed approving round: %+v", r.Review)
	}
	// Both invited reviewers actually ran their own sessions in parallel.
	if n := modelTurns(&sink.memSink, "sec"); n != 1 {
		t.Fatalf("the specialist ran one session: %d", n)
	}
	if n := modelTurns(&sink.memSink, "peer"); n != 1 {
		t.Fatalf("the consult ran one session: %d", n)
	}
	if n := modelTurns(&sink.memSink, "sec2"); n != 1 {
		t.Fatalf("the re-invited specialist ran one session: %d", n)
	}
	// The kind brief reached each reviewer's prompt.
	sp := promptOf(t, bin, "sec", 1)
	if !strings.Contains(sp, "正式专项审查") || !strings.Contains(sp, "security of the new endpoint") {
		t.Fatal("the specialist prompt carries the formal scope brief")
	}
	cp := promptOf(t, bin, "peer", 1)
	if !strings.Contains(cp, "咨询") || !strings.Contains(cp, "不作为交付门禁") {
		t.Fatal("the consult prompt carries the advisory brief")
	}
	// The reviewers of one batch do not see each other's conclusions: the
	// specialist's prompt never shows the consult's summary and vice versa.
	if strings.Contains(sp, "naming could be clearer") || strings.Contains(cp, "the endpoint trusts input") {
		t.Fatal("same-batch reviewers judge without reading each other's conclusions")
	}
}

// TestMultiReviewerVetoHasNoOrderBias: two delivery reviewers are invited as
// one unit. One approves with the tracked finding resolved, the other
// returns changes with the finding still open. The sessions record in
// either order, and the verdict must not depend on it: a member's changes
// vetoes the other's approval, the same-unit disagreement keeps the finding
// open, and nothing publishes.
func TestMultiReviewerVetoHasNoOrderBias(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "veto-digest-1"
	j.Branch = "clickvibe/veto-unit"
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "first formal look", Reviewer: "builtin", Guidance: "g",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "handler races on close"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1"},{"id":"r2","specialist":"strict"}],"summary":"two independent delivery reviewers"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	r1 := fakeModelIn(t, bin, "r1", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","severity":"blocker","title":"handler races on close","status":"resolved","basis":"lock added"}]}}`,
	})
	r2 := fakeModelIn(t, bin, "r2", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"still races on close","findings":[{"id":"F1","severity":"blocker","title":"handler races on close","status":"open"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: r1, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "strict", Name: "Strict pass", Model: r2}}}, dir, sink)
	rec := rounds(sink)
	if len(rec) != 3 {
		t.Fatalf("one atomic invitation and two conclusions: %+v", rec)
	}
	inv := rec[0]
	if inv.Decision != p.DecisionInvite || len(inv.Assignments) != 2 {
		t.Fatalf("the invitation binds the delivery unit: %+v", inv)
	}
	for _, a := range inv.Assignments {
		if a.Kind != "" || a.Scope != "" {
			t.Fatalf("delivery reviewers carry no kind and no specialist scope: %+v", inv.Assignments)
		}
	}
	// Both conclusions answer the same invitation; whichever recorded first,
	// the unit's verdict is the same.
	for i := 1; i <= 2; i++ {
		if rec[i].Invite != inv.Round || (rec[i].Member != "r1" && rec[i].Member != "r2") {
			t.Fatalf("both delivery conclusions answer their invitation: %+v", rec[i])
		}
	}
	if len(publishes(&sink.memSink)) != 0 {
		t.Fatal("a same-unit veto blocks the delivery")
	}
	if !sink.hasEvent("note", "not offset by other reviewers' approvals") {
		t.Fatal("the veto is named to the lead regardless of recording order", sink.kinds())
	}
	if !sink.hasEvent("note", "unresolved findings F1") {
		t.Fatal("the same-unit disagreement keeps the finding open", sink.kinds())
	}
}

// TestDesignObjectReviewWithoutCommits: a design review needs no commit. The
// Lead publishes the design through the shared artifact archive and requests
// a review of that object with a named specialist; the program records one
// atomic invitation event — the formal scope that survives any rename or
// replacement — binds the object's locked content digest in the invitation
// and the conclusion, the conclusion never names a candidate, nothing
// publishes, and the specialist conclusion lands in the history the next
// claim inherits.
func TestDesignObjectReviewWithoutCommits(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/design-review"
	j.Digest = "design-digest-1"
	j.ArtifactDir = t.TempDir()
	lead := fakeModelIn(t, bin, "lead", fmt.Sprintf(`printf '%%s\n' %q > "$CV_ARTIFACT_DIR/design.md"`, "the design: one queue, at-least-once delivery"), []string{
		`{"name":"cv_review","arguments":{"integrate":[],"object":"design.md","reviewers":[{"id":"arch","kind":"specialist","scope":"architecture"}],"summary":"review the design before any code"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"design reviewed, waiting for approval to build"}}`,
	})
	arch := fakeModelIn(t, bin, "arch", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"the design holds","object":"design.md"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Reviewer: arch, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" || r.Head != "" {
		t.Fatalf("an object review never publishes a candidate: %+v", r)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("the design: one queue, at-least-once delivery\n")))
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("the design review records its atomic invitation and one conclusion: %+v", rec)
	}
	inv := rec[0]
	if inv.Decision != p.DecisionInvite || inv.Object != "design.md" || inv.ObjectDigest != digest || inv.Head != "" || inv.Base != j.Base || inv.Digest != j.Digest || len(inv.Findings) != 0 {
		t.Fatalf("the invitation registers the formal scope on the locked archived content, no candidate: %+v", inv)
	}
	if len(inv.Assignments) != 1 {
		t.Fatalf("the invitation freezes the roster: %+v", inv)
	}
	a := inv.Assignments[0]
	if a.Member != "arch" || a.Kind != "specialist" || a.Scope != "architecture" || a.Reviewer != "builtin" || a.Guidance == "" {
		t.Fatalf("the specialist assignment binds identity, kind and scope: %+v", a)
	}
	rec1 := rec[1]
	if rec1.Kind != "specialist" || rec1.Member != "arch" || rec1.Invite != inv.Round || rec1.Assigned != a.Scope || rec1.Object != "design.md" || rec1.ObjectDigest != digest {
		t.Fatalf("the record binds the kind, the member, its invitation and the archived content: %+v", rec1)
	}
	if rec1.Reviewer != a.Reviewer || rec1.Guidance != a.Guidance {
		t.Fatalf("the conclusion runs the definition its assignment bound: %+v", rec1)
	}
	if rec1.Head != "" {
		t.Fatalf("a no-commit design review binds no candidate: %+v", rec1)
	}
	if rec1.Digest != j.Digest {
		t.Fatalf("the record still binds the issue version it judged: %+v", rec1)
	}
	// The reviewer worked in its own workspace, read the shared object
	// through cv_team as the brief says, and ran one session.
	if n := modelTurns(&sink.memSink, "arch"); n != 1 {
		t.Fatalf("the specialist ran one session: %d", n)
	}
	in := promptOf(t, bin, "arch", 1)
	if !strings.Contains(in, "Review object: design.md") || !strings.Contains(in, "cv_team") {
		t.Fatal("the brief tells the reviewer how to reach the bound material")
	}
	// The lead is told a partial pass never publishes.
	if !sink.hasEvent("note", "partial pass") {
		t.Fatal("the lead must see that an object pass never publishes", sink.kinds())
	}
}

// TestDesignObjectReviewHoldsReviewerToTheObject: in an object review every
// formal decision must name the bound object, so no session can slip a
// full-candidate approval out of a design review.
func TestDesignObjectReviewHoldsReviewerToTheObject(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/object-bound"
	j.ArtifactDir = t.TempDir()
	lead := fakeModelIn(t, bin, "lead", `printf '%%s' "the design" > "$CV_ARTIFACT_DIR/design.md"`, []string{
		`{"name":"cv_review","arguments":{"integrate":[],"object":"design.md","summary":"review the design"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	review := fakeModelIn(t, bin, "review", "", []string{
		`{"name":"cv_approve","arguments":{"summary":"approving the wrong thing"}}`,
		`{"name":"cv_approve","arguments":{"summary":"the design holds","object":"design.md"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if !sink.hasEvent("tool_error", "bound to object") {
		t.Fatal("an approval without the object is refused at the tool boundary", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Object != "design.md" {
		t.Fatalf("only the object-bound approval records: %+v", rec)
	}
}

// TestSpecialistSessionFailureNamesTheReviewer: a reviewer session that
// dies before any conclusion fails the run with a diagnosis naming the
// member — the required specialist review cannot silently go missing, and
// nothing publishes. The atomic invitation event stays recorded, so the
// next claim inherits the open formal scope and must satisfy it or
// re-invite the review.
func TestSpecialistSessionFailureNamesTheReviewer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "specialist-gone-digest-1"
	j.Branch = "clickvibe/specialist-gone"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","scope":"security"}],"summary":"review it"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sec := fakeModelIn(t, bin, "sec", `exit 9`, nil)
	sink := &recSink{memSink: memSink{repo: repo}}
	_, err := Run(context.Background(), j, p.Models{Lead: lead, Worker: worker, Reviewer: sec, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "reviewer sec") {
		t.Fatalf("the failed specialist session ends the run with its member named: %v", err)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Decision != p.DecisionInvite || len(rec[0].Findings) != 0 {
		t.Fatalf("only the atomic invitation event stays recorded: %+v", rec)
	}
	if a := rec[0].Assignments; len(a) != 1 || a[0].Member != "sec" || a[0].Kind != "specialist" || a[0].Scope != "security" || a[0].Reviewer != "builtin" || a[0].Guidance == "" {
		t.Fatalf("the invitation freezes the invited specialist: %+v", rec[0].Assignments)
	}
	if len(publishes(&sink.memSink)) != 0 {
		t.Fatal("nothing publishes without the specialist conclusion")
	}
}

// TestReviewRosterValidationRejects: reserved or duplicate reviewer member
// IDs, unknown kinds, a specialist without its formal scope and an unknown
// specialist definition are all diagnosed — and one invalid entry rejects
// the whole roster, so no review ever runs on a filtered remainder; when
// nothing is invited, no session starts and the lead keeps control.
func TestReviewRosterValidationRejects(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "roster-invalid-digest-1"
	j.Branch = "clickvibe/roster-invalid"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"lead"},{"id":"team"},{"id":"sec","kind":"vote"},{"id":"noscope","kind":"specialist"},{"id":"peer","specialist":"nosuch"},{"id":"dup"},{"id":"dup"}],"summary":"bad roster"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sec := fakeModelIn(t, bin, "sec", `exit 9`, nil)
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: sec, TimeoutSeconds: 30}, dir, sink)
	for _, want := range []string{
		`rejected reviewer id "lead": reserved or unsafe`,
		`rejected reviewer id "team": reserved or unsafe`,
		`rejected reviewer id "sec": kind "vote" is not specialist or consult`,
		`rejected reviewer id "noscope": a specialist review names the formal scope the delivery must satisfy`,
		`rejected reviewer id "peer": unknown specialist "nosuch"`,
		`rejected reviewer id "dup": duplicate within the review roster`,
		"the whole roster is rejected",
	} {
		if !sink.hasEvent("note", want) {
			t.Fatal("the lead must see the roster rejection:", want, sink.kinds())
		}
	}
	if n := modelTurns(&sink.memSink, "sec"); n != 0 {
		t.Fatalf("no rejected reviewer starts a session: %d", n)
	}
	if len(rounds(sink)) != 0 || len(publishes(&sink.memSink)) != 0 {
		t.Fatal("an invalid roster records nothing and publishes nothing")
	}
}

// TestReviewRosterIdentityFrozen: a worker's id — running or stopped — can
// never be invited to review its own work, a reviewer id can never be
// re-assigned into the worker role, and an invited identity keeps its frozen
// expertise across re-invitations. The organizational kind is the Lead's
// free choice per review: the same specialist reviewer is re-invited as a
// consult, and the earlier formal scope and its blocker stay in force — the
// approval must still answer the open blocker and the delivery still awaits
// the invited specialist approval, while an expertise swap under the same
// id needs a fresh id.
func TestReviewRosterIdentityFrozen(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "identity-digest-1"
	j.Branch = "clickvibe/identity-frozen"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"w","kind":"consult"}],"summary":"the author cannot review its own work"}}`,
		`{"name":"cv_stop","arguments":{"to":"w","summary":"withdraw the worker"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"w"}],"summary":"a stopped worker id is still occupied"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","scope":"security"}],"summary":"formal security pass"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"sec","task":"try to turn the reviewer into a worker"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"consult"}],"summary":"the Lead re-arranges the same reviewer as a consult"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev2","specialist":"revdef"}],"summary":"delivery review"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","specialist":"secdef","scope":"security"}],"summary":"expertise swap under the same id"}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","scope":"security"}],"summary":"re-invite the same specialist for the follow-up"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sec := fakeModelIn(t, bin, "sec", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"input not validated","findings":[{"severity":"blocker","title":"unvalidated input"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"advisory look: fine"}}`,
		`{"name":"cv_approve","arguments":{"summary":"fixed and verified"}}`,
	})
	rev2 := fakeModelIn(t, bin, "rev2", `test -f f.txt || exit 15`, []string{
		// The first approval ignores the tracked blocker: it is refused at
		// the tool boundary — the consult re-arrangement retired neither the
		// old specialist scope nor its blocker.
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","severity":"blocker","title":"unvalidated input","status":"resolved","basis":"validation added"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: sec, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "secdef", Name: "Security", Model: sec},
			{ID: "revdef", Name: "Delivery reviewer", Description: "delivery reviewer", Model: rev2},
		}}, dir, sink)
	for _, want := range []string{
		`rejected reviewer id "w": a team member with this id already works here — the member that implemented a result can never review it; invite a fresh reviewer id`,
		`rejected worker id "sec": a reviewer already runs under this id; assign a fresh worker id`,
		`rejected reviewer id "sec": it already runs the built-in reviewer guidance; an invited identity cannot swap its expertise — invite a fresh reviewer id`,
	} {
		if !sink.hasEvent("note", want) {
			t.Fatal("the lead must see the identity rejection:", want, sink.kinds())
		}
	}
	// The consult re-arrangement retired neither the old formal scope nor
	// its blocker: the delivery reviewer's approval must answer the open
	// blocker first, and the delivery still awaits the specialist approval
	// the first invitation invited from sec.
	if !sink.hasEvent("tool_error", "approval over unresolved findings") {
		t.Fatal("the blocker from the specialist round still gates an approval", sink.kinds())
	}
	if !sink.hasEvent("note", `still awaits a specialist approval of the candidate being delivered from "sec"`) {
		t.Fatal("the formal scope the first invitation recorded still gates the delivery", sink.kinds())
	}
	if !sink.hasEvent("note", "no complete-candidate reviewer") {
		t.Fatal("the specialist-only follow-up runs no delivery", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 8 {
		t.Fatalf("four invitations and four conclusions of the same reviewer identity: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || rec[0].Assignments[0].Member != "sec" || rec[0].Assignments[0].Kind != "specialist" || rec[0].Assignments[0].Scope != "security" {
		t.Fatalf("the first invitation records the specialist: %+v", rec[0])
	}
	if rec[1].Member != "sec" || rec[1].Invite != rec[0].Round || rec[1].Decision != "changes" || rec[1].Findings[0].ID != "F1" {
		t.Fatalf("the first conclusion records the blocker: %+v", rec[1])
	}
	// The same identity is re-arranged as a consult: a new atomic invitation
	// records the new kind under the frozen definition, and the consult
	// conclusion answers it.
	if rec[2].Decision != p.DecisionInvite || rec[2].Round != 3 || rec[2].Assignments[0].Member != "sec" || rec[2].Assignments[0].Kind != "consult" || rec[2].Assignments[0].Scope != "" {
		t.Fatalf("the consult re-invitation records its own atomic event: %+v", rec[2])
	}
	if rec[3].Member != "sec" || rec[3].Invite != rec[2].Round || rec[3].Kind != "consult" || rec[3].Decision != "approve" {
		t.Fatalf("the consult conclusion records under the same identity: %+v", rec[3])
	}
	if rec[4].Decision != p.DecisionInvite || rec[4].Assignments[0].Member != "rev2" || rec[4].Assignments[0].Kind != "" {
		t.Fatalf("the delivery invitation records: %+v", rec[4])
	}
	if rec[5].Member != "rev2" || rec[5].Invite != rec[4].Round || rec[5].Kind != "" || rec[5].Decision != "approve" || rec[5].Findings[0].Status != "resolved" {
		t.Fatalf("the delivery reviewer answers the tracked blocker: %+v", rec[5])
	}
	if rec[6].Decision != p.DecisionInvite || rec[6].Assignments[0].Member != "sec" || rec[6].Assignments[0].Kind != "specialist" || rec[6].Assignments[0].Scope != "security" {
		t.Fatalf("the re-invitation records its own atomic event: %+v", rec[6])
	}
	if rec[7].Member != "sec" || rec[7].Invite != rec[6].Round || rec[7].Kind != "specialist" || rec[7].Decision != "approve" {
		t.Fatalf("the re-invited specialist records its own approval: %+v", rec[7])
	}
	// The same frozen identity served all three invitations: definition and
	// guidance version are identical across assignments and conclusions.
	a1, a2, a3 := rec[0].Assignments[0], rec[2].Assignments[0], rec[6].Assignments[0]
	if a1.Reviewer != a2.Reviewer || a1.Guidance != a2.Guidance || a2.Reviewer != a3.Reviewer || a2.Guidance != a3.Guidance ||
		rec[1].Reviewer != a1.Reviewer || rec[3].Guidance != a2.Guidance || rec[7].Guidance != a3.Guidance {
		t.Fatalf("the invited identity stays frozen across reviews: %+v vs %+v vs %+v", a1, a2, a3)
	}
	// The worker ran its one work session, never a review session; the
	// reviewer ran exactly its three invited sessions under one identity.
	if n := modelTurns(&sink.memSink, "w"); n != 1 {
		t.Fatalf("the worker id was never reused as a reviewer: %d", n)
	}
	if n := modelTurns(&sink.memSink, "sec"); n != 3 {
		t.Fatalf("the reviewer ran its three invited sessions: %d", n)
	}
	if n := modelTurns(&sink.memSink, "rev2"); n != 2 {
		t.Fatalf("the delivery reviewer ran its two sessions: %d", n)
	}
	if len(publishes(&sink.memSink)) != 0 {
		t.Fatal("no complete delivery ran in this review sequence")
	}
}

// TestReviewRosterSpecialistWithoutScopeRejects: one roster entry missing
// its formal scope rejects the whole invitation — the valid consult is not
// filtered out and run without the specialist it was invited with.
func TestReviewRosterSpecialistWithoutScopeRejects(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "noscope-digest-1"
	j.Branch = "clickvibe/roster-noscope"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"good","kind":"consult"},{"id":"sec","kind":"specialist"}],"summary":"one entry misses its formal scope"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	// The consult has no model script at all: a filtered remainder would try
	// to start a session with a missing command and fail the run, so a
	// passing run proves nothing was invited.
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: fakeModelIn(t, bin, "unused", "", nil), TimeoutSeconds: 30}, dir, sink)
	if !sink.hasEvent("note", `rejected reviewer id "sec": a specialist review names the formal scope the delivery must satisfy`) {
		t.Fatal("the missing formal scope is diagnosed", sink.kinds())
	}
	if !sink.hasEvent("note", "the whole roster is rejected") {
		t.Fatal("the whole roster is rejected, not filtered", sink.kinds())
	}
	if len(rounds(sink)) != 0 || len(publishes(&sink.memSink)) != 0 {
		t.Fatal("a rejected roster records nothing and publishes nothing")
	}
	if n := modelTurns(&sink.memSink, "good"); n != 0 {
		t.Fatalf("no reviewer of a rejected roster starts a session: %d", n)
	}
}

// TestReviewRosterStaticSpecialistBinding: a specialist reviewer invited
// without an explicit definition runs the reviewer role's statically bound
// definition — the invitation freezes that definition and its version, and
// the conclusion carries exactly the invited identity.
func TestReviewRosterStaticSpecialistBinding(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "static-binding-digest-1"
	j.Branch = "clickvibe/static-binding"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"sec","kind":"specialist","scope":"security"}],"summary":"specialist without an explicit definition"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	sec := fakeModelIn(t, bin, "sec", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"input not validated","findings":[{"severity":"blocker","title":"unvalidated input"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: sec, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "secdef", Name: "Security", Description: "static security review"}},
		Bindings:    map[string]string{"reviewer": "secdef"}}, dir, sink)
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("the invitation and the conclusion: %+v", rec)
	}
	a := rec[0].Assignments[0]
	if rec[0].Decision != p.DecisionInvite || a.Member != "sec" || a.Kind != "specialist" || a.Reviewer != "secdef" || a.Guidance == "" {
		t.Fatalf("the invitation freezes the statically bound definition: %+v", rec[0])
	}
	if rec[1].Reviewer != a.Reviewer || rec[1].Guidance != a.Guidance || rec[1].Invite != rec[0].Round {
		t.Fatalf("the conclusion runs the definition its invitation bound: %+v", rec[1])
	}
	if n := modelTurns(&sink.memSink, "sec"); n != 1 {
		t.Fatalf("the invited reviewer ran one session: %d", n)
	}
}

// TestConsultFindingsFromLiveConsultNeverGate: a live consult conclusion
// records a blocker as advisory context; the delivery reviewer's approval
// need not answer it, and the delivery publishes with the consult finding
// still open.
func TestConsultFindingsFromLiveConsultNeverGate(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "live-consult-digest-1"
	j.Branch = "clickvibe/live-consult"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"peer","kind":"consult","specialist":"peerdef"}],"summary":"advisory look before delivery"}}`,
		`{"name":"cv_review","arguments":{"summary":"delivery review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	peer := fakeModelIn(t, bin, "peer", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"advisory","findings":[{"severity":"blocker","title":"naming could be clearer"}]}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30,
		Specialists: []p.Specialist{{ID: "peerdef", Name: "Peer consult", Model: peer}}}, dir, sink)
	if r.Status != "ready" || len(publishes(&sink.memSink)) != 1 {
		t.Fatalf("the consult blocker must not stand in the delivery: %+v %v", r, sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 3 || rec[0].Decision != p.DecisionInvite || rec[1].Kind != "consult" || rec[1].Member != "peer" || rec[1].Findings[0].ID != "F1" || rec[2].Decision != "approve" {
		t.Fatalf("the consult conclusion and the delivery approval record: %+v", rec)
	}
	// The delivery reviewer sees the consult finding as advisory context,
	// separate from the findings an approval must answer — and its approval
	// is accepted without answering it.
	in := promptOf(t, bin, "review", 1)
	if !strings.Contains(in, "Advisory findings") || !strings.Contains(in, "naming could be clearer") {
		t.Fatal("the live consult finding renders as advisory context")
	}
	for _, ev := range sink.events {
		if ev.Kind == "tool_error" && strings.Contains(ev.Text, "unresolved") {
			t.Fatal("the approval must not be held to a consult-origin finding")
		}
	}
}

// TestConsultFindingsStayAdvisoryForReviewers: the reviewer's prompt shows
// consult-origin findings as advisory context separate from the formal
// findings it must answer, so a consult conclusion can never masquerade as
// a delivery blocker.
func TestConsultFindingsStayAdvisoryForReviewers(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/advisory-render"
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "formal", Reviewer: "builtin", Guidance: "g",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "races on close"}}},
		{Round: 2, Decision: "changes", Message: "advisory", Kind: "consult", Member: "peer", Reviewer: "peer", Guidance: "g",
			Findings: []p.Finding{{ID: "F2", Severity: "blocker", Title: "naming"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok","findings":[{"id":"F1","severity":"blocker","title":"races on close","status":"resolved","basis":"lock added"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the consult blocker must not stand in a resolved delivery: %+v %v", r, sink.kinds())
	}
	in := promptOf(t, bin, "review", 1)
	if !strings.Contains(in, "Advisory findings") || !strings.Contains(in, "never gate approvals or delivery") {
		t.Fatal("consult-origin findings render as advisory context for the reviewer")
	}
	if !strings.Contains(in, "F1") || !strings.Contains(in, "# Previous findings") {
		t.Fatal("the formal finding stays in the must-answer section")
	}
	// The full history keeps both rounds, with the consult kind visible.
	if hist := promptOf(t, bin, "review", 1); !strings.Contains(hist, "[consult]") {
		t.Fatal("the consult round is marked in the review history")
	}
}

// TestNamedReviewerQuestionsTheAuthor: a named reviewer questions the author
// directly through cv_talk, the author's reply reaches the reviewer's inbox,
// and only then does the reviewer conclude independently — and its delivery
// approval publishes.
func TestNamedReviewerQuestionsTheAuthor(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "author-digest-1"
	j.Branch = "clickvibe/ask-author"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"rev1"}],"summary":"question the author before judging"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	// The worker's second session is the reply round: the talk must complete
	// — the reply is really queued to the reviewer — before this side raises
	// its marker under its own fixture bin, so no stale state can stand in
	// for a delivered answer and the marker never leaks across runs.
	mark := filepath.Join(bin, "author-answered")
	wScript := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$d.n"
cat > "$d.in-$n.md"
if [ "$n" = 1 ]; then
  echo x > f.txt
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_done","arguments":{"summary":"did it"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
else
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"rev1","message":"the retry queue is bounded; delivery is at-least-once"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
  : > %q
fi
echo done
`, filepath.Join(bin, "w.lines"), mark)
	if err := os.WriteFile(filepath.Join(bin, "w"), []byte(wScript), 0o755); err != nil {
		t.Fatal(err)
	}
	worker := []string{filepath.Join(bin, "w")}
	// The reviewer asks the author first; its second turn waits — bounded,
	// failing explicitly on timeout — for the author's talk to complete
	// before concluding on it.
	revScript := fmt.Sprintf(`#!/bin/sh
d=%q
n=$(cat "$d.n" 2>/dev/null || echo 0); n=$((n+1)); echo "$n" > "$d.n"
cat > "$d.in-$n.md"
if [ "$n" = 1 ]; then
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_talk","arguments":{"to":"w","message":"why is delivery at-least-once?"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
else
  i=0
  while [ ! -f %q ] && [ $i -lt 240 ]; do sleep 0.05; i=$((i+1)); done
  [ -f %q ] || { echo "the author never answered" >&2; exit 31; }
  curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"cv_approve","arguments":{"summary":"the author confirmed the delivery guarantee"}}}' "$CLICKVIBE_MCP" >/dev/null || exit 23
fi
echo done
`, filepath.Join(bin, "rev1.lines"), mark, mark)
	if err := os.WriteFile(filepath.Join(bin, "rev1"), []byte(revScript), 0o755); err != nil {
		t.Fatal(err)
	}
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: []string{filepath.Join(bin, "rev1")}, TimeoutSeconds: 30}, dir, sink)
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("the invitation and the reviewer's conclusion: %+v", rec)
	}
	if rec[0].Decision != p.DecisionInvite || rec[0].Assignments[0].Member != "rev1" || rec[0].Assignments[0].Kind != "" {
		t.Fatalf("the invitation binds the delivery reviewer: %+v", rec[0])
	}
	if rec[1].Member != "rev1" || rec[1].Invite != rec[0].Round || rec[1].Decision != "approve" {
		t.Fatalf("the reviewer concludes after the author answered: %+v", rec[1])
	}
	if r.Status != "ready" || r.Review.Member != "rev1" || len(publishes(&sink.memSink)) != 1 {
		t.Fatalf("the delivery reviewer's approval publishes: %+v %v", r, sink.kinds())
	}
	// The author's reply reached the reviewer's inbox before its conclusion.
	in := promptOf(t, bin, "rev1", 2)
	if !strings.Contains(in, "From w: the retry queue is bounded") {
		t.Fatal("the reviewer read the author's reply", in)
	}
	// Both sides of the exchange ran: the work session plus the reply turn.
	if n := modelTurns(&sink.memSink, "w"); n != 2 {
		t.Fatalf("the worker ran its work session and the reply turn: %d", n)
	}
	if n := modelTurns(&sink.memSink, "rev1"); n != 2 {
		t.Fatalf("the reviewer asked, then concluded: %d", n)
	}
}
