package server

// Issue #1085 wave 1: the shared runtime-capability predicate, fact and
// diagnostic contract for §4.3.2 of
// docs/design/team-identities-and-capabilities.zh-CN.md.
//
// This wave establishes only the shared contract and its tests. It does NOT
// wire claim dispatch, Web status population, the connector, Feishu dedup
// or the alert lifecycle; the proposed integration seams are documented in
// docs/design/runtime-capability-1085.md and summarized here.
//
// The contract is deliberately scoped to model capability and built on the
// existing facts instead of a second capability store:
//
//   - Required model targets are resolved through #1082's four-tier
//     projectRequirements fold (GlobalDefault / RunnerDefaults / project
//     default / identity+overlay), per candidate Runner because a Runner's
//     own default tier is part of that fold.
//   - Matching is #1079/#1082's exact CLI → model check with concluded auth
//     and sandbox sub-observations. Unknown facts (old Runner, missing
//     sub-observation, absent model catalog) never satisfy a requirement.
//   - Runners come from the one existing heartbeat registry via
//     runnerFacts(): online/offline is liveness (health) only. Capacity,
//     active count and lease/queue load are NOT part of this fact and never
//     turn a healthy Runner into an incapable one — dispatch availability is
//     a separate question the claim path answers.
//   - Diagnostics carry a stable reason code plus an optional fixed protocol
//     cause token and a bounded, redacted display message. No free-form
//     error text, path or credential enters the structured contract; the
//     deterministic Signature changes only when the checked requirement or
//     Runner facts change, so a following wave can dedup alerts on it.
//
// Model source acknowledgement: claim execution currently freezes the
// identity snapshot through freezeIdentitySnapshot → assembleIdentityPreview
// → effectiveOverlay, which resolves only the identity's own Model plus the
// project overlay (resolveEffectiveModel) and leaves a nil model when both
// are empty (Team then falls back to the Runner-local configured command).
// The #1082 config gate and this contract's catalog-backed requirements use
// the four-tier projectRequirements fold, including GlobalDefault,
// ProjectIdentities.Default and RunnerDefaults. A following wave that wires
// the claim gate must reconcile those two sources deliberately rather than
// assuming the frozen snapshot already carries the four-tier value.
//
// Request-specific eligibility stays outside this fact: the request's own
// declared platform remains the existing #1022 platformDispatchBlock gate,
// and a platform-stage wait's capability restriction is checked by the
// existing #1064 wait checks at their existing entry points. This fact is
// the model-capability coverage of the project's fleet only; a following
// wave composes those existing checks instead of a second predicate here.

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// RuntimeCapabilityReason is a stable, redacted reason code for one Runner's
// failure to serve a runtime capability requirement. It is the structured
// value a UI or alert dedup may key on; human wording lives in Message.
type RuntimeCapabilityReason string

const (
	RuntimeCapabilityReasonRunnerOffline             RuntimeCapabilityReason = "runner-offline"
	RuntimeCapabilityReasonPlatformMismatch          RuntimeCapabilityReason = "platform-mismatch"
	RuntimeCapabilityReasonPlatformUnknown           RuntimeCapabilityReason = "platform-unknown"
	RuntimeCapabilityReasonCLIUnknown                RuntimeCapabilityReason = "cli-unknown"
	RuntimeCapabilityReasonCLIUnavailable            RuntimeCapabilityReason = "cli-unavailable"
	RuntimeCapabilityReasonAuthMissing               RuntimeCapabilityReason = "auth-missing"
	RuntimeCapabilityReasonAuthUnknown               RuntimeCapabilityReason = "auth-unknown"
	RuntimeCapabilityReasonSandboxUnknown            RuntimeCapabilityReason = "sandbox-unknown"
	RuntimeCapabilityReasonSandboxUnavailable        RuntimeCapabilityReason = "sandbox-unavailable"
	RuntimeCapabilityReasonModelCatalogUnknown       RuntimeCapabilityReason = "model-catalog-unknown"
	RuntimeCapabilityReasonModelMissing              RuntimeCapabilityReason = "model-missing"
)

// RuntimeCapabilityRequirement is one resolved identity model target: the
// identity that needs it, the agent CLI and (when required) the concrete
// model. It is the JSON-safe projection of #1082's modelRequirement.
type RuntimeCapabilityRequirement struct {
	Identity string `json:"identity"`
	CLI      string `json:"cli"`
	Model    string `json:"model,omitempty"`
}

