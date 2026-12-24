package server

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// TestRecordRoundInvitedCandidatePartialObject: a full-candidate
// invitation accepts a reviewer's explicit partial pass of one archived
// object. The record binds the candidate context of its invitation plus the
// object's name and digest, the Server verifies the archived bytes, and the
// delivery rule refuses to publish the candidate from that partial pass.
func TestRecordRoundInvitedCandidatePartialObject(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	ctx := t.Context()
	j, cand := ready(t, s)

	content := []byte("bench 10x, all green\n")
	digest := fmt.Sprintf("%x", sha256.Sum256(content))
	if err := os.MkdirAll(s.artifactDir(j.Project.Name, j.Issue.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.artifactDir(j.Project.Name, j.Issue.ID), digest), content, 0o600); err != nil {
		t.Fatal(err)
	}
	inv := p.Review{Decision: p.DecisionInvite, Round: 1, Message: "review the candidate and report",
		Head: cand.Head, Base: j.Base, Digest: j.Digest,
		Assignments: []p.ReviewAssignment{{Member: "rev", Reviewer: "x", Guidance: "gv"}}}
	if w := execCall(t, s, "review", j.Claim, inv); w.Code != 200 {
		t.Fatalf("the candidate invitation records: %d %s", w.Code, w.Body.String())
	}
	partial := p.Review{Round: 2, Decision: "approve", Message: "the bench report holds",
		Head: inv.Head, Base: inv.Base, Digest: inv.Digest,
		Member: "rev", Invite: 1, Reviewer: "x", Guidance: "gv",
		Object: "bench-log.md", ObjectDigest: digest}

	// A partial pass that does not bind the invitation's candidate or whose
	// bytes are not archived is refused without entering the history.
	otherCandidate := partial
	otherCandidate.Head = "cafe000"
	if w := execCall(t, s, "review", j.Claim, otherCandidate); w.Code != 422 || !strings.Contains(w.Body.String(), "binds exactly that candidate") {
		t.Fatalf("partial pass on another candidate must be refused: %d %s", w.Code, w.Body.String())
	}
	missing := partial
	missing.ObjectDigest = fmt.Sprintf("%x", sha256.Sum256([]byte("never archived\n")))
	if w := execCall(t, s, "review", j.Claim, missing); w.Code != 422 || !strings.Contains(w.Body.String(), "no archived content") {
		t.Fatalf("partial pass of missing archived content must be refused: %d %s", w.Code, w.Body.String())
	}
	if d, err := readDecision(ctx, pr, j.Issue.ID); err != nil || len(d.Rounds) != 1 {
		t.Fatalf("refused partial passes record nothing: %+v %v", d.Rounds, err)
	}

	if w := execCall(t, s, "review", j.Claim, partial); w.Code != 200 {
		t.Fatalf("the partial object pass records: %d %s", w.Code, w.Body.String())
	}
	d, err := readDecision(ctx, pr, j.Issue.ID)
	if err != nil || len(d.Rounds) != 2 {
		t.Fatalf("the partial pass entered the history: %+v %v", d.Rounds, err)
	}
	got := d.Rounds[1]
	if got.Invite != 1 || got.Member != "rev" || got.Object != "bench-log.md" || got.ObjectDigest != digest || got.Head != inv.Head || got.Base != j.Base || got.Digest != j.Digest {
		t.Fatalf("the recorded partial pass binds its invitation, candidate context and archived object: %+v", got)
	}
	if readyState, reasons := aggregate(t, s, pr.Name, j.Issue.ID); readyState || !strings.Contains(reasons, "partial pass of an object never publishes") {
		t.Fatalf("the partial pass never publishes the candidate: %v %q", readyState, reasons)
	}
}
