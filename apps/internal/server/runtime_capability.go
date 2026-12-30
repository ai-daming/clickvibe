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
// The contract is deliberately built on the existing facts instead of a
// second capability store:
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
// Request-specific wait/platform eligibility: RuntimeCapabilityScope carries
// the optional platform restriction and #1064 single capability requirement
// of a platform-stage wait (runtimeCapabilityScopeFromWait). A scope only
// narrows eligibility; it never reads lease or load state. The request's own
// declared platform remains the existing #1022 platformDispatchBlock gate.

import (
	"fmt"
	"sort"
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
	RuntimeCapabilityReasonWaitCapabilityUnavailable RuntimeCapabilityReason = "wait-capability-unavailable"
	RuntimeCapabilityReasonWaitCapabilityUnknown     RuntimeCapabilityReason = "wait-capability-unknown"
	RuntimeCapabilityReasonWaitCapabilityInvalid     RuntimeCapabilityReason = "wait-capability-invalid"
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

// RuntimeCapabilityScope narrows eligibility without adding a second
// requirement source: an optional platform (effective platform must match;
// unknown platform never matches a non-empty platform) and an optional #1064
// wait capability requirement.
type RuntimeCapabilityScope struct {
	Platform       string                   `json:"platform,omitempty"`
	WaitCapability *p.CapabilityRequirement `json:"wait_capability,omitempty"`
}

// RuntimeCapabilityFact is the shared read model for one project's
// runtime capability coverage at one instant. Blocked is true only when the
// project actually requires something (a resolved model target or a scoped
// wait capability) and no online Runner satisfies the full requirement under
// the scope. Runners includes every registered Runner (online and offline)
// so callers can show the checked fleet without a second registry read.
type RuntimeCapabilityFact struct {
	Project        string                         `json:"project"`
	Platform       string                         `json:"platform,omitempty"`
	WaitCapability *p.CapabilityRequirement       `json:"wait_capability,omitempty"`
	Requirements   []RuntimeCapabilityRequirement `json:"requirements,omitempty"`
	Runners        []RuntimeCapabilityRunnerFact  `json:"runners"`
	Blocked        bool                           `json:"blocked"`
	Signature      string                         `json:"signature,omitempty"`
}

// Required reports whether this fact imposed any runtime capability
// requirement at all. A project with no requirement is never blocked.
func (f RuntimeCapabilityFact) Required() bool {
	return len(f.Requirements) > 0 || f.WaitCapability != nil || f.Blocked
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
func (s *Server) RuntimeCapability(project string, scope RuntimeCapabilityScope) (RuntimeCapabilityFact, error) {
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
	return runtimeCapabilityFact(cat, project, online, offline, scope), nil
}

// runtimeCapabilityScopeFromWait projects the persisted platform-stage
// wait's platform/capability restriction into the scope consumed by the
// predicate. Other waits have no platform-capability constraint.
func runtimeCapabilityScopeFromWait(w *extWait) RuntimeCapabilityScope {
	if w == nil || w.Stage != p.WaitStagePlatform {
		return RuntimeCapabilityScope{}
	}
	return RuntimeCapabilityScope{Platform: w.Platform, WaitCapability: cloneCapabilityRequirement(w.Capability)}
}

func cloneCapabilityRequirement(r *p.CapabilityRequirement) *p.CapabilityRequirement {
	if r == nil {
		return nil
	}
	cp := *r
	return &cp
}

// runtimeModelFailure is the structured form of one failed #1082 model
// match. State/Message reproduce the existing #1082 contract exactly so the
// config-time gate and this runtime predicate cannot drift in behavior.
type runtimeModelFailure struct {
	State   string
	Reason  RuntimeCapabilityReason
	Cause   string
	Message string
}

// modelCapabilityFailure is the one extracted CLI → model matcher behind
// both #1082's modelSatisfies and the #1085 runtime fact. It never treats an
// unknown fact as satisfied.
func modelCapabilityFailure(caps *p.RunnerCapabilities, m *p.IdentityModel) (bool, runtimeModelFailure) {
	if m == nil || m.CLI == "" {
		return true, runtimeModelFailure{}
	}
	var tool *p.CLIToolObservation
	if caps != nil {
		for i := range caps.CLITools {
			if caps.CLITools[i].Name == m.CLI {
				tool = &caps.CLITools[i]
				break
			}
		}
	}
	if tool == nil {
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonCLIUnknown,
			Message: "未上报 CLI " + m.CLI + " 的探测结果（旧 Runner 或探针未完成）",
		}
	}
	if tool.State != p.ObservationAvailable {
		fallback := ""
		if tool.State == p.ObservationUnavailable {
			fallback = p.CLIReasonNotFound
		}
		cause, reasonText := runtimeCapabilityReasonText(tool.Reason, fallback)
		code := RuntimeCapabilityReasonCLIUnknown
		if tool.State == p.ObservationUnavailable {
			code = RuntimeCapabilityReasonCLIUnavailable
		}
		return false, runtimeModelFailure{
			State:   tool.State,
			Reason:  code,
			Cause:   cause,
			Message: "CLI " + m.CLI + " 不可用（" + reasonText + "）",
		}
	}
	switch {
	case tool.Auth == nil:
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonAuthUnknown,
			Message: "CLI " + m.CLI + " 认证状态未知（未上报 auth 子观测）",
		}
	case tool.Auth.State != p.AuthConfigured:
		if tool.Auth.State == p.AuthUnknown {
			cause, reasonText := runtimeCapabilityReasonText(tool.Auth.Reason, p.CapabilityReasonProbeFailed)
			return false, runtimeModelFailure{
				State:   p.CapabilityUnknown,
				Reason:  RuntimeCapabilityReasonAuthUnknown,
				Cause:   cause,
				Message: "CLI " + m.CLI + " 认证状态未知（" + reasonText + "）",
			}
		}
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonAuthMissing,
			Message: "CLI " + m.CLI + " 缺少登录/认证配置",
		}
	}
	switch {
	case tool.Sandbox == nil:
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonSandboxUnknown,
			Message: "CLI " + m.CLI + " 沙箱自检状态未知（未上报 sandbox 子观测）",
		}
	case tool.Sandbox.State != p.ObservationAvailable:
		fallback := p.CLIReasonSandboxRefused
		if tool.Sandbox.State == p.ObservationUnknown {
			fallback = p.CapabilityReasonProbeFailed
		}
		cause, reasonText := runtimeCapabilityReasonText(tool.Sandbox.Reason, fallback)
		code := RuntimeCapabilityReasonSandboxUnknown
		if tool.Sandbox.State != p.ObservationUnknown {
			code = RuntimeCapabilityReasonSandboxUnavailable
		}
		return false, runtimeModelFailure{
			State:   tool.Sandbox.State,
			Reason:  code,
			Cause:   cause,
			Message: "CLI " + m.CLI + " 沙箱自检未通过（" + reasonText + "）",
		}
	}
	if m.Model == "" {
		return true, runtimeModelFailure{}
	}
	var catalog *p.CLIModels
	if caps != nil {
		for i := range caps.ModelCatalog {
			if caps.ModelCatalog[i].CLI == m.CLI {
				catalog = &caps.ModelCatalog[i]
				break
			}
		}
	}
	if catalog == nil {
		return false, runtimeModelFailure{
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonModelCatalogUnknown,
			Message: "未上报 CLI " + m.CLI + " 的可用模型清单",
		}
	}
	for _, name := range catalog.Models {
		if name == m.Model {
			return true, runtimeModelFailure{}
		}
	}
	return false, runtimeModelFailure{
		State:   p.CapabilityUnavailable,
		Reason:  RuntimeCapabilityReasonModelMissing,
		Message: "缺少模型 " + m.Model,
	}
}