// RuntimeCapabilityDiagnostic explains one checked Runner's failure. Reason
// is the stable code; Cause is one of the protocol's fixed probe reason
// tokens when applicable; State preserves the #1082 observation state
// (unknown/unavailable/offline) when the failure came from an observation;
// Message is bounded and redacted for direct display.
type RuntimeCapabilityDiagnostic struct {
	Runner   string                  `json:"runner"`
	Identity string                  `json:"identity,omitempty"`
	CLI      string                  `json:"cli,omitempty"`
	Model    string                  `json:"model,omitempty"`
	State    string                  `json:"state,omitempty"`
	Reason   RuntimeCapabilityReason `json:"reason"`
	Cause    string                  `json:"cause,omitempty"`
	Message  string                  `json:"message"`
}

// RuntimeCapabilityRunnerFact is one registered Runner's health and
// capability verdict. Online is heartbeat liveness only; load, capacity and
// active lease state deliberately do not participate. Diagnostics is empty
// exactly when Satisfied is true.
type RuntimeCapabilityRunnerFact struct {
	ID          string                        `json:"id"`
	Online      bool                          `json:"online"`
	Platform    string                        `json:"platform,omitempty"`
	Satisfied   bool                          `json:"satisfied"`
	Diagnostics []RuntimeCapabilityDiagnostic `json:"diagnostics,omitempty"`
}

// RuntimeCapabilityFact is the shared read model for one project's
// runtime model-capability coverage at one instant. Blocked is true only
// when the project actually requires resolved model targets and no online
// Runner satisfies the full requirement. Runners includes every registered
// Runner (online and offline) so callers can show the checked fleet without
// a second registry read.
type RuntimeCapabilityFact struct {
	Project      string                         `json:"project"`
	Requirements []RuntimeCapabilityRequirement `json:"requirements,omitempty"`
	Runners      []RuntimeCapabilityRunnerFact  `json:"runners"`
	Blocked      bool                           `json:"blocked"`
	Signature    string                         `json:"signature,omitempty"`
}

// Required reports whether this fact imposed any runtime capability
// requirement at all. A project with no requirement is never blocked.
func (f RuntimeCapabilityFact) Required() bool {
	return len(f.Requirements) > 0 || f.Blocked
}

// Runner returns one checked Runner's verdict by its existing Runner ID.
func (f RuntimeCapabilityFact) Runner(runnerID string) (RuntimeCapabilityRunnerFact, bool) {
	for _, r := range f.Runners {
		if r.ID == runnerID {
			return r, true
		}
	}
	return RuntimeCapabilityRunnerFact{}, false
}

// AllowsRunner is the request-local predicate over one already-computed
// fact: a project with no capability requirement allows any request; when a
// requirement exists, the requesting Runner must be an online registered
// Runner whose fact is Satisfied. Busy/loaded state is intentionally absent.
func (f RuntimeCapabilityFact) AllowsRunner(runnerID string) bool {
	if !f.Required() {
		return true
	}
	r, ok := f.Runner(runnerID)
	return ok && r.Online && r.Satisfied
}

// RuntimeCapability reads one project's runtime capability fact from the one
// identity catalog and heartbeat registry. Lock order matches the #1082
// gate: identities.mu -> runnersMu. It does not take the project lock and
// writes nothing.
func (s *Server) RuntimeCapability(project string) (RuntimeCapabilityFact, error) {
	if _, ok := s.projects[project]; !ok {
		return RuntimeCapabilityFact{}, fmt.Errorf("unknown project %q", project)
	}
	s.identitiesLock()
	cat, err := s.loadIdentitiesLocked()
	if err != nil {
		s.identitiesUnlock()
		return RuntimeCapabilityFact{}, err
	}
	online, offline := s.runnerFacts()
	s.identitiesUnlock()
	return runtimeCapabilityFact(cat, project, online, offline), nil
}

func runtimeCapabilityRequirementList(reqs []modelRequirement) []RuntimeCapabilityRequirement {
	out := make([]RuntimeCapabilityRequirement, 0, len(reqs))
	for _, r := range activeRequirements(reqs) {
		out = append(out, RuntimeCapabilityRequirement{Identity: r.ID, CLI: r.Model.CLI, Model: r.Model.Model})
	}
	return out
}

func compareRuntimeCapabilityRequirements(a, b RuntimeCapabilityRequirement) int {
	if c := strings.Compare(a.Identity, b.Identity); c != 0 {
		return c
	}
	if c := strings.Compare(a.CLI, b.CLI); c != 0 {
		return c
	}
	return strings.Compare(a.Model, b.Model)
}

