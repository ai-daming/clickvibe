package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// digest64 builds a syntactically valid 64-hex digest for fixtures.
func digest64(t *testing.T, seed string) string {
	t.Helper()
	h := hash("fixture", seed)
	if len(h) != 64 {
		t.Fatal("hash is not 64 hex")
	}
	return h
}

// reviewedApproval records a formal approval carrying an #820 review basis,
// without ever archiving a ready receipt — the interrupted delivery the
// recovery path covers. It returns the original claim's job, the reusable
// result and the approval round as recorded.
func reviewedApproval(t *testing.T, s *Server, pending []p.EvidenceItem) (p.Job, p.Result, p.Review) {
	t.Helper()
	j, r := ready(t, s)
	ctx := t.Context()
	// Archive the reviewer launch's journal summary with its Files
	// originals, and anchor every review-kind pending entry to it under
	// this claim's key: the Server verifies the summary's originals, never
	// the summary alone (#820).
	out := "fixture\x00review-model-out"
	outDigest := digest64(t, "review-model-out")
	originalFixture(t, s, "review-out", j.Issue.ID, outDigest, []byte(out))
	summary := p.JournalSummary{Version: 1, Outcome: "ok", Files: []p.JournalEntry{{Rel: "model_out", Digest: outDigest, Size: int64(len(out))}}}
	summaryBody, err := json.Marshal(summary)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Event{Agent: "reviewer", Role: "reviewer", Kind: p.JournalKind, ID: "review-evidence", Text: string(summaryBody), Session: p.RunSession(j.Claim)}
	if err := s.Log(ctx, j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	anchor := p.ArchiveEventID(j.Claim, ev.ID)
	for i := range pending {
		if pending[i].Kind == p.EvidenceKindReview {
			pending[i].Event = anchor
		}
	}
	rec := r.Review
	rec.Reviewer, rec.Guidance, rec.Round = "builtin", "aa110001", 1
	rec.Evidence = "review evidence"
	rec.Basis = &p.ReviewBasis{
		Spec: j.Spec, SpecDigest: func() string {
			if j.SpecDigest == j.Digest {
				return j.Digest
			}
			return ""
		}(),
		FeedbackHuman: j.FeedbackHuman,
		Checks:        p.CheckSet(j.Project.Checks),
		Pending:       pending,
	}
	if err := s.recordRound(ctx, j.Claim, rec); err != nil {
		t.Fatal(err)
	}
	r.Review = rec
	r.Evidence = "candidate, changed files and check results"
	return j, r, rec
}

// originalFixture writes one streamed original — manifest plus one
// segment — into the issue's artifact store, so its pending entry confirms.
func originalFixture(t *testing.T, s *Server, name, issueID, digest string, content []byte) {
	t.Helper()
	adir := s.artifactDir("demo", issueID)
	dir := filepath.Join(adir, p.OriginalsRoot, digest)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	seg := p.OriginalSegment{Index: 0, Offset: 0, Size: int64(len(content)), Digest: digest64(t, name)}
	m := p.OriginalManifest{Version: 1, Digest: digest, Size: int64(len(content)), Segments: []p.OriginalSegment{seg}}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, p.OriginalManifestName), b, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, p.OriginalSegmentFile(0)), content, 0600); err != nil {
		t.Fatal(err)
	}
}

// contentFixture archives one artifact in the issue's artifact store:
// the stored bytes are the exact preimage of the fixture digest, so the
// delivery gate's hash-back verification confirms them.
func contentFixture(t *testing.T, s *Server, issueID, seed string) string {
	t.Helper()
	digest := digest64(t, seed)
	adir := s.artifactDir("demo", issueID)
	if err := os.MkdirAll(adir, 0700); err != nil {
		t.Fatal(err)
	}
	// digest64 hashes "fixture\x00<seed>"; write that exact preimage.
	if err := os.WriteFile(filepath.Join(adir, digest), []byte("fixture\x00"+seed), 0600); err != nil {
		t.Fatal(err)
	}
	return digest
}

