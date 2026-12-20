package team

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// parallelFixture gives each parallel test a private repo and fake-bin
// tree. The fake models run inside the product's write sandbox, which
// whitelists only the member env's writable dirs — the GOCACHE the Team
// itself resolves among them — so the fake bin is created under that same
// resolved root with MkdirTemp: the unique name cannot collide with the
// same test name in another workspace, with a leftover from an earlier
// timed-out run, or with a directory another test is still using, and the
// cleanup removes exactly this test's directory.
func parallelFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	t.Parallel()
	dir = t.TempDir()
	root, err := (&team{dir: dir}).buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = os.MkdirTemp(root, "cv-review-fixture-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })
	return initRepoIn(t, t.TempDir()), bin, dir
}

// runOK runs one job and accepts the fixture's stop mechanism: a run that
// parks on cv_needs_input ends when the fixture's comment channel goes
// away (context.Canceled), never as a product failure. Any other error is
// one.
func runOK(t *testing.T, ctx context.Context, j p.Job, m p.Models, dir string, sink *recSink) p.Result {
	t.Helper()
	r, err := Run(ctx, j, m, dir, sink)
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run failed: %v %v", err, sink.kinds())
	}
	return r
}

// rounds returns the review rounds the sink recorded while the run lived.
func rounds(s *recSink) []p.Review {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]p.Review(nil), s.reviewRounds...)
}

// recSink wraps memSink with the review recorder the Server implements:
// each formal conclusion is persisted on the claim as soon as it is made,
// before the run ends.
type recSink struct {
	memSink
	reviewRounds []p.Review
	reviewErr    error // if set, RecordReview always fails
}

func (s *recSink) RecordReview(_ context.Context, r p.Review) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reviewErr != nil {
		return s.reviewErr
	}
	s.reviewRounds = append(s.reviewRounds, r)
	return nil
}

