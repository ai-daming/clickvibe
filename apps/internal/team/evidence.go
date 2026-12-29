package team

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// adoptedLine renders one integrated worker contribution for the reviewer,
// the final evidence and the adoption log. It names the source and flags the
// summary as self-reported so a worker's own claim is never presented as
// team-verified fact. A commit-free result — a report, investigation or
// verification delivered without Git commits — records "commits none", so
// its adoption stays queryable like any code result.
func adoptedLine(r workResult) string {
	commits := workerCommitList(r.commits)
	if r.source != (protocol.WorkerSource{}) {
		return fmt.Sprintf("worker %s (recovered contribution %s, commits %s, based on %s)", r.id, r.selector(), commits, short(r.base))
	}
	if r.origin != (protocol.WorkerSource{}) {
		return fmt.Sprintf("worker %s (continued %s, self-reported summary, commits %s, based on %s): %s",
			r.id, workerSourceSelector(r.origin), commits, short(r.base), r.summary)
	}
	return fmt.Sprintf("worker %s (self-reported summary, commits %s, based on %s): %s",
		r.id, commits, short(r.base), r.summary)
}

func workerCommitList(commits []string) string {
	if len(commits) == 0 {
		return "none"
	}
	shas := make([]string, 0, len(commits))
	for _, c := range commits {
		shas = append(shas, short(c))
	}
	return strings.Join(shas, " ")
}

func (t *team) workerEvidence(cand string) []string {
	var lines []string
	for _, r := range t.integratedResults(cand) {
		if len(r.commits) == 0 {
			lines = append(lines, fmt.Sprintf(
				"worker %s (self-reported verification only, no commits, based on %s): %s",
				r.id, short(r.base), r.summary))
		} else {
			lines = append(lines, adoptedLine(r))
		}
	}
	return lines
}

// integratedRevisions gives Workers the facts they need to identify adopted
// changes without replaying other members' self-reported verification.
func (t *team) integratedRevisions(cand string) []string {
	var lines []string
	for _, r := range t.integratedResults(cand) {
		lines = append(lines, fmt.Sprintf("worker %s (commits %s, based on %s)", r.id, workerCommitList(r.commits), short(r.base)))
	}
	return lines
}

// integratedResults returns the worker contributions the Lead
// integrated (via cv_integrate or an explicit cv_review integrate list) and
// that are part of the exact candidate cand: each entry is a value copy of the
// result captured from a completed worker run at cv_done time, and every
// commit is verified to be an ancestor of cand. Withdrawn or never-selected
// results never appear, and each integrated result is listed once.
func (t *team) integratedResults(cand string) []workResult {
	t.mu.Lock()
	adopted := append([]workResult(nil), t.adopted...)
	t.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var results []workResult
	for _, a := range adopted {
		if len(a.commits) == 0 {
			if a.source != (protocol.WorkerSource{}) {
				continue // recovered results do not carry current verification
			}
			// A pure verification result carries no commits: it is current
			// evidence only when it ran on the exact candidate itself, never
			// when its base predates the reviewed version.
			if a.base == cand {
				results = append(results, a)
			}
			continue
		}
		ok := true
		for _, c := range a.commits {
			anc, err := gitIsAncestor(ctx, t.repo, c, cand)
			if err != nil || !anc {
				ok = false
				break
			}
		}
		if ok {
			results = append(results, a)
		}
	}
	return results
}