// The #643 shape: the approval is recorded, the final receipt never lands,
// and the approved candidate survives only in saved development progress.
// The takeover — same machine or another Runner — reuses the approval and
// receives a Recovery block naming exactly what is still missing.
func TestRecoveryFromProgressWithoutReceipt(t *testing.T) {
	t.Parallel()
	for _, takeover := range []string{"same machine", "another runner"} {
		t.Run(takeover, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			i := f.issues[0]
			anchor := p.ArchiveEventID("pending", "review-evidence")
			pending := []p.EvidenceItem{
				{Kind: p.EvidenceKindReview, Event: anchor},
				{Kind: p.OriginalKind, Digest: digest64(t, "original")},
			}
			j, r, rec := reviewedApproval(t, s, pending)
			// The approved candidate leaves the formal branch and survives
			// only in the progress ref.
			version := writeProgress(t, ctx, pr, i.ID, r.Head, j.Base, j.Digest, r.Head)
			gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
			_ = version
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" {
				t.Fatal("reclaim", err)
			}
			if next.ResumeEvidence != "" || next.Recovery == nil {
				t.Fatalf("missing recovery block: %+v", next)
			}
			if next.Recovery.Head != r.Head || next.Recovery.FeedbackChanged {
				t.Fatalf("wrong recovery candidate: %+v", *next.Recovery)
			}
			if len(next.Recovery.Missing) != 1 || next.Recovery.Missing[0].Kind != p.OriginalKind {
				t.Fatalf("wrong missing list: %+v", next.Recovery.Missing)
			}
			if next.Head != j.Base {
				t.Fatalf("formal head semantics changed: %s", next.Head)
			}
			// Delivering over the named gap refuses and keeps the approval.
			gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, r.Head)
			err = s.Finish(ctx, next.Claim, r)
			// The approval's own basis gates every entry, so the missing
			// original is refused as "not archived yet" before the recovery
			// gap list can name it; either wording keeps the approval and
			// never delivers over missing evidence.
			if err == nil || !strings.Contains(err.Error(), "not archived") {
				t.Fatalf("delivery over missing evidence: %v", err)
			}
			if d, err := readDecision(ctx, pr, i.ID); err != nil || len(d.Rounds) != 1 {
				t.Fatalf("approval not retained: %+v %v", d, err)
			}
			// The original is recovered into the archive; the same approval
			// now delivers, with no new review round recorded or invoked.
			originalFixture(t, s, "original", i.ID, digest64(t, "original"), []byte("original bytes"))
			r.Evidence = "candidate, changed files, check results and the recovered original"
			if err := s.Finish(ctx, next.Claim, r); err != nil {
				t.Fatal("recovered delivery", err)
			}
			d, err := readDecision(ctx, pr, i.ID)
			if err != nil || len(d.Rounds) != 1 || f.records != 1 || f.merges != 1 || d.Delivery == nil {
				t.Fatalf("delivery: %+v %v", d, err)
			}
			if d.Delivery.Review.Round != rec.Round || !sameReview(d.Delivery.Review, rec) {
				t.Fatal("the delivered round is not the reused approval")
			}
		})
	}
}

// recoveryWithBasis records the approval, archives its receipt-like ready
// event so the decision carries a complete receipt, and returns the receipt
// event's archive file plus the approved candidate.
func recoveryWithBasis(t *testing.T, s *Server, pending []p.EvidenceItem) (p.Job, p.Result, p.Review, string) {
	t.Helper()
	j, r, rec := reviewedApproval(t, s, pending)
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	ev := p.Event{Agent: "runner", Role: "runner", Kind: "decision", ID: "node.finish", Text: string(data), Session: p.RunSession(j.Claim)}
	if err := s.Log(t.Context(), j.Claim, ev); err != nil {
		t.Fatal(err)
	}
	d, err := readDecision(t.Context(), j.Project, j.Issue.ID)
	if err != nil || d.Ready == nil {
		t.Fatalf("receipt not recorded: %+v %v", d, err)
	}
	file := filepath.Join(s.logdir(j.Project.Name, j.Issue.ID), hash(j.Claim, ev.ID)+".json")
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	return j, r, rec, file
}

// progressCommit writes one commit beyond the given candidate and saves it
// as the issue's development progress.
func progressCommit(t *testing.T, ctx context.Context, pr p.Project, issueID, parent, base, digest string) string {
	t.Helper()
	tree := gitTest(t, pr.Path, "mktree")
	cand := gitTest(t, pr.Path, "commit-tree", tree, "-p", parent, "-m", "progress")
	writeProgress(t, ctx, pr, issueID, cand, base, digest)
	return cand
}

