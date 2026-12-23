package team

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pendingProgressSink adds the PendingEvidenceReader seam to the progress
// sink so a Team test can observe the snapshot call and the flush result.
type pendingProgressSink struct {
	*progressSink
	mu     sync.Mutex
	calls  int
	items  []p.EvidenceItem
	err    error
	onCall func()
}

func (s *pendingProgressSink) PendingEvidence(context.Context) ([]p.EvidenceItem, error) {
	s.mu.Lock()
	s.calls++
	items := append([]p.EvidenceItem(nil), s.items...)
	err := s.err
	hook := s.onCall
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return items, err
}

func (s *pendingProgressSink) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// snapshotRecSink adds the PendingEvidenceReader seam to the recorded-review
// sink for tests whose approval must record a collected snapshot; recSink
// itself stays a producer without the seam, like a sink that skipped it.
type snapshotRecSink struct {
	*recSink
	pending []p.EvidenceItem
}

func (s *snapshotRecSink) PendingEvidence(context.Context) ([]p.EvidenceItem, error) {
	return append([]p.EvidenceItem{}, s.pending...), nil
}

func recoveryApproval(t *testing.T, job *p.Job, cand, base string) p.Review {
	t.Helper()
	feedback := p.HumanFeedbackDigest(job.Issue.ID, nil)
	if job.FeedbackHuman == "" {
		job.FeedbackHuman = feedback
	}
	rec := p.Review{
		Decision: "approve", Message: "reviewed the unchanged candidate", Round: 1,
		Head: cand, Base: base, Digest: job.Digest,
		Reviewer: "builtin", Guidance: "g1", Member: "review",
		Evidence: "checked the candidate",
		Basis: &p.ReviewBasis{
			FeedbackHuman: job.FeedbackHuman,
			Checks:        p.CheckSet(job.Project.Checks),
			Pending:       []p.EvidenceItem{},
		},
	}
	if err := rec.Validate(); err != nil {
		t.Fatalf("recovery approval fixture invalid: %v", err)
	}
	return rec
}

