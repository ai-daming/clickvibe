package team

// The Lead's capability-targeted wait (#1064): when the required check
// needs a model login or entry the current Runner lacks, cv_wait carries
// one optional capability requirement next to the existing platform
// handoff. The wait itself stays the ordinary platform wait — the Server
// keeps its queue, reassignment and delivery gates — but its reason now
// carries the live online capability view: which online Runners currently
// report the capability ready, which explicitly report it unavailable, and
// whose state is simply unknown. Only an explicit "unavailable" from every
// online Runner — including the caller's own Runner, which is part of the
// fleet-wide absence judgment even though it is never a handoff target —
// may state a network-wide absence; a failed query, a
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
	"runtime"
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

// capabilityWait performs the capability-targeted handoff wait. Without an
// explicit platform it stays platform-open so the Server can flow to a
// capable Runner on any platform that passes the normal gates, including
// another Runner on the same platform. The returned wait result is the
// ordinary platform wait with the capability requirement attached; its
// reason names the required check and the live online capability
// conclusion in bounded counts and states (never Runner IDs). A non-empty
// note is a refusal the Lead must act on first — including when this
// Runner already reports the capability ready for an unqualified
// requirement; every diagnosable conclusion — match, absence or unknown —
// returns the wait itself and never spins the idle loop.
func (t *team) capabilityWait(ctx context.Context, op operation) (p.Result, string) {
	// The retired entry/platform-verify empty probe (#1187) must never
	// enter a wait again: refuse before the handoff gates and the live
	// fact query with a direct instruction to run the actual
	// cv_platform_verify tool. No alternative architecture is suggested and
	// no durable wait is recorded.
	if op.Capability.IsLegacyPlatformVerify() {
		return p.Result{}, "The entry platform-verify capability wait is retired: run the required check now with the cv_platform_verify tool (goos, optional goarch, commands, scope); it claims a matching authorized Runner itself."
	}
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
	view, refusal := t.capabilityView(ctx, op.Capability, op.Platform)
	if refusal != "" {
		return p.Result{}, refusal
	}
	if view != "" {
		reason += " " + view
	}
	return p.Result{Status: "wait", Summary: reason,
		Wait: &p.WaitFailure{Stage: p.WaitStagePlatform, Platform: op.Platform, Reason: reason, Capability: op.Capability}}, ""
}