// A recorded approval never falls back over unreviewed progress: the
// formal head the approval bound is not a recovery candidate once saved
// progress holds work beyond it, and a submission of the old approval
// cannot bypass that refusal either.
func TestRecoveryNeverCoversUnreviewedProgress(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	ctx := t.Context()
	i := f.issues[0]
	anchor := p.ArchiveEventID("pending", "review-evidence")
	j, r, _ := reviewedApproval(t, s, []p.EvidenceItem{{Kind: p.EvidenceKindReview, Event: anchor}})
	cand := progressCommit(t, ctx, pr, i.ID, r.Head, j.Base, j.Digest)
	s.now = func() time.Time { return time.Now().Add(time.Hour) }
	next, err := s.Claim(ctx)
	if err != nil || next.Claim == "" {
		t.Fatal("reclaim", err)
	}
	if next.Progress == nil || next.Progress.Candidate != cand {
		t.Fatalf("progress not carried: %+v", next.Progress)
	}
	if next.Recovery != nil || next.ResumeEvidence != "" {
		t.Fatalf("old approval offered over unreviewed progress: %+v", next.Recovery)
	}
	// Submitting the old approval anyway cannot bypass the dispatch refusal.
	err = s.Finish(ctx, next.Claim, r)
	if err == nil || !strings.HasPrefix(err.Error(), "submission:") {
		t.Fatalf("old approval delivered over unreviewed progress: %v", err)
	}
	if d, err := readDecision(ctx, pr, i.ID); err != nil || f.records != 0 || f.merges != 0 {
		t.Fatalf("published over unreviewed progress: %+v %v", d, err)
	}
}

// A complete recorded receipt keeps its precedence, but when the receipt
// path cannot resume the recorded approval is still re-verified and offered
// as recovery on the actual recovery candidate — never presumed, and never
// over progress the approval does not cover.
func TestRecoveryWhenRecordedReceiptCannotResume(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"complete receipt preferred", "lost receipt original", "lost review original", "feedback moved", "progress holds the approved candidate", "progress beyond the approval"} {
		t.Run(name, func(t *testing.T) {
			s, f, pr, _ := setup(t, false)
			ctx := t.Context()
			i := f.issues[0]
			anchor := p.ArchiveEventID("pending", "review-evidence")
			j, r, _, receiptFile := recoveryWithBasis(t, s, []p.EvidenceItem{{Kind: p.EvidenceKindReview, Event: anchor}})
			switch name {
			case "lost receipt original":
				if err := os.Remove(receiptFile); err != nil {
					t.Fatal(err)
				}
			case "lost review original":
				outDigest := digest64(t, "review-model-out")
				dir := filepath.Join(s.artifactDir(pr.Name, i.ID), p.OriginalsRoot, outDigest)
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			case "feedback moved":
				f.comments = map[string][]p.Comment{i.ID: {{Role: "user", Text: "environment note: disk space freed"}}}
			case "progress holds the approved candidate":
				gitTest(t, pr.Path, "update-ref", "refs/heads/"+j.Branch, j.Base)
				writeProgress(t, ctx, pr, i.ID, r.Head, j.Base, j.Digest)
			case "progress beyond the approval":
				progressCommit(t, ctx, pr, i.ID, r.Head, j.Base, j.Digest)
			}
			s.now = func() time.Time { return time.Now().Add(time.Hour) }
			next, err := s.Claim(ctx)
			if err != nil || next.Claim == "" {
				t.Fatal("reclaim", err)
			}
			switch name {
			case "complete receipt preferred":
				if next.ResumeEvidence == "" || next.Recovery != nil {
					t.Fatalf("complete receipt lost its precedence: %+v %+v", next.ResumeEvidence, next.Recovery)
				}
			case "lost receipt original", "lost review original", "feedback moved":
				if next.ResumeEvidence != "" || next.Recovery == nil || next.Recovery.Head != r.Head {
					t.Fatalf("recovery not offered on the recorded approval: %+v %+v", next.ResumeEvidence, next.Recovery)
				}
				if name == "feedback moved" && !next.Recovery.FeedbackChanged {
					t.Fatal("feedback change not flagged")
				}
				if name == "lost review original" && (len(next.Recovery.Missing) != 1 || next.Recovery.Missing[0].Kind != p.EvidenceKindReview) {
					t.Fatalf("lost review original not named as missing: %+v", next.Recovery.Missing)
				}
			case "progress holds the approved candidate":
				if next.ResumeEvidence != "" || next.Recovery == nil || next.Recovery.Head != r.Head {
					t.Fatalf("recovery not bound to the approved progress candidate: %+v %+v", next.ResumeEvidence, next.Recovery)
				}
			case "progress beyond the approval":
				if next.Recovery != nil || next.ResumeEvidence != "" {
					t.Fatalf("old approval offered over unreviewed progress: %+v", next.Recovery)
				}
				err = s.Finish(ctx, next.Claim, r)
				if err == nil || !strings.HasPrefix(err.Error(), "submission:") {
					t.Fatalf("old approval delivered over unreviewed progress: %v", err)
				}
				if f.records != 0 || f.merges != 0 {
					t.Fatalf("published over unreviewed progress: %d %d", f.records, f.merges)
				}
			}
		})
	}
}
