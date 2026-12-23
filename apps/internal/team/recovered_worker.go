package team

import (
	"context"
	"fmt"
	"sort"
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
		base: w.Start, head: w.Head, adopted: w.AdoptedBy != "" || summary.AdoptedBy != "",
	}
	// Summary adoption is projected from a verified continuation outside
	// the snapshot. Keep the original revisions and handback bit on save.
	// A stop closes pending work. Adoption is already in the candidate.
	r.withdrawn = !r.adopted && summary.Withdrawn
	if !r.withdrawn {
		if w.Start != w.Head {
			r.commits = []string{w.Head}
		}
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
		(len(r.commits) == 0 || !r.handoffApplies(digest))
}

func (r *workResult) handoffApplies(digest string) bool {
	return r.handoffDigest != "" && r.handoffDigest == digest
}

// restoreWorkerResults is called only after the progress loader verified the
// snapshot against Git. Historical result keys cannot clash with live IDs.
func (t *team) restoreWorkerResults(meta p.ProgressCommitMeta, version string) {
	for _, w := range meta.Workers {
		r := recoveredWorkerResult(t.job, version, w)
		t.res[r.selector()] = &r
	}
	for _, w := range meta.Workers {
		summary, _ := t.job.WorkerProgressFor(version, w.Source())
		r := t.res[workerSourceSelector(w.Source())]
		if r.adopted || r.withdrawn || !summary.CoveredBy.Valid() {
			continue
		}
		next := t.res[workerSourceSelector(summary.CoveredBy)]
		if next == nil || next == r || next.withdrawn || (!next.adopted && !next.handoffApplies(t.job.Digest)) {
			continue
		}
		r.coveredBy = next
		if len(r.commits) > 0 && len(next.commits) == 0 {
			// A continuation can confirm the starting checkout as-is.
			// Its head still carries the verified original contribution.
			next.commits = []string{next.head}
		}
	}
	for _, id := range t.recoveredIDsLocked() {
		r := t.res[id]
		if r.adopted || r.coveredBy != nil && r.coveredBy.adopted {
			t.adopted = append(t.adopted, *r)
		}
	}
}

func (t *team) recordCoveredContributionsLocked(successor *workResult) {
	for _, r := range t.coveredPredecessorsLocked(successor) {
		t.adopted = append(t.adopted, *r)
	}
}

func (t *team) coveredPredecessorsLocked(successor *workResult) []*workResult {
	var covered []*workResult
	for _, id := range t.recoveredIDsLocked() {
		r := t.res[id]
		if r.coveredBy == successor && !r.adopted && !r.withdrawn {
			covered = append(covered, r)
		}
	}
	return covered
}

func (r *workResult) selector() string {
	if r.source == (p.WorkerSource{}) {
		return r.id
	}
	return workerSourceSelector(r.source)
}

func workerSourceSelector(source p.WorkerSource) string {
	return fmt.Sprintf("%s@%s/%d", source.Member, source.Session, source.Delegation)
}

func (t *team) recoveredCoverageLocked(r *workResult) *workResult {
	if next := r.coveredBy; next != nil && !next.withdrawn && !next.draftFor(t.job.Digest) {
		return next
	}
	return nil
}

func (t *team) recoveredPendingLocked(r *workResult) bool {
	return r.source.Valid() && !r.adopted && !r.withdrawn && t.recoveredCoverageLocked(r) == nil
}