// TestFindingsCarryAcrossRoundsAndReviewers: one run, three formal
// conclusions. The wait names an evidence gap, the changes adds a blocking
// defect, and the approval is refused while the tracked findings are not
// addressed: the reviewer must state, per finding, that it resolved or
// overturned it with this round's basis. Every conclusion is recorded with
// its program-bound round, reviewer identity and guidance version, and the
// published result carries the approving round's full contract.
func TestFindingsCarryAcrossRoundsAndReviewers(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/findings"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first look"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"fix the race"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"rework review"}}`,
		`{"name":"cv_review","arguments":{"summary":"approve when ready"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `if [ "$n" = 1 ]; then echo x > f.txt
else grep -q fix f.txt || echo fix >> f.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"race fixed"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_wait","arguments":{"summary":"cannot judge yet","findings":[{"severity":"gap","title":"no runtime log"}]}}`,
		`{"name":"cv_changes","arguments":{"summary":"the handler races","findings":[{"severity":"blocker","title":"handler races on the cache"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"both addressed","findings":[{"id":"F2","severity":"blocker","title":"handler races on the cache","status":"resolved","basis":"re-ran the race test on the new candidate"},{"id":"F1","severity":"gap","title":"no runtime log","status":"resolved","basis":"the worker attached the log"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the addressed approval must publish: %+v %v", r, sink.kinds())
	}
	// The unaddressed approval must have been refused to the reviewer.
	if !sink.hasEvent("tool_error", "unresolved") {
		t.Fatal("an approval over open tracked findings must be refused to the reviewer", sink.kinds())
	}
	if n := modelTurns(&sink.memSink, "review"); n != 4 {
		t.Fatalf("the reviewer must restate the findings before approving: %d sessions", n)
	}
	// The re-review must see the tracked findings with their IDs.
	in3 := reviewerInput(t, review[0], 3)
	if !strings.Contains(in3, "F1") || !strings.Contains(in3, "no runtime log") || !strings.Contains(in3, "F2") || !strings.Contains(in3, "handler races") {
		t.Fatalf("the reviewer must see the tracked findings it judges: %s", in3)
	}
	rec := rounds(sink)
	if len(rec) != 3 {
		t.Fatalf("each formal conclusion is recorded once, got %d: %+v", len(rec), rec)
	}
	for i, rr := range rec {
		if rr.Round != i+1 {
			t.Fatalf("rounds are numbered by the program: %+v", rec)
		}
		if rr.Reviewer == "" || rr.Guidance == "" || rr.Member != "review" || rr.Digest != j.Digest && j.Digest != "" {
			t.Fatalf("the program binds identity, member, guidance version and version: %+v", rr)
		}
	}
	if rec[0].Decision != "wait" || len(rec[0].Findings) != 1 || rec[0].Findings[0].ID != "F1" {
		t.Fatalf("the first gap becomes tracked finding F1: %+v", rec[0])
	}
	if rec[1].Decision != "changes" || rec[1].Findings[0].ID != "F2" {
		t.Fatalf("the blocker becomes tracked finding F2: %+v", rec[1])
	}
	if rec[2].Decision != "approve" || rec[2].Findings[0].Status != "resolved" || rec[2].Findings[0].Basis == "" {
		t.Fatalf("the approval states each finding's fate with its basis: %+v", rec[2])
	}
	// The published result carries the approving round's contract.
	if r.Review.Round != 3 || r.Review.Reviewer == "" || r.Review.Guidance == "" || len(r.Review.Findings) != 2 {
		t.Fatalf("the delivery carries the full approving record: %+v", r.Review)
	}
	if !strings.Contains(r.Evidence, "both addressed") {
		t.Fatalf("the approval message stays in the evidence: %s", r.Evidence)
	}
	// The Lead must have seen the tracked findings too.
	if !sink.hasEvent("note", "reviewer changes: the handler races") {
		t.Fatal("the lead must see the decision", sink.kinds())
	}
}

// TestUnmentionedFindingStaysOpenOnApprove: an approval that ignores an open
// blocking finding is refused — a later round's silence never closes a
// finding, and it never becomes a silent approval either.
func TestUnmentionedFindingStaysOpenOnApprove(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/stays-open"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"summary":"second reviewer takes over"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"missing boundary check","findings":[{"severity":"blocker","title":"negative input accepted"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"looks fine to me"}}`,
		`{"name":"cv_approve","arguments":{"summary":"re-checked with the author: the caller rejects negative input","findings":[{"id":"F1","severity":"blocker","title":"negative input accepted","status":"overturned","basis":"the caller validates before the handler runs; verified in the worktree"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the overturning approval must publish: %+v %v", r, sink.kinds())
	}
	if !sink.hasEvent("tool_error", "F1") {
		t.Fatal("an approval that ignores an open blocker must name the finding", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 2 || rec[1].Decision != "approve" {
		t.Fatalf("the refusal is not a recorded round; the overturning approval is: %+v", rec)
	}
	f := rec[1].Findings[0]
	if f.ID != "F1" || f.Status != "overturned" || f.Basis == "" {
		t.Fatalf("overturning needs an explicit basis: %+v", f)
	}
	if r.Review.Findings[0].Status != "overturned" {
		t.Fatalf("the delivery keeps the overturn judgment: %+v", r.Review)
	}
}

// TestUnresolvedFindingBlocksNextReviewer: a new claim seeds its tracker
// from the Server-held history, so a changed reviewer still sees the other
// reviewer's findings, their basis, and what to re-check before approving.
// The program continues the round numbering across claims.
func TestUnresolvedFindingBlocksNextReviewer(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/next-claim"
	j.Digest = p.Digest(j.Issue)
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "export must stream", Head: "cafe000", Base: j.Base,
			Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Detail: "trigger: 10k rows", Status: "open"}}},
		{Round: 2, Decision: "wait", Message: "need the perf numbers", Head: "cafe000", Base: j.Base,
			Reviewer: "qa-eye", Guidance: "bb220002",
			Findings: []p.Finding{{ID: "F2", Severity: "gap", Title: "no perf evidence"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"streaming added and perf run attached","findings":[{"id":"F1","severity":"blocker","title":"export drops rows","status":"resolved","basis":"streamed the 10k fixture"},{"id":"F2","severity":"gap","title":"no perf evidence","status":"resolved","basis":"perf log attached to the artifacts"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the seeding approval must publish: %+v %v", r, sink.kinds())
	}
	if !sink.hasEvent("tool_error", "unresolved") {
		t.Fatal("the seeded open findings must gate the new reviewer's approval", sink.kinds())
	}
	in1 := reviewerInput(t, review[0], 1)
	for _, want := range []string{"F1", "export drops rows", "F2", "qa-eye", "need the perf numbers"} {
		if !strings.Contains(in1, want) {
			t.Fatalf("the new reviewer must inherit the findings and their origin: missing %q in %s", want, in1)
		}
	}
	inw := workerInput(t, worker[0], 1)
	if !strings.Contains(inw, "export drops rows") {
		t.Fatalf("the reworking worker must see the open blocker: %s", inw)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 3 {
		t.Fatalf("round numbering continues across claims: %+v", rec)
	}
	if r.Review.Round != 3 || len(r.Review.Findings) != 2 {
		t.Fatalf("the delivery continues the history: %+v", r.Review)
	}
}

// workerInput reads the n-th stdin payload a fake model received.
func workerInput(t *testing.T, script string, n int) string {
	t.Helper()
	return reviewerInput(t, script, n)
}

// TestReviewRoundPersistsBeforeRunEnds: a changes conclusion is recorded on
// the claim while the run continues, so an interrupted run never loses it —
// even when the run ends without a delivery. A failed record write is a
// visible gap, not a run killer: the Lead is told and the run continues.
func TestReviewRoundPersistsBeforeRunEnds(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/persist-midrun"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"needs error handling","findings":[{"severity":"blocker","title":"error path panics"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("nothing may publish over the open blocker: %+v", r)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Decision != "changes" || rec[0].Round != 1 {
		t.Fatalf("the conclusion must be recorded before the run ends: %+v", rec)
	}
}

// TestReviewRecordFailureIsVisibleNotFatal: when the record write fails the
// run must continue — the final result still carries the last conclusion —
// and the Lead must see the gap so it can be checked.
func TestReviewRecordFailureIsVisibleNotFatal(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/record-fails"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"needs error handling","findings":[{"severity":"blocker","title":"error path panics"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}, reviewErr: fmt.Errorf("decision ref unavailable")}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("a failed record write must not publish either: %+v", r)
	}
	if !sink.hasEvent("note", "could not be recorded") {
		t.Fatal("the gap must be visible to the lead", sink.kinds())
	}
}

// TestNonCodeObjectReviewRecord: a review may judge a non-code deliverable —
// a verification report published as a shared artifact. The record names the
// object; the program binds its content digest from the archive instead of
// trusting the model's transcription, and a stated digest that does not
// match the archived content is refused.
func TestNonCodeObjectReviewRecord(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/noncode"
	j.ArtifactDir = t.TempDir() // the Server always hands the shared archive
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"verify on the bench and publish the log"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa"],"summary":"review the verification report"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	// A small code change keeps the candidate submittable; the object this
	// review judges is the published verification report, not the diff.
	worker := fakeModelIn(t, bin, "qa", `echo bench > qa.txt && printf 'bench 10x, all green\n' > "$CV_ARTIFACT_DIR/bench-log.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"report published"}}`,
	})
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("bench 10x, all green\n")))
	review := fakeModelIn(t, bin, "review", `test -f "$d.in-1.md" || exit 0`, []string{
		fmt.Sprintf(`{"name":"cv_changes","arguments":{"summary":"the log lacks the error cases","object":"bench-log.md","object_digest":%q,"findings":[{"severity":"gap","title":"error cases not covered"}]}}`, digest[:len(digest)-4]+"beef"),
		`{"name":"cv_changes","arguments":{"summary":"the log lacks the error cases","object":"bench-log.md","findings":[{"severity":"gap","title":"error cases not covered"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if !sink.hasEvent("tool_error", "digest") {
		t.Fatal("a stated digest that contradicts the archived object must be refused", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Object != "bench-log.md" || rec[0].ObjectDigest != digest {
		t.Fatalf("the program binds the object's real content digest: %+v", rec)
	}
}

// TestSimpleApprovalStaysNatural: a plain approval with only a summary keeps
// working; the program still binds round, identity and version, and no
// findings machinery is forced onto a simple task.
func TestSimpleApprovalStaysNatural(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/simple"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the simple approval must publish: %+v %v", r, sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 1 || rec[0].Reviewer == "" || rec[0].Guidance == "" || len(rec[0].Findings) != 0 {
		t.Fatalf("a simple approval keeps its program-bound record: %+v", rec)
	}
	if r.Review.Round != 1 || r.Review.Message != "ok" {
		t.Fatalf("the delivered review stays natural: %+v", r.Review)
	}
}

// TestMalformedFindingsRefusedAtHandoff: a finding with an unknown severity,
// a resolution without basis, or a reference to an unknown tracker ID is
// refused to the reviewer at the tool boundary, before any record exists.
func TestMalformedFindingsRefusedAtHandoff(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/malformed"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_wait","arguments":{"summary":"x","findings":[{"severity":"catastrophic","title":"boom"}]}}`,
		`{"name":"cv_wait","arguments":{"summary":"x","findings":[{"severity":"gap","title":"boom","status":"resolved"}]}}`,
		`{"name":"cv_wait","arguments":{"summary":"x","findings":[{"severity":"gap","title":"boom","id":"F9"}]}}`,
		`{"name":"cv_wait","arguments":{"summary":"missing the perf numbers","findings":[{"severity":"gap","title":"no perf evidence"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("refused waits must not lead to a publish: %+v", r)
	}
	for _, bad := range []string{"severity", "basis", "unknown finding"} {
		if !sink.hasEvent("tool_error", bad) {
			t.Fatalf("the reviewer must be told why %q was refused: %v", bad, sink.kinds())
		}
	}
	if rec := rounds(sink); len(rec) != 1 {
		t.Fatalf("refused handoffs must not become records: %+v", rec)
	}
}

// TestCarryKeepsOriginalRoundRecord: a carried approval publishes the
// original approving round's record — the carry itself adds no new round.
func TestCarryKeepsOriginalRoundRecord(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/carry-record"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var sink *recSink
	sink = &recSink{memSink: memSink{repo: repo, onRead: func(n int) {
		if n == 3 {
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "how is it going?"})
		}
	}}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	r, e := Run(ctx, j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if e != nil || r.Status != "ready" {
		t.Fatalf("the carried round must publish: %v %+v %v", e, r, sink.kinds())
	}
	if n := modelTurns(&sink.memSink, "review"); n != 1 {
		t.Fatalf("a carry must not restart the review: %d sessions", n)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 1 {
		t.Fatalf("the carry repeats the original round's record: %+v", rec)
	}
	if r.Review.Round != 1 || r.Review.Message != "ok" {
		t.Fatalf("the published review is the original record: %+v", r.Review)
	}
}

// TestPartialResolutionStillBlocksApprove: a re-review may resolve some
// tracked findings and leave others open. The partial approval is refused
// naming exactly what is still unresolved; the partially fixed round can be
// returned for changes, and only an approval that answers the last open
// finding publishes.
func TestPartialResolutionStillBlocksApprove(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/partial"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"summary":"partial re-review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"two defects","findings":[{"severity":"blocker","title":"races on close"},{"severity":"blocker","title":"drops empty lines"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"half fixed","findings":[{"id":"F1","severity":"blocker","title":"races on close","status":"resolved","basis":"close now takes the lock; verified"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"both fixed now","findings":[{"id":"F1","severity":"blocker","title":"races on close","status":"resolved","basis":"restated: close takes the lock"},{"id":"F2","severity":"blocker","title":"drops empty lines","status":"resolved","basis":"kept and tested empty lines"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the complete approval must publish: %+v %v", r, sink.kinds())
	}
	// The partial approval is refused naming only what is still open.
	sink.mu.Lock()
	named := 0
	for _, e := range sink.events {
		if e.Kind == "tool_error" && strings.Contains(e.Text, "F2") && strings.Contains(e.Text, "drops empty lines") && !strings.Contains(e.Text, "F1") {
			named++
		}
	}
	sink.mu.Unlock()
	if named == 0 {
		t.Fatal("the partial approval must be refused naming exactly the still-open finding", sink.kinds())
	}
	// The refused partial approval recorded nothing: the round history has
	// only the changes and the completing approval.
	rec := rounds(sink)
	if len(rec) != 2 || rec[1].Decision != "approve" || len(rec[1].Findings) != 2 {
		t.Fatalf("the refused handoff records nothing; the completing approval restates every fate: %+v", rec)
	}
}

// TestApprovalCannotRestateOpenFinding: restating a tracked blocker as
// still open — or as a lesser severity — never answers it: the approval is
// refused at the handoff, and only an explicit resolution or overturn with
// this round's basis can stand.
func TestApprovalCannotRestateOpenFinding(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/restate"
	j.Digest = p.Digest(j.Issue)
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "export must stream", Head: "cafe000", Base: j.Base,
			Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "export drops rows", Status: "open"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"still broken","findings":[{"id":"F1","severity":"blocker","title":"export drops rows","status":"open"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"merely a suggestion now","findings":[{"id":"F1","severity":"suggestion","title":"export drops rows","status":"open"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"resolved for real","findings":[{"id":"F1","severity":"blocker","title":"export drops rows","status":"resolved","basis":"streamed the 10k fixture"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the resolution publishes: %+v %v", r, sink.kinds())
	}
	for _, refusal := range []string{"unresolved findings F1"} {
		if !sink.hasEvent("tool_error", refusal) {
			t.Fatalf("the restating approvals must be refused with %q: %v", refusal, sink.kinds())
		}
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 2 || rec[0].Findings[0].Status != "resolved" {
		t.Fatalf("only the answering approval is recorded: %+v", rec)
	}
}

// TestDuplicateFindingRefusedAtHandoff: stating the same tracked finding
// twice in one handoff is a conflict, refused before any record exists.
func TestDuplicateFindingRefusedAtHandoff(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/dup"
	j.Digest = p.Digest(j.Issue)
	j.Rounds = []p.Review{
		{Round: 1, Decision: "changes", Message: "two defects", Head: "cafe000", Base: j.Base,
			Reviewer: "builtin", Guidance: "aa110001",
			Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "races on close"}}},
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"conflicting fates","findings":[{"id":"F1","severity":"blocker","title":"races on close","status":"resolved","basis":"lock added"},{"id":"F1","severity":"blocker","title":"races on close","status":"open"}]}}`,
		`{"name":"cv_wait","arguments":{"summary":"cannot judge yet","findings":[{"severity":"gap","title":"no runtime log"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("a conflicting handoff must not publish: %+v", r)
	}
	if !sink.hasEvent("tool_error", "more than once") {
		t.Fatal("the duplicate statement must be refused", sink.kinds())
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Decision != "wait" || len(rec[0].Findings) != 1 || rec[0].Findings[0].ID != "F2" {
		t.Fatalf("the refused duplicate records nothing; the restated conclusion continues the tracker at F2: %+v", rec)
	}
}

// TestUnrecordedApprovalCannotPublish: when the approval's record write
// fails, the candidate is not published and the approval cannot be carried —
// the Lead sees the gap, and the next claim reads the Server's records back.
// No retry happens: the failed round's number is not consumed.
func TestUnrecordedApprovalCannotPublish(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/unrecorded"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}, reviewErr: fmt.Errorf("decision ref unavailable")}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("an unrecorded approval must not publish: %+v", r)
	}
	if !sink.hasEvent("note", "could not be recorded") || !sink.hasEvent("note", "cannot be carried") {
		t.Fatal("the lead must see why the approval cannot proceed", sink.kinds())
	}
	if rec := rounds(sink); len(rec) != 0 {
		t.Fatalf("the failed write recorded nothing: %+v", rec)
	}
	// The approving round consumed no history: the recorded reviewer turn is
	// the only one, and no record exists for the next claim to inherit.
	if n := modelTurns(&sink.memSink, "review"); n != 1 {
		t.Fatalf("the approval must not be silently retried: %d sessions", n)
	}
}

// TestLegacyHandoffStaysContextNotRound: an older Server hands over only the
// previous round's handoff facts. The new team reads them as context, never
// fabricating a recorded round: the numbering stays consecutive, so its own
// first conclusion is round 1.
func TestLegacyHandoffStaysContextNotRound(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/legacy-handoff"
	j.Handoff = &p.Handoff{
		Reason: "目标分支已推进，等待重新集成、测试和评审。", Digest: "deadbeef", Title: "add feature",
		Head: "cafe000", Base: j.Base, Decision: "approve", Message: "earlier reviewer approved the old candidate",
		Evidence: "checks passed on the old baseline",
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the run publishes: %+v %v", r, sink.kinds())
	}
	in := reviewerInput(t, review[0], 1)
	if !strings.Contains(in, "# Previous round") || !strings.Contains(in, "earlier reviewer approved the old candidate") {
		t.Fatalf("the reviewer reads the handoff as context: %s", in)
	}
	if strings.Contains(in, "# Review history") {
		t.Fatalf("a handoff alone must not become a recorded round: %s", in)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 1 {
		t.Fatalf("the new team's own conclusion is round 1: %+v", rec)
	}
	if r.Review.Round != 1 {
		t.Fatalf("the delivered review carries round 1: %+v", r.Review)
	}
}

// failFirstReview fails only the first record write, so a later conclusion
// of the same claim can still be recorded.
type failFirstReview struct {
	*recSink
	calls int
}

func (s *failFirstReview) RecordReview(ctx context.Context, r p.Review) error {
	s.calls++
	if s.calls == 1 {
		return fmt.Errorf("decision ref unavailable")
	}
	return s.recSink.RecordReview(ctx, r)
}

// TestHandoffRestateRefusals: at the tool boundary a restated severity never
// downgrades a tracked finding, a new finding enters the tracker open, a
// partial pass of an archived object is accepted over the candidate's open
// findings (it never publishes), and a full approval still answers for every
// open blocker.
func TestHandoffRestateRefusals(t *testing.T) {
	t.Parallel()
	rounds := []p.Review{{Round: 1, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g",
		Findings: []p.Finding{{ID: "F1", Severity: "blocker", Title: "races on close"}}}}
	tr := &team{rounds: rounds, members: map[string]*member{"qa": {id: "qa", archived: map[string]string{"report.md": "aa"}}}}
	approve := func(op *operation) error {
		op.Action = "approve"
		return tr.validateReviewHandoff(&member{id: "review", role: "reviewer"}, op)
	}
	if err := approve(&operation{Findings: []p.Finding{{ID: "F1", Severity: "suggestion", Title: "races on close", Status: "open"}}}); err == nil || !strings.Contains(err.Error(), "severity") {
		t.Fatalf("a restated severity is refused: %v", err)
	}
	if err := approve(&operation{Findings: []p.Finding{{Severity: "blocker", Title: "brand new", Status: "resolved", Basis: "b"}}}); err == nil || !strings.Contains(err.Error(), "enters the tracker open") {
		t.Fatalf("a new finding cannot arrive resolved: %v", err)
	}
	if err := approve(&operation{Object: "report.md", ObjectDigest: "aa"}); err != nil {
		t.Fatalf("a partial pass is not gated by the candidate's open findings: %v", err)
	}
	if err := approve(&operation{}); err == nil || !strings.Contains(err.Error(), "unresolved") {
		t.Fatalf("a full approval must answer the open blocker: %v", err)
	}
}

// TestObjectDigestLocksAtHandoff: the digest the program resolves when the
// tool accepts the handoff is locked into the operation, and the record is
// built only from exactly that content. A same-named object republished
// between acceptance and the record is refused — the review never silently
// rebinds new content — and an operation the tool never validated binds no
// object at all. The record binds the actual team member explicitly while
// Reviewer keeps the definition the judgment ran under.
func TestObjectDigestLocksAtHandoff(t *testing.T) {
	tr := &team{members: map[string]*member{"qa": {id: "qa", archived: map[string]string{"report.md": "aa"}}}}
	rev := &member{id: "review", role: "reviewer"}
	op := operation{Action: "approve", Summary: "the report holds", Object: "report.md"}
	if err := tr.validateReviewHandoff(rev, &op); err != nil {
		t.Fatalf("the accepted handoff resolves the archived digest: %v", err)
	}
	if op.lockedDigest != "aa" {
		t.Fatalf("tool acceptance locks the program-resolved digest: %q", op.lockedDigest)
	}
	rec, err := tr.buildReviewRecord(rev, op, "cand000", "approve")
	if err != nil || rec.ObjectDigest != "aa" || rec.Member != "review" || rec.Reviewer != "builtin" {
		t.Fatalf("the record binds the locked digest, the member and the definition: %+v %v", rec, err)
	}
	// A new version of the same name published before the record is built
	// is refused.
	tr.members["qa"].archived["report.md"] = "bb"
	if _, err := tr.buildReviewRecord(rev, op, "cand000", "approve"); err == nil || !strings.Contains(err.Error(), "changed after the handoff was accepted") {
		t.Fatalf("a republished object must not silently rebind the review: %v", err)
	}
	// An operation that never passed the tool boundary carries no lock.
	if _, err := tr.buildReviewRecord(rev, operation{Summary: "x", Object: "report.md"}, "cand000", "approve"); err == nil || !strings.Contains(err.Error(), "never accepted at the tool boundary") {
		t.Fatalf("an unvalidated handoff binds no object: %v", err)
	}
}

// TestPartialObjectApprovalNeverPublishes: while a code candidate is under
// review, an approval naming an archived object is recorded as a partial
// pass of that object — round, reviewer and guidance bound, the digest taken
// from the shared archive — and the run keeps going: the Lead is told the
// full candidate still needs a formal approval, nothing publishes, and the
// standing-approval binding stays empty.
func TestPartialObjectApprovalNeverPublishes(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/partial-object"
	j.ArtifactDir = t.TempDir()
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"qa","task":"bench it and publish the log"}]}}`,
		`{"name":"cv_review","arguments":{"integrate":["qa"],"summary":"review the bench report"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`,
	})
	worker := fakeModelIn(t, bin, "qa", `echo bench > bench.txt && printf 'bench 10x, all green\n' > "$CV_ARTIFACT_DIR/bench-log.md"`, []string{
		`{"name":"cv_done","arguments":{"summary":"report published"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f bench.txt || exit 15`, []string{
		`{"name":"cv_approve","arguments":{"summary":"the bench log holds","object":"bench-log.md"}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status == "ready" {
		t.Fatalf("a partial pass never publishes the candidate: %+v %v", r, sink.kinds())
	}
	want := fmt.Sprintf("%x", sha256.Sum256([]byte("bench 10x, all green\n")))
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Decision != "approve" || rec[0].Object != "bench-log.md" || rec[0].ObjectDigest != want {
		t.Fatalf("the partial pass is recorded with the archived digest: %+v", rec)
	}
	if !sink.hasEvent("note", "still needs a formal approval") {
		t.Fatal("the lead must hear that the candidate still needs a formal approval", sink.kinds())
	}
	sink.mu.Lock()
	for _, e := range sink.events {
		if e.Kind == "tool_error" {
			sink.mu.Unlock()
			t.Fatalf("the object handoff must be accepted: %s", e.Text)
		}
	}
	sink.mu.Unlock()
}

// TestApprovalAfterUnrecordedRoundInterrupts: when a changes conclusion
// fails to reach the Server, the run may go on — but an approval must not
// skip the unwritten blocker. The run ends with the diagnosis instead of
// publishing, nothing is recorded for the aborted approval, and the next
// claim reads the Server's records and reviews afresh.
func TestApprovalAfterUnrecordedRoundInterrupts(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/unrecorded-approve"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_review","arguments":{"summary":"rework review"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_changes","arguments":{"summary":"needs error handling","findings":[{"severity":"blocker","title":"error path panics"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"fixed for real"}}`,
	})
	inner := &recSink{memSink: memSink{repo: repo}}
	sink := &failFirstReview{recSink: inner}
	r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if err == nil || !strings.Contains(err.Error(), "must not skip") {
		t.Fatalf("the approval over an unwritten round must abort the run: %v %+v %v", err, r, sink.kinds())
	}
	if r.Status == "ready" {
		t.Fatalf("nothing may publish: %+v", r)
	}
	if !inner.hasEvent("note", "could not be recorded") {
		t.Fatal("the failed changes write stays a visible gap to the lead", sink.kinds())
	}
	if rec := rounds(inner); len(rec) != 0 {
		t.Fatalf("the aborted approval records nothing: %+v", rec)
	}
	if n := modelTurns(&inner.memSink, "review"); n != 2 {
		t.Fatalf("the second reviewer session happened before the abort: %d", n)
	}
}
