package team

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// newFixtureDir gives each test a private fake-bin tree rooted in the
// Team's resolved cache directory. The fake models run inside the product's write sandbox, which
// whitelists only the member env's writable dirs — the GOCACHE the Team
// itself resolves among them — so the fake bin is created under that same
// resolved root with MkdirTemp: the unique name cannot collide with the
// same test name in another workspace, with a leftover from an earlier
// timed-out run, or with a directory another test is still using, and the
// cleanup removes exactly this test's directory.
func newFixtureDir(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = newFixtureDirIn(t, dir)
	return bin, dir
}

// newFixtureDirIn roots the fake-bin tree in the resolved build cache of the
// team directory dir — the same directory the run under test will use — so
// the fixture stays inside the run's sandbox-writable set. TestMain pins a
// missing GOCACHE to one process-private root, so both the fixture team and
// the run team resolve that same inherited root; a test that drives the run
// through a different team directory must pass that directory here so the
// fixture bin again lands in the run team's own resolved cache.
func newFixtureDirIn(t *testing.T, dir string) (bin string) {
	t.Helper()
	root, err := (&team{dir: dir}).buildCache()
	if err != nil {
		t.Fatal(err)
	}
	if bin, err = os.MkdirTemp(root, "cv-review-fixture-"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(bin) })
	return bin
}

func parallelFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	t.Parallel()
	bin, dir = newFixtureDir(t)
	return initRepoIn(t, t.TempDir()), bin, dir
}

// waitFixture keeps the scripted models runnable inside the managed macOS
// sandbox, which denies nested sandbox-exec and writes to /private/tmp.
func waitFixture(t *testing.T) (repo, bin, dir string) {
	t.Helper()
	if useSandboxStandinIfNestedDenied(t) {
		oldRoot := claudeScratchRoot
		claudeScratchRoot = t.TempDir()
		t.Cleanup(func() { claudeScratchRoot = oldRoot })
		return serialFixture(t)
	}
	return parallelFixture(t)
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
}

// TestFindingsCarryAcrossRoundsAndReviewers: one run, three formal
// conclusions. The wait names an evidence gap, the changes adds a blocking
// defect, and the approval is refused while the tracked findings are not
// addressed: the reviewer must state, per finding, that it resolved or
// overturned it with this round's basis. Every conclusion is recorded with
// its program-bound round, reviewer identity and guidance version, and the
// published result carries the approving round's full contract.
func TestFindingsCarryAcrossRoundsAndReviewers(t *testing.T) {
	repo, bin, dir := reviewFlowFixture(t)
	j := baseJob(repo)
	j.Base = headSHA(t, repo)
	j.Branch = "clickvibe/findings"
	lead := fakeModelIn(t, bin, "lead", "", []string{
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"first look"}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"fixer","task":"fix the race"}]}}`,
		`{"name":"cv_review","arguments":{"summary":"rework review"}}`,
		`{"name":"cv_review","arguments":{"summary":"approve when ready"}}`,
		`{"name":"cv_needs_input","arguments":{"summary":"unexpected"}}`,
	})
	worker := fakeModelIn(t, bin, "w", `if [ "$n" = 1 ]; then echo one > f.txt
