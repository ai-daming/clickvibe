package team

// The Lead's capability-targeted wait (#1064): when the required check
// needs a model login or entry the current Runner lacks, cv_wait carries
// one optional capability requirement next to the existing platform
// handoff. The wait itself stays the ordinary platform wait — the Server
// keeps its queue, reassignment and delivery gates — but its reason now
// carries the live online capability view: which online Runners currently
// report the capability ready, which explicitly report it unavailable, and
// whose state is simply unknown. Only an explicit "unavailable" from every
// other online Runner may state a network-wide absence; a failed query, a
// malformed view, an older Server and unreported (older Runner) state all
// stay "unknown" and never claim absence.
//
// The view comes from the claim-scoped POST exec/runner-capabilities
// client interface on the Runner's own Sink. A client without the
// interface (older Runner builds) keeps the ordinary wait behavior and
// reports the view as unknown. No capability state here is ever an
// exemption, and nothing here carries credentials, account identifiers or
// host paths.

import (
	"context"
	"fmt"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// capabilitySource is the optional Sink extension the Runner's client
// offers for the claim-scoped online capability view. CurrentRunnerID is
// the caller's own Runner ID in that view.
type capabilitySource interface {
	RunnerCapabilities(context.Context) (p.OnlineCapabilityFacts, error)
	CurrentRunnerID() string
}

// capabilityQueryTimeout bounds one live capability view query.
const capabilityQueryTimeout = 5 * time.Second

// handoffGate verifies the Lead handoff preconditions shared by the
// platform and capability waits: no active work, a clean Lead checkout at
// the integrated candidate, and a Server-confirmed saved candidate when
// the candidate moved. It returns the displayable refusal note, or "" when
// the handoff may proceed.
func (t *team) handoffGate(ctx context.Context) string {
	head, base := t.platformVerifyCandidate()
	t.mu.Lock()
	candidate := t.base
	active := t.active != 0
	for id := range t.res {
		if r := t.resultLocked(id); r != nil && len(r.commits) > 0 && !r.adopted {
			active = true
		}
	}
	wt := t.members["lead"].wt
	t.mu.Unlock()
	if active {
		return "Finish or integrate pending work before handing off."
	}
	if wt != "" {
		sha, dirty, _, _ := t.checkVersionSnapshot(ctx, wt)
		if sha != candidate || dirty == nil || *dirty {
			return "The Lead checkout must be clean and match the integrated candidate before handing off."
		}
	}
	// Queuing a save updates pvHead before upload. Only confirmed progress
	// can travel to a different machine.
	if candidate != t.job.Base && candidate != t.job.Head && candidate != t.progressInitial.ResumeHead() {
		if t.platformVerify == nil || head != candidate {
			return "Integrate and save the candidate before handing off."
		}
		wait, cancel := context.WithTimeout(ctx, platformVerifyBindWait)
		defer cancel()
		binding, err := t.platformVerify.PlatformVerifyBinding(wait, t.job, head, base)
		if err != nil || binding.Head != head || binding.Base != base {
			return "The Server has not confirmed this candidate. Keep this session and verify the upload."
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active != 0 || leadInboxPending(t.inbox["lead"]) || t.base != candidate {
		return "Finish active work, process pending messages and confirm the integrated candidate is saved before handoff."
	}
	return ""
}

// capabilityWait performs the capability-targeted handoff wait. The
// platform defaults to the current Runner's own platform, so the handoff
// also works between same-platform Runners with different capabilities.
// The returned wait result is the ordinary platform wait with the
// capability requirement attached; its reason names the required check and
// the live online capability conclusion. A non-empty note is a refusal the
// Lead must act on first; every diagnosable conclusion — match, absence or
// unknown — returns the wait itself and never spins the idle loop.
func (t *team) capabilityWait(ctx context.Context, op operation) (p.Result, string) {
	if op.Capability == nil || op.Capability.Validate() != nil || strings.TrimSpace(op.Summary) == "" {
		return p.Result{}, "Name the required capability (kind model-login or entry with its restricted id) and summarize the required check after saving work."
	}
	// An explicit platform stays an additional filter on top of the
	// capability requirement; without it the requirement matches on any
	// platform that passes the normal Issue/project gates, so
	// WaitFailure.Platform stays empty and no fleet-wide gap is reported
	// while a capable Runner may exist on another platform.
	if op.Platform != "" {
		if _, ok := p.ParseRunnerPlatform(op.Platform); !ok {
			return p.Result{}, "Use a valid goos/goarch platform for the capability handoff."
		}
	}
	if note := t.handoffGate(ctx); note != "" {
		return p.Result{}, note
	}
	reason := p.DiagnosticTail(t.failureCauseText(strings.TrimSpace(op.Summary)))
	view := t.capabilityView(ctx, op.Capability, op.Platform)
	if view != "" {
		reason += " " + view
	}
	return p.Result{Status: "wait", Summary: reason,
		Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason, Capability: op.Capability}}, ""
}

// capabilityView queries the live online capability view once, with a
// bounded timeout, and renders the bounded, displayable conclusion for the
// Server and the user. The conclusions are fixed wordings in three
// categories: a measured match (named Runner IDs ready now), a confirmed
// absence (only when every status is known and none is ready — and only
// without a platform narrowing is this a fleet-wide absence), and
// otherwise "no verified matching Runner" with the unknowns stated. When a
// platform is explicitly narrowed, matching Runners online on other
// platforms are reported as currently online but excluded by the filter.
// The caller's own Runner is excluded: its lack of the capability is what
// triggered the wait.
func (t *team) capabilityView(ctx context.Context, req *p.CapabilityRequirement, platform string) string {
	src, ok := t.sink.(capabilitySource)
	if !ok {
		return capabilityViewUnknownClient
	}
	qctx, cancel := context.WithTimeout(ctx, capabilityQueryTimeout)
	defer cancel()
	facts, err := src.RunnerCapabilities(qctx)
	if err != nil {
		return "Online capability query failed (" + p.DiagnosticTail(t.failureCauseText(err.Error())) + "). " + capabilityViewUnknownTail
	}
	if err := facts.Validate(); err != nil {
		return "The online capability view was malformed (" + p.DiagnosticTail(t.failureCauseText(err.Error())) + "); " + capabilityViewUnknownTail
	}
	if facts.Runners == nil {
		return "The Server did not report online capabilities (older Server or Runner versions). " + capabilityViewUnknownTail
	}
	current := src.CurrentRunnerID()
	var ready, elsewhere []string
	unavailable, unknown := 0, 0
	for _, r := range facts.Runners {
		if r.ID == current {
			continue
		}
		switch runnerCapabilityState(r.Capabilities, req) {
		case p.CapabilityReady:
			if platform != "" && r.Capabilities.Platform != nil && r.Capabilities.Platform.String() != platform {
				elsewhere = append(elsewhere, r.ID)
			} else {
				ready = append(ready, r.ID)
			}
		case p.CapabilityUnavailable:
			unavailable++
		default:
			unknown++
		}
	}
	switch {
	case len(ready) > 0:
		return fmt.Sprintf("Online capability view: Runner(s) %s currently report this capability ready; the handoff can flow to them.", strings.Join(ready, ", "))
	case len(elsewhere) > 0:
		return fmt.Sprintf("Online capability view: Runner(s) %s currently report this capability ready on other platforms; the platform filter %s currently excludes them. Availability for %s is unknown right now.", strings.Join(elsewhere, ", "), platform, platform)
	case len(facts.Runners) == 0 || (unavailable > 0 && unknown == 0 && len(elsewhere) == 0):
		// Every online Runner's state is known and none matches: the only
		// case that may state a verified absence. Without a platform
		// narrowing this is the fleet-wide gap; with one, it is scoped.
		if platform != "" {
			return fmt.Sprintf("Online capability view: no Runner for platform %s currently reports this capability ready and all %d known Runner(s) report it unavailable.", platform, unavailable)
		}
		if len(facts.Runners) == 0 {
			return "Online capability view: no Runner is currently online; the whole network verifiably lacks a matching Runner right now."
		}
		return fmt.Sprintf("Online capability view: all %d other online Runner(s) report this capability unavailable; reassignment cannot resolve this gap.", unavailable)
	default:
		return fmt.Sprintf("Online capability view: no verified matching Runner is currently online (%d report unavailable, %d unknown). "+capabilityViewUnknownTail, unavailable, unknown)
	}
}

// Fixed, bounded tails shared by every unknown conclusion: a failed,
// malformed or missing view never claims a network-wide absence.
const (
	capabilityViewUnknownClient = "Online capability view unavailable: this Runner's client does not expose the online capability query. " + capabilityViewUnknownTail + " The platform wait proceeds with the ordinary reassignment behavior."
	capabilityViewUnknownTail   = "Availability is unknown; do not infer that no Runner has the capability."
)

// runnerCapabilityState reads one requirement's observed state from one
// Runner's capability block. An absent block or entry stays unknown: it is
// never ready and never unavailable.
func runnerCapabilityState(cap *p.RunnerCapabilities, req *p.CapabilityRequirement) string {
	if cap == nil {
		return ""
	}
	if req.Kind == p.CapabilityKindEntry {
		// The Intake entry is the defined entry capability; any other
		// entry identifier has no observer and stays unknown.
		if req.ID == "intake" && cap.Intake != nil {
			return cap.Intake.State
		}
		return ""
	}
	for _, m := range cap.ModelLogins {
		if m.ID == req.ID {
			return m.State
		}
	}
	return ""
}
