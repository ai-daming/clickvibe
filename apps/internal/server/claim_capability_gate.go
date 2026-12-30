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

import "context"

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