else grep -q one f.txt || exit 15; echo two > g.txt
fi`, []string{
		`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		`{"name":"cv_done","arguments":{"summary":"race fixed"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f f.txt || exit 15`, []string{
		`{"name":"cv_wait","arguments":{"summary":"cannot judge yet","findings":[{"severity":"gap","title":"no runtime log"}]}}`,
		`{"name":"cv_changes","arguments":{"summary":"the handler races","findings":[{"severity":"blocker","title":"handler races on the cache"}]}}`,
		`{"name":"cv_approve","arguments":{"summary":"ok"}}`,
		`{"name":"cv_approve","arguments":{"summary":"both addressed","findings":[{"id":"F2","severity":"blocker","title":"handler races on the cache","status":"resolved","basis":"re-ran the race test on the new candidate"},{"id":"F1","severity":"gap","title":"no runtime log","status":"overturned","basis":"the log was already attached before review"}]}}`,
	})
	sink := &recSink{memSink: memSink{repo: repo}}
	// A subsequent Lead turn must see each conclusion already persisted.
	observedChanges := false
	sink.onRead = func(_ int) {
		for _, e := range sink.events {
			if e.Kind == "decision" && strings.Contains(e.Text, "changes") {
				observedChanges = true
				if len(sink.reviewRounds) < 2 || sink.reviewRounds[1].Decision != "changes" {
					t.Error("Lead resumed before changes were persisted")
				}
			}
		}
	}
	r := runOK(t, t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
	if r.Status != "ready" {
		t.Fatalf("the addressed approval must publish: %+v %v", r, sink.kinds())
	}
	// The unaddressed approval must have been refused to the reviewer.
	if !sink.hasEvent("tool_error", "unresolved") || !sink.hasEvent("tool_error", "F1") {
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
	if f := rec[2].Findings[1]; f.ID != "F1" || f.Status != "overturned" || f.Basis == "" || r.Review.Findings[1].Status != "overturned" {
		t.Fatalf("lost overturn: %+v", rec)
	}
	if !observedChanges {
		t.Fatal("no Lead read after the changes decision")
	}
	out, _ := exec.Command("git", "-C", repo, "show", r.Head+":f.txt").Output()
	if string(out) != "one\n" {
		t.Fatalf("rejected candidate content missing from final head: %q", out)
	}
	out, _ = exec.Command("git", "-C", repo, "show", r.Head+":g.txt").Output()
	if !strings.Contains(string(out), "two") {
		t.Fatalf("rework commit not integrated: %q", out)
	}
	if err := exec.Command("git", "-C", repo, "merge-base", "--is-ancestor", j.Base, r.Head).Run(); err != nil {
		t.Fatalf("published head is not a descendant of base: %v", err)
	}
	if !sink.hasEvent("decision", "changes") {
		t.Fatalf("changes decision not logged")
	}
	if r.Review.Base != j.Base {
		t.Fatalf("review base must be job.Base, got %q", r.Review.Base)
	}
}

// TestUnresolvedFindingBlocksNextReviewer: a new claim seeds its tracker
// from the Server-held history, so a changed reviewer still sees the other
// reviewer's findings, their basis, and what to re-check before approving.
// The program continues the round numbering across claims.
func TestUnresolvedFindingBlocksNextReviewer(t *testing.T) {
	repo, bin, dir := reviewFlowFixture(t)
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
		{Round: 3, Decision: "changes", Kind: "consult", Member: "peer", Reviewer: "peer", Guidance: "g", Findings: []p.Finding{{ID: "F3", Severity: "blocker", Title: "naming"}}},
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
	_, findings, _ := strings.Cut(in1, "# Previous findings")
	formal, advisory, ok := strings.Cut(findings, "Advisory findings")
	if !ok || !strings.Contains(formal, "F1") || strings.Contains(formal, "F3") || !strings.Contains(advisory, "F3") || !strings.Contains(advisory, "never gate approvals or delivery") || !strings.Contains(in1, "[consult]") {
		t.Fatal("mixed formal and advisory findings", in1)
	}
	inw := workerInput(t, worker[0], 1)
	if !strings.Contains(inw, "export drops rows") {
		t.Fatalf("the reworking worker must see the open blocker: %s", inw)
	}
	rec := rounds(sink)
	if len(rec) != 1 || rec[0].Round != 4 {
		t.Fatalf("round numbering continues across claims: %+v", rec)
	}
	if r.Review.Round != 4 || len(r.Review.Findings) != 2 {
		t.Fatalf("the delivery continues the history: %+v", r.Review)
	}
}

// workerInput reads the n-th stdin payload a fake model received.
func workerInput(t *testing.T, script string, n int) string {
	t.Helper()
	return reviewerInput(t, script, n)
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

// ReviewRounds fails too so this fixture keeps the write outcome genuinely
// unknown: without authoritative facts the Team must not retry or adopt it.
func (s *failFirstReview) ReviewRounds(context.Context) ([]p.Review, error) {
	return nil, fmt.Errorf("review history unavailable")
}

// TestHandoffRestateRefusals: at the tool boundary a restated severity never
// downgrades a tracked finding, a new finding enters the tracker open, a
// partial pass of an archived object is accepted over the candidate's open
// findings (it never publishes), and a full approval still answers for every
// open blocker.
func TestHandoffRestateRefusals(t *testing.T) {
	t.Parallel()
	first := p.Finding{ID: "F1", Severity: "blocker", Title: "races on close", Status: "open"}
	fixed := first
	fixed.Status, fixed.Basis = "resolved", "verified under lock"
	rev := &member{id: "review", role: "reviewer"}
	tr := &team{rounds: []p.Review{{Round: 1, Decision: "changes", Message: "m", Reviewer: "builtin", Guidance: "g", Findings: []p.Finding{first}}}, members: map[string]*member{"qa": {id: "qa", archived: map[string]string{"report.md": "aa"}}}}
	for _, tc := range []struct {
		action, want string
		findings     []p.Finding
	}{
		{"wait", "severity", []p.Finding{{Severity: "catastrophic", Title: "bad"}}},
		{"wait", "basis", []p.Finding{{Severity: "gap", Title: "bad", Status: "resolved"}}},
		{"wait", "unknown finding", []p.Finding{{ID: "F9", Severity: "gap", Title: "bad"}}},
		{"changes", "more than once", []p.Finding{fixed, first}},
		{"approve", "severity", []p.Finding{{ID: "F1", Severity: "suggestion", Title: first.Title, Status: "open"}}},
		{"approve", "enters the tracker open", []p.Finding{{Severity: "blocker", Title: "new", Status: "resolved", Basis: "b"}}},
		{"approve", "unresolved findings F1", []p.Finding{first}},
		{"approve", "unresolved findings F1", nil},
	} {
		err := tr.validateReviewHandoff(rev, &operation{Action: tc.action, Findings: tc.findings})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	// A partial review may approve the artifact even with a candidate blocker.
	if err := tr.validateReviewHandoff(rev, &operation{Action: "approve", Object: "report.md", ObjectDigest: "aa"}); err != nil {
		t.Fatal(err)
	}

	gap := operation{Action: "wait", Summary: "waiting", Findings: []p.Finding{{Severity: "gap", Title: "missing log"}}}
	if err := tr.validateReviewHandoff(rev, &gap); err != nil {
		t.Fatal(err)
	}
	rec, err := tr.buildReviewRecord(rev, gap, "candidate", "wait")
	if err != nil || rec.Round != 2 || len(rec.Findings) != 1 || rec.Findings[0].ID != "F2" {
		t.Fatalf("refusals changed history: %+v %v", rec, err)
	}
	tr.rounds = append(tr.rounds, rec)
	op := operation{Action: "approve", Summary: "done", Findings: []p.Finding{fixed}}
	if err := tr.validateReviewHandoff(rev, &op); err == nil || !strings.Contains(err.Error(), "F2") || !strings.Contains(err.Error(), "missing log") || strings.Contains(err.Error(), "F1") {
		t.Fatalf("expected only F2: %v", err)
	}
	op.Findings = append(op.Findings, p.Finding{ID: "F2", Severity: "gap", Title: "missing log", Status: "resolved", Basis: "log attached"})
	if err := tr.validateReviewHandoff(rev, &op); err != nil {
		t.Fatal(err)
	}
	rec, err = tr.buildReviewRecord(rev, op, "candidate", "approve")
	if err != nil || rec.Round != 3 || len(rec.Findings) != 2 || rec.Findings[0].Status != "resolved" {
		t.Fatalf("corrected approval: %+v %v", rec, err)
	}
	if err := tr.validateReviewHandoff(rev, &operation{Action: "changes", Object: "report.md", ObjectDigest: "wrong"}); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("wrong digest: %v", err)
	}
	op = operation{Action: "approve", Summary: "the report holds", Object: "report.md"}
	if err := tr.validateReviewHandoff(rev, &op); err != nil {
		t.Fatalf("the accepted handoff resolves the archived digest: %v", err)
	}
	if op.lockedDigest != "aa" {
		t.Fatalf("tool acceptance locks the program-resolved digest: %q", op.lockedDigest)
	}
	rec, err = tr.buildReviewRecord(rev, op, "cand000", "approve")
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
	sink.artifactRoot = t.TempDir()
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

// An uncertain write cannot be retried. The missing review blocks publication.
func TestUnwrittenReviewPreventsPublication(t *testing.T) {
	t.Parallel()
	repo := initRepoIn(t, t.TempDir())
	for _, first := range []string{"changes", "approval"} {
		bin, dir := newFixtureDir(t)
		j := baseJob(repo)
		j.Base = headSHA(t, repo)
		j.Branch = "clickvibe/unrecorded-" + first
		leads := []string{`{"name":"cv_assign","arguments":{"assignments":[{"id":"w","task":"add feature"}]}}`, `{"name":"cv_review","arguments":{}}`}
		reviews := []string{}
		if first == "changes" {
			leads = append(leads, `{"name":"cv_review","arguments":{"summary":"rework review"}}`)
			reviews = append(reviews, `{"name":"cv_changes","arguments":{"summary":"needs error handling","findings":[{"severity":"blocker","title":"error path panics"}]}}`)
		}
		lead := fakeModelIn(t, bin, "lead", "", append(leads, `{"name":"cv_needs_input","arguments":{"summary":"stop here"}}`))
		worker := fakeModelIn(t, bin, "w", `echo x > f.txt`, []string{
			`{"name":"cv_done","arguments":{"summary":"did it"}}`,
		})
		review := fakeModelIn(t, bin, "review", "test -f f.txt || exit 15", append(reviews, `{"name":"cv_approve","arguments":{"summary":"ok"}}`))
		inner := &recSink{memSink: memSink{repo: repo}}
		sink := &failFirstReview{recSink: inner}
		r, err := Run(t.Context(), j, p.Models{Lead: lead, Worker: worker, Reviewer: review, TimeoutSeconds: 30}, dir, sink)
		if first == "approval" {
			assertAsked(t, &inner.memSink, r, err, "stop here")
			if !inner.hasEvent("note", "cannot be carried") {
				t.Fatal(inner.kinds())
			}
		} else if err == nil || !strings.Contains(err.Error(), "must not skip") {
			t.Fatalf("the approval over an unwritten round must abort the run: %v %+v %v", err, r, sink.kinds())
		}
		if r.Status == "ready" || hasPublish(&inner.memSink) || sink.calls != 1 {
			t.Fatalf("nothing may publish: %+v", r)
		}
		if !inner.hasEvent("note", "could not be recorded") {
			t.Fatal("the failed changes write stays a visible gap to the lead", sink.kinds())
		}
		if rec := rounds(inner); len(rec) != 0 {
			t.Fatalf("the aborted approval records nothing: %+v", rec)
		}
		if n := modelTurns(&inner.memSink, "review"); n != len(reviews)+1 {
			t.Fatalf("wrong number of reviewer calls: %d", n)
		}
	}
}