func TestApprovalRecordsVerifiableBasisAndPendingSnapshot(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch = base, p.Digest(job.Issue), "clickvibe/basis-snapshot"
	job.Claim = "claim-basis"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}],"spec":"plan one"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo feature > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"implemented"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f feature.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"matches the plan"}}`,
	})
	records := &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	sink := &snapshotRecSink{recSink: records}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v kinds=%v", err, res, sink.kinds())
	}
	recs := rounds(records)
	if len(recs) != 1 || recs[0].Basis == nil {
		t.Fatalf("approval did not record its basis: %+v", recs)
	}
	basis := recs[0].Basis
	if basis.Spec != "plan one" || basis.SpecDigest != job.Digest {
		t.Fatalf("basis plan pairing wrong: %+v", basis)
	}
	if want := p.CheckSet(job.Project.Checks); basis.Checks != want {
		t.Fatalf("basis checks = %q, want protocol.CheckSet %q", basis.Checks, want)
	}
	if want := p.HumanFeedbackDigest(job.Issue.ID, nil); basis.FeedbackHuman != want {
		t.Fatalf("basis feedback = %q, want %q", basis.FeedbackHuman, want)
	}
	if len(basis.WorkerEvidence) == 0 || !strings.Contains(strings.Join(basis.WorkerEvidence, "\n"), "worker w") {
		t.Fatalf("basis omitted verified worker evidence: %+v", basis.WorkerEvidence)
	}
	if basis.Pending == nil {
		t.Fatal("a collected pending snapshot must be non-nil")
	}
	// The reviewer launch summary event logged by the journal must be the
	// exact review-evidence anchor recorded in the approval's checklist.
	refs := map[string]bool{}
	for _, it := range basis.Pending {
		if it.Kind == p.EvidenceKindReview {
			refs[it.Event] = true
		}
	}
	found := false
	for _, e := range eventsOfKind(t, &records.memSink, p.JournalKind) {
		if e.Agent != "review" {
			continue
		}
		if refs[p.ArchiveEventID(job.Claim, e.ID)] {
			found = true
		}
	}
	if !found {
		t.Fatalf("basis pending lacks the reviewer launch summary anchor: pending=%+v events=%v", basis.Pending, sink.kinds())
	}
}

func TestApprovalPendingBindsFormalConclusionToolSummary(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch, job.Claim = base, p.Digest(job.Issue), "clickvibe/conclusion-tool-pending", "claim-conclusion-tool"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}],"spec":"plan one"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo feature > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"implemented"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f feature.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"matches the plan"}}`,
	})
	records := &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	sink := &snapshotRecSink{recSink: records}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v kinds=%v", err, res, sink.kinds())
	}
	recs := rounds(records)
	if len(recs) != 1 || recs[0].Basis == nil || recs[0].Basis.Pending == nil {
		t.Fatalf("approval did not record a collected basis: %+v", recs)
	}
	anchors := map[string]p.EvidenceItem{}
	for _, it := range recs[0].Basis.Pending {
		anchors[it.Event] = it
	}
	var conclEvent p.Event
	var conclSummary p.JournalSummary
	foundConcl := false
	otherToolAnchors := map[string]bool{}
	for _, e := range eventsOfKind(t, &records.memSink, p.JournalKind) {
		var js p.JournalSummary
		if err := json.Unmarshal([]byte(e.Text), &js); err != nil {
			t.Fatalf("journal summary %s: %v", e.ID, err)
		}
		if js.Kind != EvidenceTool {
			continue
		}
		anchor := p.ArchiveEventID(job.Claim, e.ID)
		if e.Agent == "review" && js.Role == "reviewer" && js.Outcome == "ok" {
			if foundConcl {
				t.Fatalf("multiple reviewer conclusion tool summaries: %s and %s", conclEvent.ID, e.ID)
			}
			conclEvent, conclSummary, foundConcl = e, js, true
			continue
		}
		otherToolAnchors[anchor] = true
	}
	if !foundConcl {
		t.Fatalf("the formal approval tool record emitted no journal summary: kinds=%v", sink.kinds())
	}
	if want := evidenceEventID(EvidenceTool, metaIdent(conclSummary), "summary"); conclEvent.ID != want {
		t.Fatalf("conclusion tool summary ID = %s, want deterministic %s", conclEvent.ID, want)
	}
	files := map[string]bool{}
	for _, en := range conclSummary.Files {
		files[en.Rel] = true
	}
	for _, rel := range []string{"bodies/arguments.json", "bodies/result.txt", p.JournalMetaName} {
		if !files[rel] {
			t.Fatalf("conclusion tool summary omits %s: %+v", rel, conclSummary.Files)
		}
	}
	anchor := p.ArchiveEventID(job.Claim, conclEvent.ID)
	it, ok := anchors[anchor]
	if !ok || it.Kind != p.EvidenceKindReview {
		t.Fatalf("approval basis pending lacks the formal conclusion tool summary anchor %s: %+v", anchor, recs[0].Basis.Pending)
	}
	lid := metaIdent(conclSummary)
	for _, en := range conclSummary.Files {
		origAnchor := p.ArchiveEventID(job.Claim, evidenceEventID(EvidenceTool, lid, en.Rel))
		if _, bad := anchors[origAnchor]; bad {
			t.Fatalf("approval basis bound the original %s instead of its journal summary", en.Rel)
		}
	}
	for other := range otherToolAnchors {
		if _, bad := anchors[other]; bad {
			t.Fatalf("approval basis bound an unrelated tool summary %s", other)
		}
	}
}

func TestApprovalBasisSkipsConclusionToolItemWithoutJournal(t *testing.T) {
	job := baseJob(t.TempDir())
	job.Issue.ID = "I-no-journal"
	job.Claim = "claim-no-journal"
	// launchRecorder implements only the launch half, not the evidence
	// journal: no tool record or summary can be emitted in this team.
	tm := &team{
		job:           job,
		sink:          &snapshotRecSink{recSink: &recSink{}},
		feedbackHuman: p.HumanFeedbackDigest(job.Issue.ID, nil),
		launch:        &launchRecorder{},
	}
	concl := EvidenceIdent{Kind: EvidenceTool, Session: "sess", Member: "review", Role: "reviewer", Seq: 1}
	basis, err := tm.approvalBasis(context.Background(), "", concl)
	if err != nil {
		t.Fatalf("approval basis without journal: %v", err)
	}
	if basis == nil || basis.Pending == nil {
		t.Fatalf("collected snapshot without journal must stay collected: %+v", basis)
	}
	if len(basis.Pending) != 0 {
		t.Fatalf("no-journal run must not bind a conclusion tool summary: %+v", basis.Pending)
	}
	if got := conclusionToolItems(job.Claim, EvidenceIdent{}); len(got) != 0 {
		t.Fatalf("an unissued conclusion call must bind nothing: %+v", got)
	}
}

