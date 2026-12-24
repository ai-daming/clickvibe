package team

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestBoundObjectHandoffBindsInvitedObjectAndDigest: an invitation that
// already bound an archived object lets the reviewer approve, return changes
// or wait without repeating the object name or digest; the program fills both
// and locks the digest into the accepted handoff and the record. An older
// client's explicit values are still checked: a matching digest is accepted,
// a wrong name or wrong digest is refused, and no refusal widens into a
// whole-candidate approval.
func TestBoundObjectHandoffBindsInvitedObjectAndDigest(t *testing.T) {
	t.Parallel()
	const obj, dig = "design.md", "aa"
	tr := &team{
		job:     p.Job{Base: "base000", Digest: "issue-v"},
		members: map[string]*member{"qa": {id: "qa", archived: map[string]string{obj: dig}}},
	}
	rev := &member{id: "rev", role: "reviewer", mustObject: obj, mustObjectDigest: dig, invite: 1}
	for _, action := range []string{"approve", "changes", "wait"} {
		op := operation{Action: action, Summary: action + " without restating the bound material"}
		if err := tr.validateReviewHandoff(rev, &op); err != nil {
			t.Fatalf("%s of the bound object must need no restated object/digest: %v", action, err)
		}
		if op.Object != obj || op.ObjectDigest != "" || op.lockedDigest != dig {
			t.Fatalf("%s: the program fills the invited object and locks its digest: %+v", action, op)
		}
		rec, err := tr.buildReviewRecord(rev, op, "cand000", action)
		if err != nil {
			t.Fatalf("%s record: %v", action, err)
		}
		if rec.Object != obj || rec.ObjectDigest != dig || rec.Head != "cand000" || rec.Base != "base000" || rec.Digest != "issue-v" {
			t.Fatalf("%s record binds the invited material and candidate context: %+v", action, rec)
		}
	}

	// An old client repeating the invited digest without the object is
	// accepted only because it matches the bound archived content.
	op := operation{Action: "approve", Summary: "old client states the same digest", ObjectDigest: dig}
	if err := tr.validateReviewHandoff(rev, &op); err != nil {
		t.Fatalf("a matching explicit digest on the bound object: %v", err)
	}
	if op.Object != obj || op.lockedDigest != dig {
		t.Fatalf("the matching explicit digest still binds the invited object: %+v", op)
	}

	// Explicit conflicts are refusals, never a silent fallback to the bound
	// object or to a whole-candidate conclusion.
	for _, tc := range []struct {
		name string
		op   operation
		want string
	}{
		{"wrong object name", operation{Action: "approve", Summary: "another file", Object: "other.md"}, "bound to object"},
		{"wrong digest with object", operation{Action: "approve", Summary: "wrong digest", Object: obj, ObjectDigest: "bb"}, "digest"},
		{"wrong digest without object", operation{Action: "approve", Summary: "wrong digest only", ObjectDigest: "bb"}, "digest"},
	} {
		if err := tr.validateReviewHandoff(rev, &tc.op); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s must be refused with %q: %v", tc.name, tc.want, err)
		}
		if tc.op.lockedDigest != "" {
			t.Fatalf("%s must not lock a digest: %+v", tc.name, tc.op)
		}
	}

	// The program-filled object keeps the partial-pass semantics: an open
	// candidate blocker does not gate the object approval, exactly as when the
	// reviewer used to restate the object explicitly.
	blocked := &team{
		job:     tr.job,
		members: tr.members,
		rounds: []p.Review{{Round: 1, Decision: "changes", Message: "candidate blocker", Reviewer: "builtin", Guidance: "g",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "handler races"}}}},
	}
	boundOnly := &member{id: "rev", role: "reviewer", mustObject: obj, mustObjectDigest: dig}
	partialOp := operation{Action: "approve", Summary: "the design holds over the open candidate blocker"}
	if err := blocked.validateReviewHandoff(boundOnly, &partialOp); err != nil {
		t.Fatalf("a bound object partial approval is not gated by candidate findings: %v", err)
	}
	if partialOp.Object != obj || partialOp.lockedDigest != dig {
		t.Fatalf("partial approval still binds the invited object: %+v", partialOp)
	}

	// The record boundary enforces the same binding even when called without
	// an accepted handoff.
	if _, err := tr.buildReviewRecord(rev, operation{Summary: "unaccepted", Object: "other.md", lockedDigest: dig}, "cand000", "approve"); err == nil || !strings.Contains(err.Error(), "bound to object") {
		t.Fatalf("record build refuses another object: %v", err)
	}
	if _, err := tr.buildReviewRecord(rev, operation{Summary: "unaccepted"}, "cand000", "approve"); err == nil || !strings.Contains(err.Error(), "never accepted at the tool boundary") {
		t.Fatalf("record build refuses a missing accepted handoff: %v", err)
	}
}