// safeRuntimeCapabilityCause accepts only the protocol's fixed probe reason
// tokens; any other text is never copied into the structured diagnostic.
func safeRuntimeCapabilityCause(s string) string {
	if s == "" {
		return ""
	}
	for _, known := range p.CLIProbeReasons() {
		if s == known {
			return s
		}
	}
	return ""
}

// runtimeCapabilityReasonText returns the redacted structured cause and the
// display token for an observation reason. Wire validation already keeps
// stored reasons to the fixed enum; this second boundary keeps a malformed
// or legacy in-memory block from leaking free text into either field.
func runtimeCapabilityReasonText(reason, fallback string) (cause, text string) {
	if cause := safeRuntimeCapabilityCause(reason); cause != "" {
		return cause, cause
	}
	if reason == "" {
		return "", fallback
	}
	return "", "[redacted]"
}

func runtimeCapabilityRequirementList(reqs []modelRequirement) []RuntimeCapabilityRequirement {
	out := make([]RuntimeCapabilityRequirement, 0, len(reqs))
	for _, r := range activeRequirements(reqs) {
		out = append(out, RuntimeCapabilityRequirement{Identity: r.ID, CLI: r.Model.CLI, Model: r.Model.Model})
	}
	sortRuntimeCapabilityRequirements(out)
	return slicesCompactRuntimeRequirements(out)
}