func TestApprovalBasisWithoutPendingReaderLeavesSnapshotUncollected(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch = base, p.Digest(job.Issue), "clickvibe/no-pending-reader"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo feature > feature.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"implemented"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f feature.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"matches the plan"}}`,
	})
	// recSink has no PendingEvidenceReader; the reviewer launch identities
	// exist, but that alone must not produce a collected snapshot.
	sink := &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v kinds=%v", err, res, sink.kinds())
	}
	recs := rounds(sink)
	if len(recs) != 1 || recs[0].Basis == nil {
		t.Fatalf("approval did not record its basis: %+v", recs)
	}
	if recs[0].Basis.Pending != nil {
		t.Fatalf("uncollected snapshot was disguised as collected: pending=%+v", recs[0].Basis.Pending)
	}
}

func TestApprovalBasisBindsHandledFeedbackAfterClaim(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch = base, p.Digest(job.Issue), "clickvibe/handled-feedback"
	job.FeedbackHuman = p.HumanFeedbackDigest(job.Issue.ID, nil) // claim-time: no feedback yet
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo ok > f.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"done"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f f.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var sink *recSink
	sink = &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	// A human comment arrives after the claim and before the review; the
	// Lead sees it on its next turn, so the approval binds the thread it
	// actually judged, not only the stale claim-time digest.
	sink.onRead = func(n int) {
		if n == 2 {
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-1", Role: "user", Author: "pm", Text: "please free disk space"})
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("Run: %v %+v", err, res)
	}
	recs := rounds(sink)
	if len(recs) != 1 || recs[0].Basis == nil {
		t.Fatalf("missing approval basis: %+v", recs)
	}
	want := p.HumanFeedbackDigest(job.Issue.ID, []p.Comment{{ID: "c-user-1", Role: "user", Author: "pm", Text: "please free disk space"}})
	if recs[0].Basis.FeedbackHuman != want {
		t.Fatalf("basis feedback = %q, want handled-thread digest %q (claim-time was %q)", recs[0].Basis.FeedbackHuman, want, job.FeedbackHuman)
	}
}

func TestRecoveryReusesApprovalFromSavedProgressWithoutReviewer(t *testing.T) {
	repo, _, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	job.Rounds = []p.Review{recoveryApproval(t, &job, cand, base)}
	job.Recovery = &p.DeliveryRecovery{Head: cand}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})

	res, err := Run(t.Context(), job, p.Models{}, dir, sink)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Status != "ready" || res.Head != cand {
		t.Fatalf("expected ready reuse of the approved candidate, got %+v", res)
	}
	if res.Review.Round != 1 || res.Review.Message != "reviewed the unchanged candidate" || res.Review.Basis == nil {
		t.Fatalf("recovered result must carry the original approving round unchanged: %+v", res.Review)
	}
	if len(sink.reviewRounds) != 0 {
		t.Fatalf("recovery must not record a new review round: %+v", sink.reviewRounds)
	}
	if events := eventsOfKind(t, sink.memSink, "model_in"); len(events) != 0 {
		t.Fatalf("recovery must not invoke Lead/Reviewer models: %+v", events)
	}
	if !hasPublish(sink.memSink) {
		t.Fatalf("recovered delivery must publish the restored candidate branch: %v", sink.kinds())
	}
	got := strings.TrimSpace(privateGitTestRun(t, repo, "rev-parse", "refs/heads/"+job.Branch))
	if got != cand {
		t.Fatalf("published branch = %s, want %s", got, cand)
	}
	for _, want := range []string{"reviewed the unchanged candidate", "candidate " + cand, "check 0 passed", "feature.txt"} {
		if !strings.Contains(res.Evidence, want) {
			t.Errorf("recovered evidence missing %q: %s", want, res.Evidence)
		}
	}
}

func TestRecoveryChangedFeedbackLetsLeadCarryWithoutRerun(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	job.Rounds = []p.Review{recoveryApproval(t, &job, cand, base)}
	job.Recovery = &p.DeliveryRecovery{Head: cand, FeedbackChanged: true}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	// The comment is an environment notice; the Lead judges it unchanged.
	sink.comments = []p.Comment{{ID: "c-user-1", Role: "user", Author: "pm", Text: "freed disk space, continue"}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	// Allow time to restore the candidate and create the Lead checkout before the model turn.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" || res.Head != cand {
		t.Fatalf("lead carry recovery: %v (context: %v) %+v events=%+v", err, ctx.Err(), res, sink.events)
	}
	if n := modelTurns(sink.memSink, "review"); n != 0 {
		t.Fatalf("carry must not invoke the Reviewer: %d reviewer sessions", n)
	}
	if n := countEvents(sink.memSink, "check", "passed"); n != 0 {
		t.Fatalf("carry must reuse passed checks without rerunning: %d check rounds", n)
	}
	if len(sink.reviewRounds) != 0 {
		t.Fatalf("carry must not add a round: %+v", sink.reviewRounds)
	}
	if !sink.hasEvent("note", "human feedback changed") || !sink.hasEvent("note", "Carried the standing approval") {
		t.Fatalf("Lead did not receive the recovery/feedback decision facts: %v", sink.kinds())
	}
	if res.Review.Round != 1 || !strings.Contains(res.Evidence, "reviewed the unchanged candidate") {
		t.Fatalf("carried result lost the approving round: %+v evidence=%s", res.Review, res.Evidence)
	}
}

func TestRecoveryFeedbackChangedFreshReviewRunsReviewer(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	job.Rounds = []p.Review{recoveryApproval(t, &job, cand, base)}
	job.Recovery = &p.DeliveryRecovery{Head: cand, FeedbackChanged: true}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	sink.comments = []p.Comment{{ID: "c-user-1", Role: "user", Author: "pm", Text: "also add a test"}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"summary":"fresh review under the new request"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f feature.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"checked under the new request"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" || res.Head != cand {
		t.Fatalf("fresh review after changed feedback: %v %+v", err, res)
	}
	if n := modelTurns(sink.memSink, "review"); n != 1 {
		t.Fatalf("a fresh review must invoke the Reviewer once: %d", n)
	}
	if len(sink.reviewRounds) != 1 || sink.reviewRounds[0].Round != 2 {
		t.Fatalf("fresh review must record its own round 2: %+v", sink.reviewRounds)
	}
	if res.Review.Round != 2 || res.Review.Message != "checked under the new request" {
		t.Fatalf("result must bind the fresh approval: %+v", res.Review)
	}
	// The checks had already passed on the unchanged candidate.
	if n := countEvents(sink.memSink, "check", "passed"); n != 0 {
		t.Fatalf("unchanged candidate checks should be reused, ran %d", n)
	}
}

func TestRecoveryMissingEvidenceFailsWithoutReviewOrPublish(t *testing.T) {
	repo, _, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	rec := recoveryApproval(t, &job, cand, base)
	missing := p.EvidenceItem{
		Event: p.ArchiveEventID(job.Claim, "jrnl-missing-summary"),
		Kind:  p.EvidenceKindReview,
		Note:  "reviewer launch journal summary not archived",
	}
	rec.Basis.Pending = []p.EvidenceItem{missing}
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand, Missing: []p.EvidenceItem{missing}}
	job, baseSink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	sink := &pendingProgressSink{progressSink: baseSink}

	res, err := Run(t.Context(), job, p.Models{}, dir, sink)
	if err != nil {
		t.Fatalf("missing delivery evidence must return a failed result, not a run error: %v", err)
	}
	if res.Status != "failed" {
		t.Fatalf("missing evidence must fail delivery: %+v", res)
	}
	if res.RetryAt.IsZero() || !res.RetryAt.After(time.Now().Add(-time.Second)) {
		t.Fatalf("recovery failure needs a near-term RetryAt for the Server backoff: %+v", res.RetryAt)
	}
	for _, want := range []string{missing.Event, missing.Note, "approval", "cannot be delivered", "no new review"} {
		if !strings.Contains(res.Summary, want) {
			t.Errorf("failed recovery summary missing %q: %s", want, res.Summary)
		}
	}
	if sink.callCount() != 1 {
		t.Fatalf("recovery should trigger the pending-evidence flush once, got %d", sink.callCount())
	}
	if hasPublish(baseSink.memSink) {
		t.Fatalf("missing evidence must not publish: %v", baseSink.kinds())
	}
	if len(baseSink.reviewRounds) != 0 {
		t.Fatalf("missing evidence must not add a review round: %+v", baseSink.reviewRounds)
	}
	if len(eventsOfKind(t, baseSink.memSink, "model_in")) != 0 {
		t.Fatalf("missing evidence must not invoke a model/reviewer: %v", baseSink.kinds())
	}
}

func TestRecoveryRejectsChangedProgressAndBasis(t *testing.T) {
	t.Run("progress newer than approval", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := reclaimJob(repo, base)
		reviewed := commitFiles(t, repo, base, "reviewed", map[string]string{"feature.txt": "reviewed\n"})
		newer := commitFiles(t, repo, reviewed, "unreviewed progress", map[string]string{"later.txt": "unreviewed\n"})
		job.Rounds = []p.Review{recoveryApproval(t, &job, reviewed, base)}
		job.Recovery = &p.DeliveryRecovery{Head: reviewed}
		job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
			Start: base, Base: base, Candidate: newer, Digest: job.Digest,
		})
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_needs_input","arguments":{"summary":"unreviewed progress needs your decision"}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		assertAsked(t, sink.memSink, res, err, "unreviewed progress needs your decision")
		if hasPublish(sink.memSink) {
			t.Fatalf("unreviewed progress was published under the old approval: %v", sink.kinds())
		}
		if !sink.hasEvent("note", "restored candidate") {
			t.Fatalf("Lead did not receive the candidate mismatch diagnosis: %v", sink.kinds())
		}
	})
	t.Run("check set changed", func(t *testing.T) {
		repo, bin, dir := progressTeamFixture(t)
		base := headSHA(t, repo)
		job := reclaimJob(repo, base)
		cand := commitFiles(t, repo, base, "reviewed", map[string]string{"feature.txt": "reviewed\n"})
		rec := recoveryApproval(t, &job, cand, base)
		job.Rounds = []p.Review{rec}
		job.Recovery = &p.DeliveryRecovery{Head: cand}
		job.Project.Checks = [][]string{{"sh", "-c", "exit 0"}, {"sh", "-c", "test -f feature.txt"}}
		job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
			Start: base, Base: base, Candidate: cand, Digest: job.Digest,
		})
		lead := fakeModelIn(t, bin, "lead", "", []string{
			`{"name":"cv_needs_input","arguments":{"summary":"check set changed"}}`,
		})
		res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
		assertAsked(t, sink.memSink, res, err, "check set changed")
		if hasPublish(sink.memSink) {
			t.Fatalf("changed check set reused the old approval: %v", sink.kinds())
		}
		if !sink.hasEvent("note", "configured check set changed") {
			t.Fatalf("Lead did not receive the check-set mismatch diagnosis: %v", sink.kinds())
		}
	})
}

func TestRecoveryRejectsLegacyApprovalWithoutBasis(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed", map[string]string{"feature.txt": "reviewed\n"})
	rec := recoveryApproval(t, &job, cand, base)
	rec.Basis = nil // legacy approval: cannot prove its review basis
	job.FeedbackHuman = p.HumanFeedbackDigest(job.Issue.ID, nil)
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"legacy approval needs fresh review"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	assertAsked(t, sink.memSink, res, err, "legacy approval needs fresh review")
	if hasPublish(sink.memSink) {
		t.Fatalf("legacy approval without basis was reused: %v", sink.kinds())
	}
	if !sink.hasEvent("note", "verifiable review basis") {
		t.Fatalf("Lead did not receive the legacy-approval diagnosis: %v", sink.kinds())
	}
}

func TestRecoveryRejectsApprovalWithoutCollectedSnapshot(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed", map[string]string{"feature.txt": "reviewed\n"})
	rec := recoveryApproval(t, &job, cand, base)
	rec.Basis.Pending = nil // no PendingEvidenceReader collected a snapshot
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_needs_input","arguments":{"summary":"uncollected approval needs fresh review"}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	assertAsked(t, sink.memSink, res, err, "uncollected approval needs fresh review")
	if hasPublish(sink.memSink) {
		t.Fatalf("approval without a collected snapshot was reused: %v", sink.kinds())
	}
	if !sink.hasEvent("note", "mandatory-evidence snapshot is not verifiable") {
		t.Fatalf("Lead did not receive the uncollected-snapshot diagnosis: %v", sink.kinds())
	}
}

func TestRecoveryMissingWithEmptyLocalPendingStillFails(t *testing.T) {
	repo, _, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed", map[string]string{"feature.txt": "reviewed\n"})
	rec := recoveryApproval(t, &job, cand, base)
	missing := p.EvidenceItem{
		Event: p.ArchiveEventID(job.Claim, "jrnl-old-claim-summary"),
		Kind:  p.EvidenceKindReview,
		Note:  "old claim summary missing",
	}
	rec.Basis.Pending = []p.EvidenceItem{missing}
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand, Missing: []p.EvidenceItem{missing}}
	job, baseSink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	// New claim's local pending queue is empty; that proves nothing about
	// the old claim's missing archive.
	sink := &pendingProgressSink{progressSink: baseSink, items: nil}
	res, err := Run(t.Context(), job, p.Models{}, dir, sink)
	if err != nil || res.Status != "failed" || res.RetryAt.IsZero() {
		t.Fatalf("empty local pending must not clear the Server-named gap: %v %+v", err, res)
	}
	if sink.callCount() != 1 {
		t.Fatalf("pending flush call count = %d, want 1", sink.callCount())
	}
	if hasPublish(baseSink.memSink) {
		t.Fatalf("empty local pending allowed delivery: %v", baseSink.kinds())
	}
}

func TestRecoveryFeedbackChangedWithMissingEvidenceCarryFails(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	rec := recoveryApproval(t, &job, cand, base)
	missing := p.EvidenceItem{
		Event:  p.ArchiveEventID(job.Claim, "jrnl-missing-summary"),
		Kind:   p.OriginalKind,
		Digest: p.ArchiveEventID(job.Claim, "content-digest"),
		Note:   "original reviewer stream not archived",
	}
	rec.Basis.Pending = []p.EvidenceItem{missing}
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand, Missing: []p.EvidenceItem{missing}, FeedbackChanged: true}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	sink.comments = []p.Comment{{ID: "c-user-1", Role: "user", Author: "pm", Text: "freed disk space, continue"}}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil {
		t.Fatalf("carry over missing evidence must return a failed result: %v", err)
	}
	if res.Status != "failed" || res.RetryAt.IsZero() {
		t.Fatalf("carry with missing evidence must fail with RetryAt, got %+v", res)
	}
	for _, want := range []string{missing.Event, missing.Digest, missing.Note, "approval", "cannot be delivered"} {
		if !strings.Contains(res.Summary, want) {
			t.Errorf("failed carry summary missing %q: %s", want, res.Summary)
		}
	}
	if hasPublish(sink.memSink) {
		t.Fatalf("carry over missing evidence published: %v", sink.kinds())
	}
	if len(sink.reviewRounds) != 0 || modelTurns(sink.memSink, "review") != 0 {
		t.Fatalf("carry over missing evidence must not review: rounds=%+v reviewer=%d", sink.reviewRounds, modelTurns(sink.memSink, "review"))
	}
	if !sink.hasEvent("note", "human feedback changed") {
		t.Fatalf("Lead did not get the feedback decision context: %v", sink.kinds())
	}
}

func TestRecoveryDetectsAllFeedbackDeleted(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := reclaimJob(repo, base)
	cand := commitFiles(t, repo, base, "reviewed candidate", map[string]string{"feature.txt": "reviewed\n"})
	initial := []p.Comment{{ID: "c-user-1", Role: "user", Author: "pm", Text: "freed disk space, continue"}}
	job.FeedbackHuman = p.HumanFeedbackDigest(job.Issue.ID, initial)
	rec := recoveryApproval(t, &job, cand, base)
	job.Rounds = []p.Review{rec}
	job.Recovery = &p.DeliveryRecovery{Head: cand}
	job, sink := reclaimInput(t, repo, job, p.ProgressCommitMeta{
		Start: base, Base: base, Candidate: cand, Digest: job.Digest,
	})
	// The comment thread existed at claim time, then every comment was
	// deleted before recovery reads the channel.
	sink.comments = append([]p.Comment(nil), initial...)
	cleared := false
	sink.onRead = func(int) {
		if !cleared {
			sink.comments = nil
			cleared = true
		}
	}
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_review","arguments":{"carry":true}}`,
	})
	res, err := Run(t.Context(), job, p.Models{Lead: lead, TimeoutSeconds: 30}, dir, sink)
	if err != nil || res.Status != "ready" || res.Head != cand {
		t.Fatalf("deleted feedback judged by Lead: %v %+v", err, res)
	}
	if !sink.hasEvent("note", "human feedback changed") {
		t.Fatalf("deleting all feedback did not reach the Lead as a change: %v", sink.kinds())
	}
	if n := modelTurns(sink.memSink, "lead"); n != 1 {
		t.Fatalf("Lead must judge the deletion before reuse, got %d Lead turns", n)
	}
	if len(sink.reviewRounds) != 0 {
		t.Fatalf("Lead carry must not add a review round: %+v", sink.reviewRounds)
	}
	if !sink.hasEvent("note", "Carried the standing approval") {
		t.Fatalf("Lead carry did not publish the standing approval: %v", sink.kinds())
	}
}

