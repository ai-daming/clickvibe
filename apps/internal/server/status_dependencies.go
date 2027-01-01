package server

// Issue #1188: the per-project counts of the opt-in project_tasks overview
// (/api/status?project_tasks=1). 排队待领取 keeps its #982 meaning — the
// issues the existing display presents as available and whose current
// prerequisites are all settled — and waiting_dependencies counts one
// project's open, admitted, unleased issues whose only reason for not
// being claimable is a confirmed open prerequisite — GitHub native
// blockers and declared dependencies alike. Both columns are pure
// observation: they never claim, arm a wait or change any delivery state.

import (
	"context"
	"errors"
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// projectCounts is one refresh's projection of one project onto the two
// overview columns. Each column carries its own outcome: a count only
// when the column was determinable, otherwise the first failed read so
// the caller can report the bounded diagnostic. One column's failure
// never withholds the other's settled count.
type projectCounts struct {
	available int
	availErr  error
	waiting   int
	waitErr   error
}

// projectTaskCounts projects the whole project row — available and
// waiting-dependencies together — in one pass against the same one shared
// lease snapshot the overview uses, so the columns can never disagree
// about which issue is leased, and every underlying fact (one native
// blocker read, one dependency Get per reference) is read once per
// refresh and reused by both columns instead of two independent
// traversals re-reading the same candidate. List repeats of the same
// issue ID dedupe — one issue decides at most once.
//
// A candidate is an issue the existing display presents as available, or
// as blocked solely by a recorded wait note while the issue still admits
// claims: both shapes mean the issue would be claimable but for its
// prerequisites. The note is never trusted as a current fact, and the
// shape is only candidacy, never the decision — a plain note without
// dependency references (setWait's generic reason lines) renders blocked
// without any waitingFor, but it is still re-confirmed below: with no
// open prerequisite it counts in neither column, and with a confirmed
// open prerequisite it counts as waiting. Every other status is excluded
// by cause, not by name: closed, running/starting, queue re-verification,
// paused, approval, needs-input, reconciling delivery, automatic waits
// (including a genuine hosted-CI wait) and admission interceptions
// (exclusion labels, required label, confirmed trial, pre-enrollment
// history) never count, and never trigger a read.
//
// The prerequisite reads reuse Claim's own read-only checks (one concept,
// no second resolver); the two sources stay two independent sources and
// each column keeps its own determinism rule:
//
//   - available keeps its #982 semantics unchanged: a confirmed
//     prerequisite excludes the issue, and any failed read — even one the
//     other source does not need — leaves the whole column unknown,
//     because available must never present a number that a failed read
//     could have suppressed.
//   - waiting is decided by confirmation: a prerequisite confirmed open
//     by either source (or by the same-project list facts) counts the
//     issue, and a failed source can neither un-decide that wait nor
//     suppress a confirmed blocker's declared-dependency read — a native
//     blocker having confirmed the wait, the declared references are not
//     read at all. Only when no source confirms a prerequisite and at
//     least one read fails is the issue genuinely undecidable, and then
//     the whole waiting column becomes unknown, reported by the caller's
//     bounded diagnostic, instead of pretending a number.
func (s *Server) projectTaskCounts(ctx context.Context, name string, issues []p.Issue, records map[string]decision, snap []lease) projectCounts {
	var c projectCounts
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
		wantAvail := it.Status == "available" && c.availErr == nil
		wantWait := c.waitErr == nil
		switch it.Status {
		case "available":
			// No claim has ever evaluated it: still a waiting candidate,
			// the confirmed prerequisites below decide.
		case "blocked":
			// Only a dependency wait qualifies; every other blocked cause
			// is excluded by its own fact. An admission interception
			// (exclusion label, required label, confirmed trial) is an
			// ordinary interception, never a dependency wait; an automatic
			// wait — transient claim failure, hosted CI, capability — and
			// a pending delivery reconciliation wait on something else.
			if !admits(pr, i) || autoWaiting(&d) || reconcilingDelivery(&d, i) {
				wantWait = false
			}
		default:
			// running, starting, queue, paused, approval, needs_input,
			// closed: waiting on something that is not a prerequisite.
			wantWait = false
		}
		if !wantAvail && !wantWait {
			continue
		}
		// Confirm the wait against current facts, read once per refresh:
		// one native blocker read, then — unless the native source already
		// confirmed the wait, which decides without reading the declared
		// references — one dependency resolution pass. Either source
		// confirming an open prerequisite decides the issue, and a failed
		// source cannot un-decide what the other confirmed.
		blocked := false
		var firstErr error
		if err := s.checkBlockers(ctx, pr, i); err != nil {
			if errors.Is(err, errBlocked) {
				blocked = true
			} else {
				firstErr = err
			}
		}
		if !blocked {
			depBlocked, depErr := s.checkDependenciesConfirming(ctx, pr, dependencies(i), open)
			if depBlocked != nil {
				blocked = true
			}
			if depErr != nil && firstErr == nil {
				firstErr = depErr
			}
		}
		if wantAvail {
			// available keeps its exact #982 semantics: a confirmed
			// prerequisite with no failed read excludes the issue; any
			// failed read makes the column unknown even when the other
			// source already decided the issue out.
			if firstErr != nil {
				c.availErr = fmt.Errorf(" eligibility(%s): %w", issueRef(i.ID), firstErr)
			} else if !blocked {
				c.available++
			}
		}
		if wantWait {
			if blocked {
				c.waiting++
			} else if firstErr != nil {
				c.waitErr = fmt.Errorf(" eligibility(%s): %w", issueRef(i.ID), firstErr)
			}
		}
	}
	return c
}

// checkDependenciesConfirming is the read-only overview counterpart of
// checkDependencies: the same resolveDependency resolution, the same
// same-project open-set fast path and the same errBlocked result, but a
// failed dependency Get no longer ends the resolution — the remaining
// references are still read, so a prerequisite a later reference confirms
// open decides the wait instead of the earlier failure masking it into a
// false unknown. It reports the two facts separately: blockedErr is the
// confirmed open prerequisite (nil when none was confirmed), readErr the
// first failed Get (nil when every reference was readable), so a caller
// can count a confirmed wait while still keeping its own unknown-on-failure
// semantics for a failed source. Only when no reference confirms an open
// prerequisite is the failure the caller's decision input. Claim keeps its
// own strict checkDependencies untouched: a claim attempt on an unreadable
// prerequisite still refuses exactly as before.
func (s *Server) checkDependenciesConfirming(ctx context.Context, pr p.Project, refs []string, open map[string]bool) (blockedErr, readErr error) {
	type target struct{ name, id, ref string }
	targets := make([]target, 0, len(refs))
	for _, ref := range refs {
		name, id := s.resolveDependency(pr, ref)
		if name == pr.Name && open[id] {
			return errBlockedRefs(ref), nil
		}
		targets = append(targets, target{name, id, ref})
	}
	for _, dep := range targets {
		h := s.hosts[dep.name]
		if h == nil {
			if readErr == nil {
				readErr = fmt.Errorf("dependency project not available: %s", dep.name)
			}
			continue
		}
		issue, err := h.Get(ctx, dep.id)
		if err != nil {
			if readErr == nil {
				readErr = fmt.Errorf("dependency %s: %w", dep.ref, err)
			}
			continue
		}
		if !issue.Closed {
			if open != nil && dep.name == pr.Name {
				open[dep.id] = true
			}
			return errBlockedRefs(dep.ref), readErr
		}
	}
	return nil, readErr
}
