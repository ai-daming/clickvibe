package protocol

import "slices"

// Issue #1064 wave 1: the shared, non-sensitive capability skeleton for
// online Runners. This wave pins only the data shapes and their validation;
// probing, heartbeat/reporting wiring, Server persistence, dispatch and
// display belong to later waves.
//
// Three facts travel, all additive and backward compatible:
//
//   - RunnerCapabilities rides RunnerSnapshot (Capabilities, additive).
//     Older Runners omit it and every missing field reads as unknown —
//     never as "unavailable" and never as "ready". The platform reuses the
//     existing RunnerPlatform validation; model logins and the Intake
//     entry use restricted identifiers and a fixed state enum; a failed
//     capability observation keeps only a bounded, fixed, verifiable safe
//     reason enum — no free-form diagnostics travel on this wire.
//   - OnlineCapabilityFacts is the Server-side claim/dispatch fact list of
//     all online Runners' capabilities. A nil Runners slice reads as
//     unknown (an older Server that cannot answer); a non-nil empty slice
//     is a successful listing with zero capable Runners. Runners are
//     identified only by their existing RunnerSnapshot ID — no new
//     identity is introduced.
//   - WaitFailure gains one optional CapabilityRequirement for status
//     "wait": the single capability whose absence blocked the run. Legacy
//     wait results omit it and keep their current meaning.
//
// No capability state here is ever an exemption, and nothing in this file
// carries credentials, tokens, account identifiers or host paths.

// CapabilityState values name an observed capability's availability.
// Absence of the field itself stays unknown: unknown is never a satisfied
// mandatory condition and never a failure. An explicit CapabilityUnknown
// entry exists so a probe that ran and could not conclude can say so with
// its fixed reason, instead of being silently conflated with absence.
const (
	CapabilityReady       = "ready"       // observed available on this Runner now
	CapabilityUnavailable = "unavailable" // observed absent or refusing on this Runner now
	CapabilityUnknown     = "unknown"     // the probe ran but could not conclude
)

// CapabilityReason values are the only diagnostics a capability report may
// carry, and only with CapabilityUnknown. They are a fixed enum of
// verifiable, non-sensitive causes: a probe that could not complete, and a
// Runner build that cannot observe this capability at all. No error text,
// no paths, no host facts. A ready or unavailable state carries no reason:
// a concluded observation needs no diagnostic, and an unavailable one is
// allowed an empty reason by contract.
const (
	// CapabilityReasonProbeFailed: the real-time probe or query did not
	// complete cleanly, so availability stays unknown.
	CapabilityReasonProbeFailed = "probe-failed"
	// CapabilityReasonProbeUnsupported: this Runner build has no observer
	// for the capability, so it can never report it as ready.
	CapabilityReasonProbeUnsupported = "probe-unsupported"
)

// CapabilityKind values name the one capability a WaitFailure requires.
const (
	// CapabilityKindModelLogin: a ready model login for one provider.
	CapabilityKindModelLogin = "model-login"
	// CapabilityKindEntry: one usable entry point, identified by ID.
	CapabilityKindEntry = "entry"
	// TaskServicesEntry identifies the isolated project-check runtime.
	TaskServicesEntry = "task-services"
)

// Trusted fixed public identifiers. Provider and entry names are never
// free strings on this wire: a report may only name the providers the
// platform actually knows (the exact values DetectProvider emits) and the
// entries it actually hosts. Anything else is refused before it can
// impersonate a capability.
var (
	trustedProviderIDs = []string{"zhipu", "openai", "anthropic"}
	trustedEntryIDs    = []string{"intake", "platform-verify"}
)

// ValidModelLoginID reports whether s is a trusted public provider ID.
func ValidModelLoginID(s string) bool { return slices.Contains(trustedProviderIDs, s) }

// ValidEntryID reports whether s is a trusted public entry ID.
func ValidEntryID(s string) bool { return slices.Contains(trustedEntryIDs, s) }

// ValidCapabilityState reports whether s is a wire-valid state value.
func ValidCapabilityState(s string) bool {
	return s == CapabilityReady || s == CapabilityUnavailable || s == CapabilityUnknown
}

// ValidCapabilityReason reports whether s is a wire-valid diagnostic
// reason. Anything else — including free text — is rejected.
func ValidCapabilityReason(s string) bool {
	return s == CapabilityReasonProbeFailed || s == CapabilityReasonProbeUnsupported
}

// ValidCapabilityKind reports whether s is a wire-valid requirement kind.
func ValidCapabilityKind(s string) bool {
	return s == CapabilityKindModelLogin || s == CapabilityKindEntry
}

// ValidRequirementID reports whether s is a trusted identifier for kind.
func ValidRequirementID(kind, id string) bool {
	switch kind {
	case CapabilityKindModelLogin:
		return ValidModelLoginID(id)
	case CapabilityKindEntry:
		return id == TaskServicesEntry || ValidEntryID(id)
	default:
		return false
	}
}