func TestApprovalBasisExcludesUnreadFeedbackArrivingDuringReview(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch = base, p.Digest(job.Issue), "clickvibe/unread-feedback"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unseen feedback held delivery"}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo ok > f.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"done"}}`,
	})
	reviewer := fakeModelIn(t, bin, "review", "test -f f.txt", []string{
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
	})
	var sink *recSink
	sink = &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	sink.onRead = func(n int) {
		if n == 3 { // the approve gate reads comments after the record is fixed
			sink.comments = append(sink.comments, p.Comment{ID: "c-user-late", Role: "user", Author: "pm", Text: "please also add a test"})
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, TimeoutSeconds: 30}, dir, sink)
	if !errors.Is(err, context.Canceled) || res.Status != "" {
		t.Fatalf("unread feedback should hold delivery until the Lead asks: %v %+v", err, res)
	}
	if hasPublish(&sink.memSink) {
		t.Fatalf("unread feedback arriving during review allowed publication: %v", sink.kinds())
	}
	question := false
	for _, c := range sink.comments {
		if c.NeedsInput && c.Text == "unseen feedback held delivery" {
			question = true
		}
	}
	if !question {
		t.Fatalf("Lead did not get to handle the unread feedback: %+v", sink.comments)
	}
	recs := rounds(sink)
	if len(recs) != 1 || recs[0].Basis == nil {
		t.Fatalf("approval basis missing: %+v", recs)
	}
	want := p.HumanFeedbackDigest(job.Issue.ID, nil)
	if recs[0].Basis.FeedbackHuman != want {
		t.Fatalf("unread feedback leaked into the approval basis: got %q, want handled-thread digest %q", recs[0].Basis.FeedbackHuman, want)
	}
}

