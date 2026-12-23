package team

import (
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// recoveredWorkerResult describes one Worker from an already Git-validated
// progress snapshot. The caller decides where to register it. For an adopted
// result, commits are retained for the contribution copy in t.adopted.
func recoveredWorkerResult(job p.Job, version string, w p.ProgressWorker) workResult {
	summary, _ := job.WorkerProgressFor(version, w.Source())
	r := workResult{
		id: w.Member, deleg: w.Delegation, source: w.Source(), task: summary.Task,
		base: w.Start, head: w.Head, adopted: w.AdoptedBy != "",
	}
	// A stop closes pending work. Adoption is already in the candidate.
	r.withdrawn = !r.adopted && summary.Withdrawn
	if !r.withdrawn && w.Start != w.Head {
		r.commits = []string{w.Head}
		if w.HandedBack && strings.TrimSpace(summary.Task) != "" {
			r.handoffDigest = summary.ApplicableDigest
		}
	}
	return r
}

// draftFor is evaluated against the current issue digest, which can change
// after startup. Live results continue to use the live delegation checks.
func (r workResult) draftFor(digest string) bool {
	return r.source != (p.WorkerSource{}) && !r.adopted && !r.withdrawn &&
		(r.handoffDigest == "" || r.handoffDigest != digest)
}
