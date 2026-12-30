package server

// Issue #1085 wave 2: the claim-side wiring of the shared runtime
// model-capability fact (§4.3.2 of
// docs/design/team-identities-and-capabilities.zh-CN.md).
//
// The gate judges the exact authenticated requester of one claim request
// against the project's current per-Runner four-tier fold — the same
// resolved models the job's frozen snapshot or, when the snapshot leaves a
// model empty, that Runner's own local default will execute at admission
// and execution. An unknown fact never satisfies: an unregistered Runner,
// a request without an authenticated Runner identity (the #1022
// undeclared-platform precedent) and every cli/auth/sandbox/model-catalog
// unknown state are refused while a requirement is active.
//
// A refusal is not an execution failure: it counts no failure, arms no
// backoff or wait, creates no lease and moves no lane position. The
// candidates stay exactly where they are and the next claim request
// re-judges against the then-current fleet, so a Runner that comes back
// healthy — or a configuration change that removes the requirement —
// resumes dispatch automatically with no data cleanup.
//
// Applicability follows the job, not the entry point: the ordinary team
// round (fresh work, expired-lease takeover, recovery and resume riding on
// prepare) executes identity models and is gated. The queue's mechanical
// re-verification dispatch is a no-model job — it carries no identity
// snapshot and starts no Team — so the merge lane keeps its existing
// #1064/#1022 checks and is never blocked by this gate.

import (
	"context"
	"fmt"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// claimCapabilityGate returns the project's runtime capability fact when
// the authenticated requester may not take the project's model work, and
// nil when the dispatch may proceed — including when the project imposes
// no runtime capability requirement at all (no-model compatibility). A
// fact read failure is fail-closed: the caller receives the error and
// refuses the dispatch — an unreadable fact never permits model work. The
// fact is a read-only projection: no lock spans a Host read and nothing is
// written.
func (s *Server) claimCapabilityGate(ctx context.Context, project string) (*RuntimeCapabilityFact, error) {
	runner := claimRunnerOf(ctx)
	fact, err := s.RuntimeCapability(project)
	if err != nil {
		// An unknown project cannot be claimed anyway; any other read
		// failure refuses rather than permits.
		return nil, err
	}
	if !fact.Required() {
		return nil, nil
	}
	if fact.AllowsRunner(runner.id) {
		return nil, nil
	}
	return &fact, nil
}

// finalClaimGate is the near-admission re-judgement of one prepared
// candidate (#1085 §4.3.2, #1086 snapshot fold). In one coherent read of
// the identity catalog and the heartbeat registry it does two things:
//
//  1. the same capability judgement the per-pass gate made, re-run against
//     the then-current fleet after prepare's slow remote reads; and
//  2. a comparison of the candidate's frozen identity snapshot against the
//     current per-requester configured fold — the exact matchers the freeze
//     used. A catalog edit between the freeze and admission (a model A
//     job whose configured model meanwhile moved to B, or a no-model
//     snapshot under a newly configured requirement) makes the prepared
//     snapshot describe models the capability gate never judged for this
//     job, so the stale candidate is dropped: no failure, no backoff, no
//     lease — the next claim request freezes a fresh snapshot against the
//     then-current configuration.
//
// A job without a snapshot — the queue's mechanical re-verification — is
// never stale here: it starts no Team and keeps its existing checks.
func (s *Server) finalClaimGate(ctx context.Context, project string, job *p.Job) (*RuntimeCapabilityFact, bool, error) {
	runner := claimRunnerOf(ctx)
	if _, ok := s.projects[project]; !ok {
		return nil, false, fmt.Errorf("unknown project %q", project)
	}
	s.identitiesLock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		s.identitiesUnlock()
		return nil, false, err
	}
	online, offline := s.runnerFacts()
	resolved := map[string]*p.IdentityModel{}
	for _, r := range projectRequirements(cat, project, cat.RunnerDefaults[runner.id]) {
		resolved[r.ID] = r.Model
	}
	s.identitiesUnlock()
	fact := runtimeCapabilityFact(cat, project, online, offline)
	stale := job.IdentitySnapshot != nil && !snapshotMatchesFold(*job.IdentitySnapshot, resolved)
	return &fact, stale, nil
}

// snapshotMatchesFold reports whether a frozen snapshot's member set and
// per-member resolved models still equal the current per-requester
// configured fold (sameModel over the resolved map — the matcher the
// freeze itself used).
func snapshotMatchesFold(snap p.IdentitySnapshot, resolved map[string]*p.IdentityModel) bool {
	if len(snap.Identities) != len(resolved) {
		return false
	}
	for _, f := range snap.Identities {
		if !sameModel(f.Model, resolved[f.ID]) {
			return false
		}
	}
	return true
}
