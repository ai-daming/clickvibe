package team

import (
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