// ModelLoginCapability is one provider's observed login availability. ID
// is a trusted public provider identifier (ValidModelLoginID); it never
// carries account or credential material.
type ModelLoginCapability struct {
	ID    string `json:"id"`
	State string `json:"state"`
	// Reason is a CapabilityReason value and is set only when State is
	// CapabilityUnavailable. A ready capability never carries a reason.
	Reason string `json:"reason,omitempty"`
}

// IntakeCapability is the Intake entry's observed availability on this
// Runner. nil on RunnerCapabilities stays unknown.
type IntakeCapability struct {
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// EntryCapability is one general entry point's observed availability on this
// Runner, beyond the dedicated Intake field. ID is a trusted public entry
// identifier (ValidEntryID: "intake" is reported through the dedicated
// Intake field, "platform-verify" through this list); it never carries
// account or credential material.
type EntryCapability struct {
	ID string `json:"id"`
	// State and Reason follow the same observation contract as every other
	// capability: concluded states carry no reason, unknown carries exactly
	// one fixed reason.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// RunnerCapabilities is the optional capability block of one online
// Runner. The zero Platform and nil Intake read as unknown; a Runner that
// reports nothing omits the whole block.
type RunnerCapabilities struct {
	// Platform reuses the existing RunnerPlatform wire validation: a
	// malformed value is not sent, so nil stays unknown.
	Platform *RunnerPlatform `json:"platform,omitempty"`
	// ModelLogins lists observed per-provider login availability. Unknown
	// providers are simply absent from this list; an absent list means no
	// login state was reported at all.
	ModelLogins []ModelLoginCapability `json:"model_logins,omitempty"`
	// Intake is the Intake entry's observed availability; nil stays
	// unknown.
	Intake *IntakeCapability `json:"intake,omitempty"`
	// Entries lists observed general entry points (e.g. platform-verify).
	// Unknown entries are absent; an absent list means no entry state was
	// reported at all.
	Entries []EntryCapability `json:"entries,omitempty"`

	// TaskServices is additive because older Servers reject unknown IDs in
	// Entries. An absent observation is unknown.
	TaskServices string `json:"task_services,omitempty"`

	// CLITools lists the probed AI CLI observations (#1079): availability,
	// version, auth/config state and sandbox launchability per trusted CLI
	// (claude / codex / pi). Absent list reads as not reported. All fields
	// omitempty for backward compatibility with both older Runners and
	// older Servers.
	CLITools []CLIToolObservation `json:"cli_tools,omitempty"`
	// ModelCatalog lists each CLI's observed available models, the
	// "Agent CLI tool → models" two-level structure (#1079). Absent list
	// reads as not reported; a present entry with an empty Models slice
	// reads as "no models observed".
	ModelCatalog []CLIModels `json:"model_catalog,omitempty"`
	// CustomPaths lists observations of locally declared custom path
	// supplements (#1079), correlated by Kind plus zero-based
	// configuration Index; the configured paths themselves never travel.
	CustomPaths []PathObservation `json:"custom_paths,omitempty"`
}

// Validate checks one capability block's structure. It reports the first
// structural problem found; semantics (whether a state is current) stay
// with the Reporter wave.
func (c RunnerCapabilities) Validate() error {
	if c.TaskServices != "" && c.TaskServices != CapabilityReady && c.TaskServices != CapabilityUnavailable {
		return errCapability("invalid task services state")
	}
	if c.Platform != nil {
		if _, ok := ParseRunnerPlatform(c.Platform.String()); !ok {
			return errCapability("invalid platform")
		}
	}
	seen := make(map[string]bool, len(c.ModelLogins))
	for _, m := range c.ModelLogins {
		if !ValidModelLoginID(m.ID) {
			return errCapability("untrusted model login id")
		}
		if seen[m.ID] {
			return errCapability("duplicate model login id")
		}
		seen[m.ID] = true
		if err := validateCapabilityObservation(m.State, m.Reason); err != nil {
			return err
		}
	}
	if c.Intake != nil {
		if err := validateCapabilityObservation(c.Intake.State, c.Intake.Reason); err != nil {
			return err
		}
	}
	seenEntries := make(map[string]bool, len(c.Entries))
	for _, e := range c.Entries {
		if !ValidEntryID(e.ID) || e.ID == "intake" {
			return errCapability("untrusted entry id")
		}
		if seenEntries[e.ID] {
			return errCapability("duplicate entry id")
		}
		seenEntries[e.ID] = true
		if err := validateCapabilityObservation(e.State, e.Reason); err != nil {
			return err
		}
	}
	if err := extendRunnerCapabilitiesValidate(c); err != nil {
		return err
	}
	return nil
}

// validateCapabilityObservation enforces the state/reason contract:
// a concluded observation (ready or unavailable) carries no reason —
// unavailable is explicitly allowed an empty reason — and only an
// explicitly unknown observation carries one of the fixed reasons.
func validateCapabilityObservation(state, reason string) error {
	if !ValidCapabilityState(state) {
		return errCapability("invalid capability state")
	}
	switch state {
	case CapabilityUnknown:
		if !ValidCapabilityReason(reason) {
			return errCapability("unknown capability requires a fixed reason")
		}
	default: // ready, unavailable
		if reason != "" {
			return errCapability("concluded capability must not carry a reason")
		}
	}
	return nil
}

type capabilityError string

func (e capabilityError) Error() string { return "runner capabilities: " + string(e) }

func errCapability(msg string) error { return capabilityError(msg) }

// CapabilityState is the one shared matcher over a Runner's reported
// capability block: it answers one CapabilityRequirement with exactly one
// wire state — CapabilityReady, CapabilityUnavailable or
// CapabilityUnknown. Any gap is unknown: a nil block, an invalid or
// unsatisfied requirement, a provider or entry absent from the report, and
// an explicitly unknown observation all read as CapabilityUnknown and are
// never conflated with ready or unavailable. Server dispatch/handoff and
// Team-side explanations must match through this function, so every
// consumer shares one fact source and one ID/state rule.
func CapabilityState(cap *RunnerCapabilities, req *CapabilityRequirement) string {
	if cap == nil || req == nil || !ValidRequirementID(req.Kind, req.ID) {
		return CapabilityUnknown
	}
	switch req.Kind {
	case CapabilityKindModelLogin:
		for _, m := range cap.ModelLogins {
			if m.ID == req.ID {
				return m.State
			}
		}
	case CapabilityKindEntry:
		if req.ID == TaskServicesEntry {
			if cap.TaskServices == CapabilityReady || cap.TaskServices == CapabilityUnavailable {
				return cap.TaskServices
			}
			return CapabilityUnknown
		}
		// The entry/platform-verify empty probe is retired (#1187): an old
		// Runner's reported readiness for it never satisfies a wait.
		if req.IsLegacyPlatformVerify() {
			return CapabilityUnknown
		}
		if req.ID == "intake" {
			if cap.Intake != nil {
				return cap.Intake.State
			}
			return CapabilityUnknown
		}
		for _, e := range cap.Entries {
			if e.ID == req.ID {
				return e.State
			}
		}
	}
	return CapabilityUnknown
}

// OnlineRunnerCapabilities is one online Runner's entry in the Server's
// claim/dispatch capability facts. ID is the Runner's existing
// RunnerSnapshot ID; Capabilities nil reads as unknown (the Runner has not
// reported capabilities).
type OnlineRunnerCapabilities struct {
	ID           string              `json:"id"`
	Capabilities *RunnerCapabilities `json:"capabilities,omitempty"`
}

// OnlineCapabilityFacts is the online capability view the claim/dispatch
// facts carry. Runners nil is unknown — an older Server that cannot
// produce the view; a non-nil empty slice is a successful listing with no
// online Runners. The two are never conflated.
type OnlineCapabilityFacts struct {
	Runners []OnlineRunnerCapabilities `json:"runners"`
}

// Validate checks the view's structure: every listed Runner carries its
// existing ID and, when present, a valid capability block.
func (f OnlineCapabilityFacts) Validate() error {
	seen := make(map[string]bool, len(f.Runners))
	for _, r := range f.Runners {
		if r.ID == "" {
			return errCapability("missing runner id")
		}
		if seen[r.ID] {
			return errCapability("duplicate runner id")
		}
		seen[r.ID] = true
		if r.Capabilities != nil {
			if err := r.Capabilities.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}

// CapabilityRequirement is WaitFailure's optional single capability
// requirement: the one capability whose absence blocked the run. Legacy
// wait results omit it and keep their current meaning exactly.
type CapabilityRequirement struct {
	// Kind is CapabilityKindModelLogin or CapabilityKindEntry.
	Kind string `json:"kind"`
	// ID is the restricted provider identifier for CapabilityKindModelLogin
	// and the restricted entry identifier for CapabilityKindEntry; it is
	// always required and never carries credentials or host facts.
	ID string `json:"id"`
}

// IsLegacyPlatformVerify reports whether this requirement targets the
// retired entry/platform-verify empty-probe capability (#1187). The empty
// probe is retired: old Runners may still report it and old persisted waits
// may still require it, but it must never satisfy a wait again. Nil-safe.
func (r *CapabilityRequirement) IsLegacyPlatformVerify() bool {
	return r != nil && r.Kind == CapabilityKindEntry && r.ID == PlatformVerifyEntry
}

// Validate checks one requirement's structure.
func (r CapabilityRequirement) Validate() error {
	if !ValidCapabilityKind(r.Kind) {
		return errCapability("invalid requirement kind")
	}
	if !ValidRequirementID(r.Kind, r.ID) {
		return errCapability("untrusted requirement id")
	}
	return nil
}
