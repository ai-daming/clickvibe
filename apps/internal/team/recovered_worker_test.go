package team

import (
	"context"
	"time"

	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestRecoveredWorkerResult(t *testing.T) {
	digest := strings.Repeat("d", 64)
	newDigest := strings.Repeat("e", 64)
	version := strings.Repeat("a", 40)
	w := p.ProgressWorker{
		Session: p.RunSession("old"), Member: "w", Delegation: 1,
		Start: strings.Repeat("b", 40), Head: strings.Repeat("c", 40), HandedBack: true,
	}
	for _, tc := range []struct {
		name         string
		change       func(*p.ProgressWorker, *p.Job)
		draft        bool
		adopted      bool
		withdrawn    bool
		contribution bool
	}{
		{name: "confirmed handback", contribution: true},
		{name: "draft despite summary", change: func(w *p.ProgressWorker, _ *p.Job) { w.HandedBack = false }, draft: true, contribution: true},
		{name: "missing summary", change: func(_ *p.ProgressWorker, j *p.Job) { j.WorkerProgress = nil }, draft: true, contribution: true},
		{name: "uncovered continuation", change: func(_ *p.ProgressWorker, j *p.Job) { j.WorkerProgress[0].ApplicableDigest = "" }, draft: true, contribution: true},
		{name: "wrong snapshot", change: func(_ *p.ProgressWorker, j *p.Job) { j.Progress.Version = strings.Repeat("f", 40) }, draft: true, contribution: true},
		{name: "missing assignment", change: func(_ *p.ProgressWorker, j *p.Job) { j.WorkerProgress[0].Task = "" }, draft: true, contribution: true},
		{name: "changed requirements", change: func(_ *p.ProgressWorker, j *p.Job) { j.Digest = newDigest }, draft: true, contribution: true},
		{name: "different claim with same member and round", change: func(_ *p.ProgressWorker, j *p.Job) {
			j.WorkerProgress[0].Source.Session = p.RunSession("new")
		}, draft: true, contribution: true},
		{name: "withdrawn", change: func(_ *p.ProgressWorker, j *p.Job) { j.WorkerProgress[0].Withdrawn = true }, withdrawn: true},
		{name: "adopted even if later stopped", change: func(w *p.ProgressWorker, j *p.Job) {
			w.AdoptedBy = strings.Repeat("f", 40)
			j.WorkerProgress[0].Withdrawn = true
		}, adopted: true, contribution: true},
		{name: "commit-free handback remains historical", change: func(w *p.ProgressWorker, _ *p.Job) { w.Head = w.Start }, draft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := w.Source()
			job := p.Job{
				Digest: digest, Progress: &p.JobProgress{Version: version},
				WorkerProgress: []p.WorkerProgressSummary{{Source: source, Task: "implement", ApplicableDigest: digest}},
			}
			worker := w
			if tc.change != nil {
				tc.change(&worker, &job)
			}
			r := recoveredWorkerResult(job, version, worker)
			if r.source != source || r.id != w.Member || r.deleg != w.Delegation || r.base != worker.Start || r.head != worker.Head {
				t.Fatalf("source or Git provenance lost: %+v", r)
			}
			if r.draftFor(job.Digest) != tc.draft || r.adopted != tc.adopted || r.withdrawn != tc.withdrawn {
				t.Fatalf("draft/adopted/withdrawn = %v/%v/%v, want %v/%v/%v",
					r.draftFor(job.Digest), r.adopted, r.withdrawn, tc.draft, tc.adopted, tc.withdrawn)
			}
			if (len(r.commits) != 0) != tc.contribution || tc.contribution && r.commits[0] != worker.Head {
				t.Fatalf("unexpected contribution commits %v", r.commits)
			}
			if tc.name == "confirmed handback" && (r.task != "implement" || !r.draftFor(newDigest)) {
				t.Fatalf("original task or subsequent requirement change lost: %+v", r)
			}
		})
	}
	if (workResult{}).draftFor(digest) {
		t.Fatal("live results must keep the existing delegation rules")
	}
}