func sortRuntimeCapabilityRequirements(out []RuntimeCapabilityRequirement) {
	sort.Slice(out, func(i, j int) bool {
		if out[i].Identity != out[j].Identity {
			return out[i].Identity < out[j].Identity
		}
		if out[i].CLI != out[j].CLI {
			return out[i].CLI < out[j].CLI
		}
		return out[i].Model < out[j].Model
	})
}

func slicesCompactRuntimeRequirements(in []RuntimeCapabilityRequirement) []RuntimeCapabilityRequirement {
	if len(in) == 0 {
		return nil
	}
	out := in[:1]
	for _, r := range in[1:] {
		if r != out[len(out)-1] {
			out = append(out, r)
		}
	}
	return out
}

func mergeRuntimeCapabilityRequirements(groups ...[]RuntimeCapabilityRequirement) []RuntimeCapabilityRequirement {
	var all []RuntimeCapabilityRequirement
	for _, g := range groups {
		all = append(all, g...)
	}
	sortRuntimeCapabilityRequirements(all)
	return slicesCompactRuntimeRequirements(all)
}

func runtimeCapabilityWaitDiagnostic(runnerID string, caps *p.RunnerCapabilities, req p.CapabilityRequirement) *RuntimeCapabilityDiagnostic {
	if err := req.Validate(); err != nil {
		return &RuntimeCapabilityDiagnostic{
			Runner:  runnerID,
			Reason:  RuntimeCapabilityReasonWaitCapabilityInvalid,
			Message: p.Diagnostic("所需等待能力要求无效"),
		}
	}
	state, why := capabilityObservation(caps, req)
	if state == p.CapabilityReady {
		return nil
	}
	code := RuntimeCapabilityReasonWaitCapabilityUnknown
	if state == p.CapabilityUnavailable {
		code = RuntimeCapabilityReasonWaitCapabilityUnavailable
	}
	msg := "所需能力 " + capabilityRequirementText(req)
	if why != "" {
		msg += " 未就绪（" + why + "）"
	} else {
		msg += " 不可用"
	}
	return &RuntimeCapabilityDiagnostic{
		Runner:  runnerID,
		State:   state,
		Reason:  code,
		Cause:   capabilityObservationCause(caps, req),
		Message: p.Diagnostic(msg),
	}
}