// TestBoundObjectRefusesChangedOrMissingArchive: the invited content is
// pinned by its digest. A same-named object republished before the handoff
// changes the archived content and refuses the conclusion, and a material
// absent from the shared archive (with no recorded version) is refused with
// the archive diagnosis rather than widening the conclusion.
func TestBoundObjectRefusesChangedOrMissingArchive(t *testing.T) {
	t.Parallel()
	const obj, dig = "design.md", "aa"
	rev := &member{id: "rev", role: "reviewer", mustObject: obj, mustObjectDigest: dig, invite: 1}
	tr := &team{members: map[string]*member{"qa": {id: "qa", archived: map[string]string{obj: dig}}}}
	tr.members["qa"].archived[obj] = "bb"
	op := operation{Action: "approve", Summary: "the design still holds"}
	err := tr.validateReviewHandoff(rev, &op)
	if err == nil || !strings.Contains(err.Error(), "archived content changed since this review was invited") {
		t.Fatalf("same-name content changed after invitation must refuse: %v", err)
	}
	if op.lockedDigest != "" || op.ObjectDigest != "" {
		t.Fatalf("a refused handoff locks nothing: %+v", op)
	}

	missing := &team{members: map[string]*member{}}
	op = operation{Action: "changes", Summary: "design missing"}
	err = missing.validateReviewHandoff(rev, &op)
	if err == nil || !strings.Contains(err.Error(), "not in the shared archive") {
		t.Fatalf("missing archived content must refuse with its cause: %v", err)
	}
}

