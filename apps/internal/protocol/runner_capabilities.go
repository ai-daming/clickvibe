package protocol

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
// mandatory condition and never a failure.
const (
	CapabilityReady       = "ready"       // observed available on this Runner now
	CapabilityUnavailable = "unavailable" // observed absent or refusing on this Runner now
)

// CapabilityReason values are the only diagnostics a capability report may
// carry, and only with CapabilityUnavailable. They are a fixed enum of
// verifiable, non-sensitive causes: a probe that could not complete, and a
// Runner build that cannot observe this capability at all. No error text,
// no paths, no host facts.
const (
	// CapabilityReasonProbeFailed: the real-time probe or query did not
	// complete, so availability is unknown; the Runner reports
	// unavailable only as a conservative, non-assertive fact.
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
)

// validCapabilityID reports whether s is a restricted capability
// identifier: lowercase letters, digits and interior hyphens, bounded.
// Provider names ("zhipu", "anthropic") and entry identifiers ("intake")
// both follow this shape.
func validCapabilityID(s string) bool {
	if len(s) < 1 || len(s) > 24 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// ValidCapabilityState reports whether s is a wire-valid state value.
func ValidCapabilityState(s string) bool {
	return s == CapabilityReady || s == CapabilityUnavailable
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

// ModelLoginCapability is one provider's observed login availability. ID
// is the restricted provider identifier; it never carries account or
// credential material.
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
}

// Validate checks one capability block's structure. It reports the first
// structural problem found; semantics (whether a state is current) stay
// with the Reporter wave.
func (c RunnerCapabilities) Validate() error {
	if c.Platform != nil {
		if _, ok := ParseRunnerPlatform(c.Platform.String()); !ok {
			return errCapability("invalid platform")
		}
	}
	seen := make(map[string]bool, len(c.ModelLogins))
	for _, m := range c.ModelLogins {
		if !validCapabilityID(m.ID) {
			return errCapability("invalid model login id")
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
	return nil
}

func validateCapabilityObservation(state, reason string) error {
	if !ValidCapabilityState(state) {
		return errCapability("invalid capability state")
	}
	if state == CapabilityReady && reason != "" {
		return errCapability("ready capability must not carry a reason")
	}
	if state == CapabilityUnavailable && !ValidCapabilityReason(reason) {
		return errCapability("unavailable capability requires a fixed reason")
	}
	return nil
}

type capabilityError string

func (e capabilityError) Error() string { return "runner capabilities: " + string(e) }

func errCapability(msg string) error { return capabilityError(msg) }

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

// Validate checks one requirement's structure.
func (r CapabilityRequirement) Validate() error {
	if !ValidCapabilityKind(r.Kind) {
		return errCapability("invalid requirement kind")
	}
	if !validCapabilityID(r.ID) {
		return errCapability("invalid requirement id")
	}
	return nil
}