// recoveredIDsLocked derives a stable roster from the result table.
func (t *team) recoveredIDsLocked() []string {
	var ids []string
	for id, r := range t.res {
		if r.source != (p.WorkerSource{}) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// An exact selector always addresses that historical result. A bare member
// ID addresses a live member first, then an unambiguous historical result.
func (t *team) recoveredSelectionLocked(id string) (*workResult, error) {
	if strings.Contains(id, "@") {
		if r := t.res[id]; r != nil && r.source != (p.WorkerSource{}) {
			return r, nil
		}
		return nil, fmt.Errorf("unknown recovered Worker %q", id)
	}
	if t.members[id] != nil {
		return nil, nil
	}
	var matches, pending []*workResult
	for _, key := range t.recoveredIDsLocked() {
		r := t.res[key]
		if r.id != id {
			continue
		}
		matches = append(matches, r)
		if t.recoveredPendingLocked(r) {
			pending = append(pending, r)
		}
	}
	if len(pending) > 0 {
		matches = pending
	}
	switch len(matches) {
	case 0:
		return nil, nil
	case 1:
		return matches[0], nil
	default:
		options := make([]string, 0, len(matches))
		for _, r := range matches {
			options = append(options, r.selector())
		}
		return nil, fmt.Errorf("ambiguous recovered Worker %q; use %s", id, strings.Join(options, ", "))
	}
}

func (t *team) continuedWorkerLocked(r *workResult) *member {
	m := t.members[r.id]
	if m != nil && m.recovered == r {
		return m
	}
	return nil
}

func (t *team) recoveredStatusLocked(r *workResult) string {
	switch {
	case r.adopted:
		return "adopted"
	case r.withdrawn:
		return "withdrawn"
	case t.recoveredCoverageLocked(r) != nil:
		return "covered by " + r.coveredBy.selector()
	case t.continuedWorkerLocked(r) != nil:
		if t.resultLocked(r.id) != nil {
			return "ready to integrate from live Worker " + r.id
		}
		return "needs continuation (assigned to live Worker " + r.id + ")"
	case r.handoffDigest == "" || len(r.commits) == 0:
		return "needs continuation (no confirmed handback covering the assignment)"
	case r.draftFor(t.job.Digest):
		return "needs continuation (handback covers an earlier issue version)"
	default:
		return "ready to integrate"
	}
}

func (t *team) recoveredDetailLocked(r *workResult) string {
	detail := fmt.Sprintf("%s (recovered Worker, %s)\nstart: %s\nhead: %s", r.selector(), t.recoveredStatusLocked(r), r.base, r.head)
	if r.task != "" {
		detail += "\ntask: " + r.task
	}
	if r.err != nil {
		detail += "\nlast continuation failure: " + p.DiagnosticTail(r.err.Error())
	}
	return detail
}

func (t *team) recoveredRosterLocked(withTask bool) []string {
	var lines []string
	for _, id := range t.recoveredIDsLocked() {
		r := t.res[id]
		line := fmt.Sprintf("%s (recovered Worker, %s)", id, t.recoveredStatusLocked(r))
		if withTask {
			line += fmt.Sprintf("; start %s, head %s", r.base, r.head)
			if r.task != "" {
				line += "; task: " + cutText(oneLine(r.task), 512)
			}
		}
		lines = append(lines, line)
	}
	return lines
}

func (t *team) recoveredIntegrableLocked(r *workResult) *workResult {
	if r.withdrawn || t.recoveredCoverageLocked(r) != nil {
		return nil
	}
	if r.adopted {
		return r
	}
	if m := t.continuedWorkerLocked(r); m != nil {
		return t.resultLocked(m.id)
	}
	if r.draftFor(t.job.Digest) || r.err != nil {
		return nil
	}
	return r
}

// The new round must carry the original work and its actual starting commit.
// A private reset or rebase can otherwise hand back a Head whose tree omits
// the draft, while appearing to have finished the resumed assignment.
func (t *team) verifyContinuationHead(ctx context.Context, r *workResult, recoveredHead string) error {
	for _, ancestor := range []string{recoveredHead, r.start} {
		if ancestor == r.head {
			continue
		}
		ok, err := gitIsAncestor(ctx, t.repo, ancestor, r.head)
		if err != nil {
			return fmt.Errorf("verify continued Worker head %s against %s: %w", r.head, ancestor, err)
		}
		if !ok {
			return fmt.Errorf("continued Worker head %s omits required history %s; recovered head %s remains pending", r.head, ancestor, recoveredHead)
		}
	}
	return nil
}