// capabilityView queries the live online capability view once, with a
// bounded timeout, and renders the bounded, displayable conclusion for the
// Server and the user. The conclusions are fixed wordings in three
// categories: a measured match (a count of online Runners ready now), a
// confirmed absence (only when every online Runner's status is known and
// none is ready — and only without a platform narrowing is this a
// fleet-wide absence), and otherwise "no verified matching Runner" with
// the unknowns stated. When a platform is explicitly narrowed, matching
// Runners online on other platforms are reported as currently online but
// excluded by the filter. Ready Runner IDs stay out of the public-facing
// reason; counts and states carry the conclusion.
//
// The caller's own Runner is never a handoff target, but its state is part
// of the absence judgment: if it already reports the capability ready for
// an unqualified requirement (or for its own platform), the wait refuses
// with a concrete reply to use this Runner or narrow to another platform
// instead of recording a false no-fleet-match wait. If its state is
// unknown — including when it is missing from the view — whole-fleet
// absence may not be claimed.
func (t *team) capabilityView(ctx context.Context, req *p.CapabilityRequirement, platform string) (view, refusal string) {
	src, ok := t.sink.(capabilitySource)
	if !ok {
		return capabilityViewUnknownClient, ""
	}
	qctx, cancel := context.WithTimeout(ctx, capabilityQueryTimeout)
	defer cancel()
	facts, err := src.RunnerCapabilities(qctx)
	if err != nil {
		return "Online capability query failed (" + p.DiagnosticTail(t.failureCauseText(err.Error())) + "). " + capabilityViewUnknownTail, ""
	}
	if err := facts.Validate(); err != nil {
		return "The online capability view was malformed (" + p.DiagnosticTail(t.failureCauseText(err.Error())) + "); " + capabilityViewUnknownTail, ""
	}
	if facts.Runners == nil {
		return "The Server did not report online capabilities (older Server or Runner versions). " + capabilityViewUnknownTail, ""
	}
	// Platform scoping mirrors the Server's capabilityWaitStatus: with an
	// explicit filter, only a Runner whose (effective) platform is known
	// to equal the filter informs the target platform's conclusion. A
	// ready Runner whose platform is unreported is unknown — it is never
	// counted as satisfying the filter — and another platform's
	// unavailable or unknown state is excluded from the target platform's
	// absence judgment instead of being merged into it.
	current := src.CurrentRunnerID()
	currentPlatform := runtime.GOOS + "/" + runtime.GOARCH
	currentState := ""
	ready, elsewhere, unavailable, unknown := 0, 0, 0, 0
	for _, r := range facts.Runners {
		state := runnerCapabilityState(r.Capabilities, req)
		rplat := ""
		if r.Capabilities != nil && r.Capabilities.Platform != nil {
			rplat = r.Capabilities.Platform.String()
		}
		if r.ID == current {
			currentState = state
			if rplat != "" {
				currentPlatform = rplat
			}
			continue // never a handoff target
		}
		switch {
		case state == p.CapabilityReady && platform == "":
			ready++
		case state == p.CapabilityReady && rplat == platform:
			ready++
		case state == p.CapabilityReady && rplat == "":
			// Ready, but its platform is unreported: it cannot be counted
			// as satisfying an explicit platform filter.
			unknown++
		case state == p.CapabilityReady:
			elsewhere++
		case platform == "" || rplat == platform:
			if state == p.CapabilityUnavailable {
				unavailable++
			} else {
				unknown++
			}
		case rplat == "":
			// Non-ready with an unknown platform under an explicit filter:
			// it may or may not sit on the filtered platform, so it keeps
			// the conclusion unknown instead of joining an absence claim.
			unknown++
		default:
			// Another platform's non-ready state says nothing about the
			// filtered platform; it is excluded, never absence evidence.
		}
	}
	// Fold the caller's own Runner into the absence judgment. A missing
	// entry means its state is unknown, which prevents claiming absence.
	switch currentState {
	case p.CapabilityReady:
		if platform == "" || platform == currentPlatform {
			return "", fmt.Sprintf("This Runner already reports %s ready; use this Runner for the check, or specify an additional platform filter to hand off to a Runner on another platform.", capabilityRequirementLabel(req))
		}
		elsewhere++
	case p.CapabilityUnavailable:
		// Its own unavailability counts toward the target only when the
		// filter matches this Runner's platform (or there is no filter).
		// A known platform that differs from the filter is excluded under
		// the same rule as any other Runner whose known platform is not
		// the filtered one — it is never absence evidence, but it is also
		// not a reason to keep the conclusion unknown.
		if platform == "" || platform == currentPlatform {
			unavailable++
		}
	default:
		// Same rule: when the filter names another known platform, this
		// Runner's state — even unknown — says nothing about the filtered
		// platform and is excluded like any other known foreign Runner.
		if platform == "" || platform == currentPlatform {
			unknown++
		}
	}
	switch {
	case ready > 0:
		return fmt.Sprintf("Online capability view: %d online Runner(s) currently report this capability ready; the handoff can flow to them.", ready), ""
	case elsewhere > 0:
		return fmt.Sprintf("Online capability view: %d online Runner(s) currently report this capability ready on other platforms; the platform filter %s currently excludes them.", elsewhere, platform), ""
	case unavailable > 0 && unknown == 0:
		// Every online Runner's state is known and none matches: the only
		// case that may state a verified absence. Without a platform
		// narrowing this is the fleet-wide gap; with one, it is scoped.
		if platform != "" {
			return fmt.Sprintf("Online capability view: no Runner for platform %s currently reports this capability ready and all %d known Runner(s) report it unavailable.", platform, unavailable), ""
		}
		return fmt.Sprintf("Online capability view: all %d online Runner(s) (including this one) report this capability unavailable; reassignment cannot resolve this gap.", unavailable), ""
	default:
		return fmt.Sprintf("Online capability view: no verified matching Runner is currently online (%d report unavailable, %d unknown). "+capabilityViewUnknownTail, unavailable, unknown), ""
	}
}

// capabilityRequirementLabel is the bounded human wording for one accepted
// requirement; its id is already restricted by protocol validation.
func capabilityRequirementLabel(req *p.CapabilityRequirement) string {
	if req.Kind == p.CapabilityKindEntry {
		return "entry " + req.ID
	}
	return "model login " + req.ID
}

// Fixed, bounded tails shared by every unknown conclusion: a failed,
// malformed or missing view never claims a network-wide absence.
const (
	capabilityViewUnknownClient = "Online capability view unavailable: this Runner's client does not expose the online capability query. " + capabilityViewUnknownTail + " The platform wait proceeds with the ordinary reassignment behavior."
	capabilityViewUnknownTail   = "Availability is unknown; do not infer that no Runner has the capability."
)

// runnerCapabilityState reads one requirement's observed state from one
// Runner's capability block through the shared protocol matcher: one
// shared fact source for Server and Team. An absent block, provider or
// entry stays unknown: it is never ready and never unavailable. The
// retired entry/platform-verify empty probe (#1187) never matches: an old
// Runner's reported readiness for it reads as unknown, so it can neither
// satisfy a wait nor drive a ready suggestion.
func runnerCapabilityState(cap *p.RunnerCapabilities, req *p.CapabilityRequirement) string {
	return p.CapabilityState(cap, req)
}