func capabilityObservationCause(c *p.RunnerCapabilities, req p.CapabilityRequirement) string {
	if c == nil {
		return ""
	}
	switch req.Kind {
	case p.CapabilityKindModelLogin:
		for _, m := range c.ModelLogins {
			if m.ID == req.ID {
				return safeRuntimeCapabilityCause(m.Reason)
			}
		}
	case p.CapabilityKindEntry:
		if req.ID == "intake" {
			if c.Intake != nil {
				return safeRuntimeCapabilityCause(c.Intake.Reason)
			}
			return ""
		}
		for _, e := range c.Entries {
			if e.ID == req.ID {
				return safeRuntimeCapabilityCause(e.Reason)
			}
		}
	}
	return ""
}

func runtimePlatformScopeDiagnostic(runnerID, runnerPlatform, required string) *RuntimeCapabilityDiagnostic {
	if runnerPlatform == "" {
		return &RuntimeCapabilityDiagnostic{
			Runner:  runnerID,
			State:   p.CapabilityUnknown,
			Reason:  RuntimeCapabilityReasonPlatformUnknown,
			Message: p.Diagnostic("Runner 平台未知，无法确认满足所需平台 " + required),
		}
	}
	return &RuntimeCapabilityDiagnostic{
		Runner:  runnerID,
		Reason:  RuntimeCapabilityReasonPlatformMismatch,
		Message: p.Diagnostic("Runner 平台 " + runnerPlatform + " 不满足所需平台 " + required),
	}
}

func runtimeCapabilityFact(cat identityCatalog, project string, online []onlineCapabilityEntry, offline []string, scope RuntimeCapabilityScope) RuntimeCapabilityFact {
	online = append([]onlineCapabilityEntry(nil), online...)
	offline = append([]string(nil), offline...)
	sort.Slice(online, func(i, j int) bool { return online[i].ID < online[j].ID })
	sort.Strings(offline)

	fact := RuntimeCapabilityFact{
		Project:        project,
		Platform:       scope.Platform,
		WaitCapability: cloneCapabilityRequirement(scope.WaitCapability),
		Runners:        make([]RuntimeCapabilityRunnerFact, 0, len(online)+len(offline)),
	}

	active := scope.WaitCapability != nil
	baseTargets := runtimeCapabilityRequirementList(projectRequirements(cat, project, nil))
	if len(baseTargets) > 0 {
		active = true
	}
	onlineTargets := make([][]RuntimeCapabilityRequirement, len(online))
	onlineReqs := make([][]modelRequirement, len(online))
	for i, e := range online {
		reqs := projectRequirements(cat, project, cat.RunnerDefaults[e.ID])
		onlineReqs[i] = reqs
		onlineTargets[i] = runtimeCapabilityRequirementList(reqs)
		if len(onlineTargets[i]) > 0 {
			active = true
		}
	}
	var allTargets [][]RuntimeCapabilityRequirement
	allTargets = append(allTargets, baseTargets)
	allTargets = append(allTargets, onlineTargets...)
	if active {
		for _, id := range offline {
			allTargets = append(allTargets, runtimeCapabilityRequirementList(projectRequirements(cat, project, cat.RunnerDefaults[id])))
		}
		fact.Requirements = mergeRuntimeCapabilityRequirements(allTargets...)
	}

	for i, e := range online {
		rf := RuntimeCapabilityRunnerFact{ID: e.ID, Online: true, Platform: e.Platform}
		platformOK := true
		if active && scope.Platform != "" && e.Platform != scope.Platform {
			platformOK = false
			if d := runtimePlatformScopeDiagnostic(e.ID, e.Platform, scope.Platform); d != nil {
				rf.Diagnostics = append(rf.Diagnostics, *d)
			}
		}
		if platformOK && scope.WaitCapability != nil {
			if d := runtimeCapabilityWaitDiagnostic(e.ID, e.Capabilities, *scope.WaitCapability); d != nil {
				rf.Diagnostics = append(rf.Diagnostics, *d)
			}
		}
		if platformOK && active {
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
	line("platform", fact.Platform)
	if fact.WaitCapability != nil {
		line("wait", fact.WaitCapability.Kind, fact.WaitCapability.ID)
	} else {
		line("wait")
	}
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