func TestApprovalPendingCoversParallelReviewerLaunches(t *testing.T) {
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	job := baseJob(repo)
	job.Base, job.Digest, job.Branch, job.Claim = base, p.Digest(job.Issue), "clickvibe/parallel-pending", "claim-par"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"reviewers":[{"id":"r1","specialist":"s1"},{"id":"r2","specialist":"s2"}]}}`,
	})
	worker := fakeModelIn(t, bin, "w", "echo hi > hi.txt", []string{
		`{"name":"cv_done","arguments":{"summary":"done"}}`,
	})
	s1 := fakeModelIn(t, bin, "s1", "test -f hi.txt", []string{`{"name":"cv_approve","arguments":{"summary":"r1 ok"}}`})
	s2 := fakeModelIn(t, bin, "s2", "test -f hi.txt", []string{`{"name":"cv_approve","arguments":{"summary":"r2 ok"}}`})
	models := p.Models{
		Lead: lead, Worker: worker, MaxWorkers: 2, TimeoutSeconds: 30,
		Specialists: []p.Specialist{
			{ID: "s1", Model: s1},
			{ID: "s2", Model: s2},
		},
	}
	records := &recSink{memSink: memSink{repo: repo, artifactRoot: t.TempDir()}}
	sink := &snapshotRecSink{recSink: records}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	res, err := Run(ctx, job, models, dir, sink)
	if err != nil || res.Status != "ready" {
		t.Fatalf("parallel review run: %v %+v kinds=%v", err, res, sink.kinds())
	}
	recs := rounds(records)
	if len(recs) == 0 {
		t.Fatal("no approvals recorded")
	}
	// Every approval's pending checklist covers both reviewer launches; the
	// latest approval is the one recovery reuses.
	var got map[string]bool
	for _, r := range recs {
		if r.Decision != "approve" || r.Basis == nil {
			continue
		}
		refs := map[string]bool{}
		for _, it := range r.Basis.Pending {
			if it.Kind == p.EvidenceKindReview {
				refs[it.Event] = true
			}
		}
		for _, member := range []string{"r1", "r2"} {
			found := false
			for _, e := range eventsOfKind(t, &records.memSink, p.JournalKind) {
				if e.Agent == member && refs[p.ArchiveEventID(job.Claim, e.ID)] {
					found = true
				}
			}
			if !found {
				t.Fatalf("approval round %d pending lacks %s launch summary: %+v events=%v", r.Round, member, r.Basis.Pending, sink.kinds())
			}
		}
		if r.Round == recs[len(recs)-1].Round {
			got = refs
		}
	}
	if len(got) < 2 {
		t.Fatalf("latest approval does not cover both reviewer launches: %v", got)
	}
}

// journalSummaryOrder returns the event kinds in order and the IDs of the
// JournalKind summaries recorded in the sink.
func journalSummaryEvents(s *memSink) ([]string, []p.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var kinds []string
	var summaries []p.Event
	for _, e := range s.events {
		kinds = append(kinds, e.Kind)
		if e.Kind == p.JournalKind {
			summaries = append(summaries, e)
		}
	}
	return kinds, summaries
}

func TestJournalRecoveryLogsSummaryBeforeOriginalsAndRetriesStable(t *testing.T) {
	t.Run("interrupted launch salvage", func(t *testing.T) {
		tm, sink, dir := journalTeam(t)
		_ = dir
		j := &durableJournal{t: tm}
		id := ident(31, 1)
		if err := j.SpoolBegin(id); err != nil {
			t.Fatal(err)
		}
		if err := j.SpoolFragment(id, "bodies/input.txt", []byte("partial prompt\n")); err != nil {
			t.Fatal(err)
		}
		sink.artifactErr = errors.New("original store temporarily unavailable")
		newDurableJournal(tm)
		kinds, summaries := journalSummaryEvents(sink)
		if len(summaries) != 1 || len(kinds) == 0 || kinds[0] != p.JournalKind {
			t.Fatalf("failed handoff must log the summary before any original: kinds=%v summaries=%d", kinds, len(summaries))
		}
		if summaries[0].ID != journalEventID(id, "summary") {
			t.Fatalf("salvage summary ID = %s, want deterministic %s", summaries[0].ID, journalEventID(id, "summary"))
		}
		for _, k := range kinds {
			if k == p.OriginalKind {
				t.Fatalf("original logged while handoff failed: %v", kinds)
			}
		}
		sink.artifactErr = nil
		newDurableJournal(tm)
		kinds, summaries = journalSummaryEvents(sink)
		if len(summaries) != 2 || summaries[0].ID != summaries[1].ID {
			t.Fatalf("retry must re-log the same deterministic summary ID: %+v", summaries)
		}
		lastSummary := -1
		firstOriginal := -1
		for i, e := range sink.events {
			if e.Kind == p.JournalKind && e.ID == summaries[0].ID {
				lastSummary = i
			}
			if e.Kind == p.OriginalKind && firstOriginal < 0 {
				firstOriginal = i
			}
		}
		if lastSummary < 0 || firstOriginal < 0 || lastSummary > firstOriginal {
			t.Fatalf("retry must deliver the summary before its originals: kinds=%v", kinds)
		}
	})
	t.Run("complete record settle", func(t *testing.T) {
		tm, sink, dir := journalTeam(t)
		id := ident(32, 1)
		sp := filepath.Join(dir, p.JournalRoot, dirName(id))
		if err := os.MkdirAll(filepath.Join(sp, "bodies"), 0o700); err != nil {
			t.Fatal(err)
		}
		meta := p.JournalSummary{
			Version: 1, Session: tm.session, Member: "api", Role: "worker",
			Delegation: 1, Launch: 1, Attempt: 1, Instance: "inst", Outcome: LaunchOK,
		}
		if err := os.WriteFile(filepath.Join(sp, p.JournalMetaName), mustJSON(t, meta), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sp, "bodies", "input.txt"), []byte("complete prompt\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		sink.artifactErr = errors.New("original store temporarily unavailable")
		newDurableJournal(tm)
		kinds, summaries := journalSummaryEvents(sink)
		if len(summaries) != 1 || len(kinds) == 0 || kinds[0] != p.JournalKind {
			t.Fatalf("settle must log summary before originals: kinds=%v summaries=%d", kinds, len(summaries))
		}
		var js p.JournalSummary
		if err := json.Unmarshal([]byte(summaries[0].Text), &js); err != nil {
			t.Fatal(err)
		}
		hasMeta := false
		for _, en := range js.Files {
			if en.Rel == p.JournalMetaName {
				hasMeta = true
			}
		}
		if !hasMeta {
			t.Fatalf("settle summary must include the metadata original: %+v", js.Files)
		}
		firstID := summaries[0].ID
		sink.artifactErr = nil
		newDurableJournal(tm)
		_, summaries = journalSummaryEvents(sink)
		if len(summaries) != 2 || summaries[0].ID != firstID || summaries[1].ID != firstID {
			t.Fatalf("settle retry must keep the summary ID stable: %+v", summaries)
		}
	})
}
