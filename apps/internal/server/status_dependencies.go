package server

// Issue #1188: the per-project waiting-dependencies count of the opt-in
// project_tasks overview (/api/status?project_tasks=1). It counts one
// project's open, admitted, unleased issues whose only reason for not
// being claimable is a confirmed open prerequisite — GitHub native
// blockers and declared dependencies alike — so a chain of dependent work
// is visible separately from 排队待领取 without merging the two columns.
// Like the available count it is pure observation: it never claims,
// arms a wait or changes any delivery state.

import (
	"context"
	"errors"
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// waitingDependenciesCount counts the project's issues currently waiting
// on open prerequisites, projected against the same one shared lease
// snapshot the available count uses, so the columns can never disagree
// about which issue is leased. List repeats of the same issue ID dedupe —
// one issue counts at most once.
//
// A candidate is an issue the existing display presents as available, or
// as blocked solely by a recorded dependency wait note: both shapes mean
// the issue would be claimable but for its prerequisites. Every other
// status is excluded by cause, not by name: closed, running/starting,
// queue re-verification, paused, approval, needs-input, reconciling
// delivery, automatic waits (including a genuine hosted-CI wait) and
// admission interceptions (exclusion labels, required label, confirmed
// trial, pre-enrollment history) never count.
//
// The recorded wait note is never trusted as a current fact: every
// candidate's prerequisites are re-read now through Claim's own read-only
// checks (checkBlockers / checkDependencies — one concept, no second
// resolver). The checks are two independent sources, and the count stays
// deterministic when only one of them can answer: a prerequisite
// confirmed open by either source means the issue waits, even if the
// other source's read fails; only when no source confirms a blocker and
// at least one read fails is the issue genuinely undecidable, and then
// the whole project's count becomes unknown — reported by the caller's
// bounded diagnostic — instead of pretending a number.
func (s *Server) waitingDependenciesCount(ctx context.Context, name string, issues []p.Issue, records map[string]decision, snap []lease) (int, error) {
	count := 0
	seen := map[string]bool{}
	// The same-project open set comes from the list facts Claim itself
	// builds its open set from: a listed open same-project dependency
	// confirms the wait without any read; absence never proves closure,
	// so a cross-project dependency still gets its real read below.
	open := make(map[string]bool, len(issues))
	for _, i := range issues {
		if !i.Closed {
			open[i.ID] = true
		}
	}
	pr := s.projects[name]
	for _, i := range issues {
		if seen[i.ID] {
			continue
		}
		seen[i.ID] = true
		if i.Closed {
			continue
		}
		d := records[decisionRef(i.ID)]
		it := s.displayItemFor(name, i, d, snapLease(snap, name, i.ID))
		switch it.Status {
		case "available":
			// No claim has ever evaluated it: still a candidate, the
			// confirmed prerequisites below decide.
		case "blocked":
			// Only a dependency wait qualifies; every other blocked cause
			// is excluded by its own fact. An admission interception
			// (exclusion label, required label, confirmed trial) is an
			// ordinary interception, never a dependency wait; an automatic
			// wait — transient claim failure, hosted CI, capability — and
			// a pending delivery reconciliation wait on something else.
			if !admits(pr, i) || autoWaiting(&d) || reconcilingDelivery(&d, i) {
				continue
			}
		default:
			// running, starting, queue, paused, approval, needs_input,
			// closed: waiting on something that is not a prerequisite.
			continue
		}
		// Confirm the wait against current facts. Both sources are asked;
		// either one confirming an open prerequisite decides the issue,
		// and a failed source cannot un-decide what the other confirmed.
		blocked := false
		var readErr error
		if err := s.checkBlockers(ctx, pr, i); err != nil {
			if errors.Is(err, errBlocked) {
				blocked = true
			} else {
				readErr = err
			}
		}
		if err := s.checkDependencies(ctx, pr, dependencies(i), open); err != nil {
			if errors.Is(err, errBlocked) {
				blocked = true
			} else if readErr == nil {
				readErr = err
			}
		}
		if blocked {
			count++
			continue
		}
		if readErr != nil {
			return 0, fmt.Errorf(" eligibility(%s): %w", issueRef(i.ID), readErr)
		}
	}
	return count, nil
}