// TestFullTicketInvitationPartialObjectIsExplicit: a full-candidate
// invitation accepts a whole-candidate conclusion when the reviewer omits
// object fields, and also accepts an explicit named material as a partial
// pass whose record binds the object name and program-resolved digest. The
// partial pass never publishes the candidate; a mismatched explicit digest
// and a digest without an object are refused instead of becoming whole-
// candidate approvals, and an unarchived object name is refused outright.
func TestFullTicketInvitationPartialObjectIsExplicit(t *testing.T) {
	t.Parallel()
	const cand, base, issue = "cand000", "base000", "issue-v"
	const obj, dig = "report.md", "aa"
	tr := &team{
		job:     p.Job{Base: base, Digest: issue},
		members: map[string]*member{"qa": {id: "qa", archived: map[string]string{obj: dig}}},
	}
	rev := &member{id: "rev", role: "reviewer", invite: 1}

	whole := operation{Action: "approve", Summary: "whole candidate ready"}
	if err := tr.validateReviewHandoff(rev, &whole); err != nil {
		t.Fatalf("full candidate conclusion without object fields: %v", err)
	}
	if whole.Object != "" || whole.lockedDigest != "" {
		t.Fatalf("no object is bound for a whole-candidate conclusion: %+v", whole)
	}
	recWhole, err := tr.buildReviewRecord(rev, whole, cand, "approve")
	if err != nil || recWhole.Object != "" || recWhole.ObjectDigest != "" || recWhole.Head != cand {
		t.Fatalf("whole-candidate record: %+v %v", recWhole, err)
	}

	inv := p.Review{Round: 1, Decision: p.DecisionInvite, Message: "review the candidate",
		Head: cand, Base: base, Digest: issue,
		Assignments: []p.ReviewAssignment{{Member: "rev", Reviewer: recWhole.Reviewer, Guidance: recWhole.Guidance}}}
	tr.rounds = []p.Review{inv}

	partial := operation{Action: "approve", Summary: "the report holds", Object: obj}
	if err := tr.validateReviewHandoff(rev, &partial); err != nil {
		t.Fatalf("explicit partial pass with program-resolved digest: %v", err)
	}
	if partial.Object != obj || partial.lockedDigest != dig || partial.ObjectDigest != "" {
		t.Fatalf("partial pass locks the archived digest: %+v", partial)
	}
	recPartial, err := tr.buildReviewRecord(rev, partial, cand, "approve")
	if err != nil || recPartial.Object != obj || recPartial.ObjectDigest != dig || recPartial.Invite != 1 {
		t.Fatalf("partial record binds name, digest and invitation: %+v %v", recPartial, err)
	}
	tr.rounds = append(tr.rounds, recPartial)
	if _, reasons := p.DeliveryReadiness(tr.rounds, cand, base, issue); len(reasons) == 0 || !strings.Contains(strings.Join(reasons, "; "), "partial pass") {
		t.Fatalf("a partial object pass never publishes the candidate: %v", reasons)
	}
	// By contrast the whole-candidate conclusion of the same invitation
	// supports delivery.
	tr.rounds = []p.Review{inv, recWhole}
	if got, reasons := p.DeliveryReadiness(tr.rounds, cand, base, issue); len(reasons) != 0 || got.Round != recWhole.Round {
		t.Fatalf("whole-candidate approval must support delivery: %+v %v", got, reasons)
	}

	// Old clients still stating a wrong digest are refused.
	tr.rounds = []p.Review{inv}
	badDigest := operation{Action: "approve", Summary: "wrong digest", Object: obj, ObjectDigest: "bb"}
	if err := tr.validateReviewHandoff(rev, &badDigest); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("wrong explicit digest must refuse: %v", err)
	}
	// A digest without an object is refused and never becomes a whole-
	// candidate approval, even though a field-less approval would succeed.
	digestOnly := operation{Action: "approve", Summary: "only a digest", ObjectDigest: dig}
	if err := tr.validateReviewHandoff(rev, &digestOnly); err == nil || !strings.Contains(err.Error(), "an object digest needs the object it digests") {
		t.Fatalf("digest without object must refuse: %v", err)
	}
	// A named object absent from the archive is refused, never ignored as
	// a whole-candidate approval.
	missing := operation{Action: "approve", Summary: "missing report", Object: "missing.md"}
	if err := tr.validateReviewHandoff(rev, &missing); err == nil || !strings.Contains(err.Error(), "not in the shared archive") {
		t.Fatalf("missing archived object must refuse: %v", err)
	}
}