func TestRecoveredWorkerColdStartGuardsArchivedApproval(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	formal := commitFiles(t, repo, base, "reviewed work", map[string]string{"feature.txt": "reviewed\n"})
	pending := commitFiles(t, repo, base, "draft", map[string]string{"draft.txt": "draft\n"})
	job := baseJob(repo)
	job.Branch, job.Head, job.Base = "clickvibe/recovered-worker-approval", formal, base
	privateGitTestRun(t, repo, "update-ref", "refs/heads/"+job.Branch, formal)
	job.Digest, job.ResumeEvidence = strings.Repeat("d", 64), "archived checks"
	job.Rounds = []p.Review{{
		Round: 1, Decision: "approve", Reviewer: "review", Guidance: "fixture", Head: formal, Base: base,
		Digest: job.Digest, Message: "archived approval", Evidence: job.ResumeEvidence,
	}}
	version := strings.Repeat("a", 40)
	job.Progress = &p.JobProgress{Version: version}
	meta := p.ProgressCommitMeta{Start: base, Base: base, Candidate: formal, Digest: job.Digest,
		Workers: []p.ProgressWorker{{Session: p.RunSession("old"), Member: "draft", Delegation: 1, Start: base, Head: pending}}}
	sink := &progressSink{memSink: &memSink{repo: repo, initialRounds: job.Rounds}, loadMeta: meta, loadVersion: version}
	lead := fakeModelIn(t, bin, "lead", `test -f feature.txt && test ! -e draft.txt || exit 17`, []string{
		`{"name":"cv_no_changes","arguments":{"summary":"nothing to do"}}`,
		`{"name":"cv_stop","arguments":{"to":"draft","summary":"withdraw unfinished draft"}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f feature.txt && test ! -e draft.txt || exit 18`, []string{
		`{"name":"cv_approve","arguments":{"summary":"fresh review"}}`,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	result, err := Run(ctx, job, p.Models{Lead: lead, Reviewer: review, TimeoutSeconds: 10}, dir, sink)
	if err != nil || result.Status != "ready" || result.Review.Round != 2 || result.Summary != "fresh review" ||
		!sink.hasEvent("note", "before reporting no changes") || !sink.hasEvent("stop", "withdraw unfinished draft") {
		t.Fatalf("delivery without withdrawal and fresh review: %+v err=%v\n%s", result, err, eventTail(t, sink.memSink, 15))
	}
}

func TestRecoveredWorkerAdoptionAndContinuationProofs(t *testing.T) {
	parallelUnlessStandin(t)
	repo, bin, dir := progressTeamFixture(t)
	base := headSHA(t, repo)
	ready := commitFiles(t, repo, base, "previously completed", map[string]string{"ready.txt": "ready\n"})
	draft := commitFiles(t, repo, base, "unfinished test", map[string]string{"test.txt": "red\n"})
	job := baseJob(repo)
	job.Branch, job.Base, job.Digest = "clickvibe/recovered-worker-proofs", base, strings.Repeat("d", 64)
	version := strings.Repeat("a", 40)
	job.Progress = &p.JobProgress{Version: version}
	a := p.ProgressWorker{Session: p.RunSession("old-a"), Member: "ready", Delegation: 1, Start: base, Head: ready, HandedBack: true}
	b := p.ProgressWorker{Session: p.RunSession("old-b"), Member: "draft", Delegation: 1, Start: base, Head: draft}
	job.WorkerProgress = []p.WorkerProgressSummary{
		{Source: a.Source(), Task: "finish ready file", ApplicableDigest: job.Digest},
		{Source: b.Source(), Task: "complete unfinished feature"},
	}
	meta := p.ProgressCommitMeta{Start: base, Base: base, Digest: job.Digest, Workers: []p.ProgressWorker{a, b}}
	sink := &progressSink{memSink: &memSink{repo: repo}, loadMeta: meta, loadVersion: version}
	lead := fakeModelIn(t, bin, "lead", `if [ "$n" = 3 ]; then test -f ready.txt && test ! -e test.txt || exit 17; fi`, []string{
		`{"name":"cv_integrate","arguments":{"integrate":["draft"]}}`,
		`{"name":"cv_integrate","arguments":{}}`,
		`{"name":"cv_assign","arguments":{"assignments":[{"id":"draft","task":"finish the implementation"}]}}`,
		`{"name":"cv_review","arguments":{}}`,
	})
	worker := fakeModelIn(t, bin, "worker", `test -f ready.txt && grep -q '^red$' test.txt || exit 23
grep -q 'complete unfinished feature' "$d.in-$n.md" || exit 24
echo green > implementation.txt`, []string{
		`{"name":"cv_done","arguments":{"summary":"implemented draft"}}`,
	})
	review := fakeModelIn(t, bin, "review", `test -f ready.txt && test -f test.txt && test -f implementation.txt || exit 25`, []string{
		`{"name":"cv_approve","arguments":{"summary":"verified integrated work"}}`,
	})
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	got, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: review, MaxWorkers: 1, TimeoutSeconds: 12}, dir, sink)
	if err != nil || got.Status != "ready" {
		t.Fatalf("delivery = %+v err=%v\n%s", got, err, eventTail(t, sink.memSink, 15))
	}
	if !sink.hasEvent("note", "cannot integrate draft: needs continuation") || !strings.Contains(got.Evidence, workerSourceSelector(a.Source())) ||
		!strings.Contains(got.Evidence, workerSourceSelector(b.Source())) {
		t.Fatalf("missing disposition or evidence: %+v\n%s", got, eventTail(t, sink.memSink, 15))
	}
	adopts := eventsOfKind(t, sink.memSink, "adopt")
	if len(adopts) != 2 || adopts[0].Delegation != 0 || adopts[0].WorkerSource == nil || *adopts[0].WorkerSource != a.Source() ||
		adopts[1].Delegation != 1 || adopts[1].WorkerSource == nil || *adopts[1].WorkerSource != b.Source() {
		t.Fatalf("wrong adoption sources: %+v", adopts)
	}
	assigns := eventsOfKind(t, sink.memSink, "assign")
	if len(assigns) != 1 || assigns[0].WorkerSource == nil || *assigns[0].WorkerSource != b.Source() || assigns[0].Delegation != 1 {
		t.Fatalf("wrong continuation source: %+v", assigns)
	}
	saves := sink.savesSnapshot()
	if len(saves) == 0 {
		t.Fatal("no recovered progress was saved")
	}
	last := saves[len(saves)-1].meta
	if len(last.Workers) != 3 || last.Workers[0].AdoptedBy != adopts[0].Candidate || last.Workers[1] != b ||
		last.Workers[2].Session != p.RunSession(job.Claim) || last.Workers[2].AdoptedBy != got.Head || !last.Workers[2].HandedBack ||
		last.Workers[2].Start == base || last.Workers[2].Head == draft {
		t.Fatalf("wrong saved adoption or continuation provenance: %+v", last)
	}
	if meta.Workers[0] != a || meta.Workers[1] != b {
		t.Fatalf("modified fetched metadata: %+v", meta)
	}
}