// mergeRuntimeCapabilityRequirements is the ordered, deduplicated union of
// the per-Runner requirement lists behind the stable fact identity.
func mergeRuntimeCapabilityRequirements(groups ...[]RuntimeCapabilityRequirement) []RuntimeCapabilityRequirement {
	var all []RuntimeCapabilityRequirement
	for _, g := range groups {
		all = append(all, g...)
	}
	slices.SortFunc(all, compareRuntimeCapabilityRequirements)
	return slices.Compact(all)
}

func runtimeCapabilityFact(cat identityCatalog, project string, online []onlineCapabilityEntry, offline []string) RuntimeCapabilityFact {
	slices.SortFunc(online, func(a, b onlineCapabilityEntry) int { return strings.Compare(a.ID, b.ID) })
	slices.Sort(offline)

	fact := RuntimeCapabilityFact{
		Project: project,
		Runners: make([]RuntimeCapabilityRunnerFact, 0, len(online)+len(offline)),
	}

	// The requirement list is the union of the #1082 four-tier fold across
	// the project and each registered Runner's own default tier; the same
	// per-Runner fold drives the diagnostics below. Collected unsorted and
	// ordered once for the stable fact identity.
	active := false
	var targetGroups [][]RuntimeCapabilityRequirement
	appendTargets := func(reqs []modelRequirement) {
		targets := runtimeCapabilityRequirementList(reqs)
		if len(targets) > 0 {
			active = true
			targetGroups = append(targetGroups, targets)
		}
	}
	appendTargets(projectRequirements(cat, project, nil))
	onlineReqs := make([][]modelRequirement, len(online))
	for i, e := range online {
		onlineReqs[i] = projectRequirements(cat, project, cat.RunnerDefaults[e.ID])
		appendTargets(onlineReqs[i])
	}
	if active {
		for _, id := range offline {
			appendTargets(projectRequirements(cat, project, cat.RunnerDefaults[id]))
		}
		fact.Requirements = mergeRuntimeCapabilityRequirements(targetGroups...)
	}

	for i, e := range online {
		rf := RuntimeCapabilityRunnerFact{ID: e.ID, Online: true, Platform: e.Platform}
		if active {
			for _, r := range activeRequirements(onlineReqs[i]) {
				if ok, fail := modelCapabilityFailure(e.Capabilities, r.Model); !ok {
					rf.Diagnostics = append(rf.Diagnostics, RuntimeCapabilityDiagnostic{
						Runner:   e.ID,
						Identity: r.ID,
						CLI:      r.Model.CLI,
						Model:    r.Model.Model,
						State:    fail.State,
						Reason:   fail.Reason,
						Cause:    fail.Cause,
						Message:  p.Diagnostic("身份 " + r.ID + "：" + fail.Message),
					})
				}
			}
		}
		rf.Satisfied = len(rf.Diagnostics) == 0
		fact.Runners = append(fact.Runners, rf)
	}
	for _, id := range offline {
		fact.Runners = append(fact.Runners, RuntimeCapabilityRunnerFact{
			ID:        id,
			Online:    false,
			Satisfied: false,
			Diagnostics: []RuntimeCapabilityDiagnostic{{
				Runner:  id,
				State:   "offline",
				Reason:  RuntimeCapabilityReasonRunnerOffline,
				Message: "Runner 离线（超过心跳时限未上报），待上线后重新探测",
			}},
		})
	}

	if active {
		anySatisfied := false
		for _, r := range fact.Runners {
			if r.Online && r.Satisfied {
				anySatisfied = true
				break
			}
		}
		fact.Blocked = !anySatisfied
	}
	fact.Signature = runtimeCapabilitySignature(fact)
	return fact
}

// runtimeCapabilitySignature is the stable dedup identity of one fact. It
// hashes structured fields only (never display wording), so an unchanged
// mismatch keeps the same signature across restarts and wording edits while
// a Runner coming online, a capability change, a requirement change or a
// scope change produces a new signature.
func runtimeCapabilitySignature(fact RuntimeCapabilityFact) string {
	var b strings.Builder
	line := func(parts ...string) {
		for i, part := range parts {
			if i > 0 {
				b.WriteByte('\x1f')
			}
			b.WriteString(part)
		}
		b.WriteByte('\n')
	}
	line("project", fact.Project)
	line("blocked", strconv.FormatBool(fact.Blocked))
	for _, r := range fact.Requirements {
		line("req", r.Identity, r.CLI, r.Model)
	}
	for _, r := range fact.Runners {
		online := "offline"
		if r.Online {
			online = "online"
		}
		line("runner", r.ID, online, r.Platform, strconv.FormatBool(r.Satisfied))
		for _, d := range r.Diagnostics {
			line("diag", d.Identity, d.CLI, d.Model, d.State, string(d.Reason), d.Cause)
		}
	}
	return hash(b.String())
}