// TestRedispatchedObjectReviewKeepsRecordedDigest: a redispatched Team can
// re-review the last recorded version of an object even though the
// publishing member's workspace is gone; the recorded digest is reused and
// locked. A name with no archive and no recorded history stays refused.
func TestRedispatchedObjectReviewKeepsRecordedDigest(t *testing.T) {
	t.Parallel()
	dig := strings.Repeat("a", 64)
	tr := &team{
		job:     p.Job{Base: "base000", Digest: "issue-v"},
		members: map[string]*member{},
		rounds: []p.Review{{
			Round: 1, Decision: "approve", Message: "the design holds",
			Reviewer: "builtin", Guidance: "g", Object: "design.md", ObjectDigest: dig,
		}},
	}
	rev := &member{id: "review", role: "reviewer", mustObject: "design.md", mustObjectDigest: dig}
	op := operation{Action: "approve", Summary: "re-reviewing the recorded design"}
	if err := tr.validateReviewHandoff(rev, &op); err != nil {
		t.Fatalf("historical object re-review must keep the recorded digest: %v", err)
	}
	if op.Object != "design.md" || op.lockedDigest != dig {
		t.Fatalf("historical re-review binds the recorded object and digest: %+v", op)
	}
	rec, err := tr.buildReviewRecord(rev, op, "", "approve")
	if err != nil || rec.Object != "design.md" || rec.ObjectDigest != dig || rec.Round != 2 {
		t.Fatalf("historical re-review record: %+v %v", rec, err)
	}

	noHistory := &team{job: tr.job, members: map[string]*member{}}
	op = operation{Action: "approve", Summary: "nothing archived"}
	if err := noHistory.validateReviewHandoff(rev, &op); err == nil || !strings.Contains(err.Error(), "not in the shared archive") {
		t.Fatalf("missing archive without recorded history must refuse: %v", err)
	}
	otherHistory := &team{job: tr.job, members: map[string]*member{}, rounds: []p.Review{{
		Round: 1, Decision: "approve", Message: "another object",
		Reviewer: "builtin", Guidance: "g", Object: "other.md", ObjectDigest: dig,
	}}}
	op = operation{Action: "approve", Summary: "different object in history"}
	if err := otherHistory.validateReviewHandoff(rev, &op); err == nil || !strings.Contains(err.Error(), "not in the shared archive") {
		t.Fatalf("history of another object cannot satisfy this archive: %v", err)
	}
}

// TestFullTicketInvitationPartialObjectApprovalNeverPublishes: within an
// invited full-candidate roster, a reviewer explicitly approves only one
// shared report by name; the program resolves and records its digest, the
// record quotes the invitation and candidate context, and the candidate is
// never published.
func TestFullTicketInvitationPartialObjectApprovalNeverPublishes(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Digest = "invited-partial-object-digest"
	j.Branch = "clickvibe/invited-partial-object"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"bench it and publish the report"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa"],"reviewers":[{"id":"rev"}],"summary":"review the candidate and the bench report"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "qa", `echo bench > bench.txt && printf 'bench 10x, all green\n' > "$CV_ARTIFACT_DIR/bench-log.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"report published"}}`,
	})
	review := fakeModelIn(t, bin, "rev", `test -f bench.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"the bench report holds","object":"bench-log.md"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	sink.artifactRoot = t.TempDir()
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" || r.Head != "" {
		t.Fatalf("a partial object pass in a candidate invitation never publishes: %+v %v", r, sink.kinds())
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("bench 10x, all green\n")))
	rec := rounds(sink)
	if len(rec) != 2 {
		t.Fatalf("the invitation and the partial conclusion are both recorded: %+v", rec)
	}
	inv, concl := rec[0], rec[1]
	if inv.Decision != p.DecisionInvite || inv.Object != "" || len(inv.Assignments) != 1 || inv.Assignments[0].Member != "rev" {
		t.Fatalf("the candidate invitation binds the invited reviewer and no object: %+v", inv)
	}
	if concl.Invite != inv.Round || concl.Object != "bench-log.md" || concl.ObjectDigest != want || concl.Kind != "" || concl.Member != "rev" || concl.Head != inv.Head || concl.Head == "" || concl.Base != j.Base || concl.Digest != j.Digest {
		t.Fatalf("the partial pass binds its invitation, candidate context and archived object: %+v", concl)
	}
	if !sink.hasEvent("note", "still needs a formal approval") {
		t.Fatalf("the lead must hear the candidate still needs a formal approval: %v", sink.kinds())
	}
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == "tool_error" {
			sink.mu.Unlock()
			t.Fatalf("the explicit partial object handoff must be accepted: %s", e.Text)
		}
	}
	sink.mu.Unlock()
}
