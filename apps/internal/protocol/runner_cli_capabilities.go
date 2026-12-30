package protocol

import (
	"fmt"
	"strings"
	"unicode"
)

// Issue #1079 wave 1: wire shapes for the Runner's AI CLI probe and the
// two custom path classes, additive to RunnerCapabilities (#1064). This
// wave pins only the data shapes and their validation; probing, sandbox
// self-check, model discovery and heartbeat wiring belong to later waves
// and reuse the existing #1064 capability route.
//
// Wire contract, shared with runner_capabilities.go:
//
//   - Every new field is omitempty; an old Server that ignores them keeps
//     working, and a Runner that reports nothing omits them entirely.
//   - No host path ever travels on the wire. Custom path declarations are
//     correlated by kind plus zero-based configuration order (Index), so
//     the Server can match a report to its declaration without seeing the
//     configured path itself.
//   - Only logical tool names, logical model names, versions and fixed
//     state/reason enums travel. No credentials, tokens, account
//     identifiers or free-form diagnostics.
//   - The requested CLI availability status and its sub-observations
//     (auth/config, sandbox launchability) are distinct fields, each with
//     its own state, so an available CLI binary with a failing sandbox or
//     a missing login is reported as exactly that.
//   - The new observations use the literal Issue/§4.1 state vocabulary
//     `available` / `unavailable` / `unknown` (ObservationAvailable and
//     friends). The #1064 `ready` value stays what the existing model-login,
//     intake and entry fields carry; it is not a valid value here.
//   - An `unavailable` observation always carries one fixed nonempty
//     reason (ObservationUnavailable reasons), because the acceptance
//     requires a single-line sanitized cause. An `unknown` observation
//     carries one of the two #1064 fixed unknown reasons.

// Trusted AI CLI identifiers. A CLI observation may only name the CLIs the
// platform actually supports; anything else is refused.
const (
	CLIToolClaude = "claude"
	CLIToolCodex  = "codex"
	CLIToolPi     = "pi"
)

// Custom path declaration kinds, mirroring the Runner's local config.
const (
	PathKindToolchain = "toolchain" // development tool PATH additions
	PathKindCLI       = "cli"       // AI CLI binary paths
)

// Observation state vocabulary for the #1079 observations (AI CLI
// availability, sandbox launchability, custom path state). These are the
// literal states the design (§4.1) and the Issue name, distinct from the
// #1064 CapabilityReady value that the existing model-login, intake and
// entry fields keep carrying.
const (
	ObservationAvailable   = "available"   // observed usable on this Runner now
	ObservationUnavailable = "unavailable" // observed absent, refused or invalid now
	ObservationUnknown     = "unknown"     // the probe ran but could not conclude
)

// ValidObservationState reports whether s is a wire-valid #1079
// observation state. `ready` is deliberately not accepted here: these
// fields use `available`.
func ValidObservationState(s string) bool {
	return s == ObservationAvailable || s == ObservationUnavailable || s == ObservationUnknown
}

// Auth observation states, distinct from availability states: they answer
// "is this CLI configured/logged in", never "can it run".
const (
	AuthConfigured = "configured" // an explicit logged-in / configured conclusion
	AuthMissing    = "missing"    // an explicit not-logged-in / unconfigured conclusion
	AuthUnknown    = "unknown"    // the probe ran but could not conclude
)

// Additional fixed, non-sensitive reasons an explicit `unavailable`
// observation carries (the #1064 reasons probe-failed / probe-unsupported
// stay the only reasons an explicit `unknown` observation may carry). Each
// names one verifiable cause class; no error text, no paths, no host
// facts. An unavailable observation always carries exactly one of these.
const (
	// CLIReasonNotFound: the CLI binary was not found or not executable.
	CLIReasonNotFound = "not-found"
	// CLIReasonSandboxRefused: the binary exists but the Runner's own
	// isolation sandbox refused to launch it (#1024's Mac sandbox case).
	CLIReasonSandboxRefused = "sandbox-refused"
	// CLIReasonTimeout: the probe hit its bounded timeout.
	CLIReasonTimeout = "timeout"
	// CLIReasonConfigInvalid: the CLI or its configuration could not be
	// read or parsed.
	CLIReasonConfigInvalid = "config-invalid"
	// CLIReasonPathInvalid: a declared custom path is missing, not a
	// directory/binary, or not usable.
	CLIReasonPathInvalid = "path-invalid"
	// CLIReasonRuntimeMissing: the CLI binary itself was found and the
	// sandbox did launch it, but the self-check failed because a runtime
	// dependency (interpreter or shared runtime, e.g. `node`) is missing
	// from the probe's environment — distinct from CLIReasonNotFound (the
	// CLI binary itself is absent) and from CLIReasonSandboxRefused (the
	// sandbox refused the launch). Still an `unavailable` reason: a CLI
	// missing its runtime is never reported available (#1132).
	CLIReasonRuntimeMissing = "runtime-missing"
)

// validCLIToolName reports whether s is a trusted AI CLI identifier.
func validCLIToolName(s string) bool {
	return s == CLIToolClaude || s == CLIToolCodex || s == CLIToolPi
}

// ValidPathKind reports whether s is a wire-valid custom path kind.
func ValidPathKind(s string) bool {
	return s == PathKindToolchain || s == PathKindCLI
}

// ValidAuthState reports whether s is a wire-valid auth observation state.
func ValidAuthState(s string) bool {
	return s == AuthConfigured || s == AuthMissing || s == AuthUnknown
}

// ValidCLIUnavailableReason reports whether r is a fixed reason an explicit
// `unavailable` observation may carry.
func ValidCLIUnavailableReason(r string) bool {
	switch r {
	case CLIReasonNotFound, CLIReasonSandboxRefused, CLIReasonTimeout, CLIReasonConfigInvalid, CLIReasonPathInvalid, CLIReasonRuntimeMissing:
		return true
	}
	return false
}

// validateObservation enforces the #1079 observation state/reason contract:
// unknown carries exactly one fixed unknown reason (probe-failed or
// probe-unsupported); unavailable carries exactly one fixed unavailable
// reason (not-found, sandbox-refused, timeout, config-invalid,
// path-invalid); available carries no reason. `ready` is not a valid
// state here.
func validateObservation(state, reason string) error {
	if !ValidObservationState(state) {
		return errCapability("invalid observation state")
	}
	switch state {
	case ObservationUnknown:
		if !ValidCapabilityReason(reason) {
			return errCapability("unknown observation requires a fixed reason")
		}
	case ObservationUnavailable:
		if !ValidCLIUnavailableReason(reason) {
			return errCapability("unavailable observation requires a fixed reason")
		}
	default: // available
		if reason != "" {
			return errCapability("available observation must not carry a reason")
		}
	}
	return nil
}

// validLogicalToken reports whether s is a single-line logical identifier
// (tool name or version) safe for the wire: non-empty, at most max bytes,
// no control characters, no line breaks, and never a host path. The last
// rule is structural: any path separator ('/' or '\\') or a leading '~'
// is refused, so a configured or discovered host path can never travel in
// a tool name or version even if a buggy probe tries to send it.
func validLogicalToken(s string, max int) bool {
	if s == "" || len(s) > max {
		return false
	}
	if strings.ContainsAny(s, "/\\") || strings.HasPrefix(s, "~") {
		return false
	}
	return validLogicalRunes(s)
}

// ValidModelName is the exported form of validModelName, so the Runner's
// metadata probe can vet a discovered model ID against exactly the same
// wire contract before it ever enters a report.
func ValidModelName(s string) bool { return validModelName(s, 128) }

// validModelName reports whether s is a logical model identifier safe for
// the wire: one or more '/'-separated segments (a namespaced model ID such
// as "anthropic/claude-sonnet-4", as Pi's configured providers use), each
// a valid single-line logical token. A backslash, a leading or trailing
// '/', an empty segment, a leading '~' and the '.' or '..' segments are
// refused, so neither an absolute path nor a tilde path nor a traversal
// can travel as a model name.
func validModelName(s string, max int) bool {
	if s == "" || len(s) > max || strings.HasPrefix(s, "~") || strings.ContainsAny(s, "\\") {
		return false
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
		if !validLogicalRunes(seg) {
			return false
		}
	}
	return true
}

// validLogicalRunes reports whether s is non-empty and carries no control
// character or line break.
func validLogicalRunes(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == '\n' || r == '\r' {
			return false
		}
	}
	return true
}

// CLIToolAuth is one AI CLI's auth/config sub-observation, distinct from
// the CLI's own availability state.
type CLIToolAuth struct {
	// State is AuthConfigured, AuthMissing or AuthUnknown.
	State string `json:"state"`
	// Reason is set only with AuthUnknown and is one of the fixed
	// CapabilityReason values; a concluded auth state carries no reason.
	Reason string `json:"reason,omitempty"`
}

func (a CLIToolAuth) validate() error {
	if !ValidAuthState(a.State) {
		return errCapability("invalid auth state")
	}
	if a.State == AuthUnknown {
		if !ValidCapabilityReason(a.Reason) {
			return errCapability("unknown auth requires a fixed reason")
		}
		return nil
	}
	if a.Reason != "" {
		return errCapability("concluded auth must not carry a reason")
	}
	return nil
}

// SandboxObservation is one AI CLI's sandbox launchability sub-observation:
// whether the Runner's own platform isolation could launch the CLI in a
// minimal self-check. It is distinct from the binary's availability and
// from auth, so "host has the file but the sandbox refuses" is reported as
// exactly that (#1024).
type SandboxObservation struct {
	// State is ObservationAvailable, ObservationUnavailable or
	// ObservationUnknown, with the same reason contract as
	// validateObservation.
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

func (s SandboxObservation) validate() error {
	return validateObservation(s.State, s.Reason)
}

// CLIToolObservation is one AI CLI's probed availability on this Runner.
// Name is a trusted CLI identifier (claude / codex / pi); it never carries
// account or credential material.
type CLIToolObservation struct {
	// Name is a trusted AI CLI identifier.
	Name string `json:"name"`
	// State is this CLI's requested availability status: available,
	// unavailable or unknown, with the CLI probe's reason contract.
	State string `json:"state"`
	// Reason follows validateObservation: one fixed reason on unknown and
	// on unavailable, empty on available.
	Reason string `json:"reason,omitempty"`
	// Version is the logical version string the CLI itself reports, when
	// one was obtained; it is single-line logical text, never a path.
	Version string `json:"version,omitempty"`
	// Auth is the CLI's auth/config sub-observation; a nil pointer reads
	// as unknown.
	Auth *CLIToolAuth `json:"auth,omitempty"`
	// Sandbox is the CLI's sandbox launchability sub-observation; a nil
	// pointer reads as unknown.
	Sandbox *SandboxObservation `json:"sandbox,omitempty"`
}

func (o CLIToolObservation) validate() error {
	if !validCLIToolName(o.Name) {
		return errCapability("untrusted cli tool name")
	}
	if err := validateObservation(o.State, o.Reason); err != nil {
		return err
	}
	if o.Version != "" && !validLogicalToken(o.Version, 64) {
		return errCapability("invalid cli version")
	}
	if o.Auth != nil {
		if err := o.Auth.validate(); err != nil {
			return err
		}
	}
	if o.Sandbox != nil {
		if err := o.Sandbox.validate(); err != nil {
			return err
		}
	}
	return nil
}

// CLIModels is one CLI's available model list, the "Agent CLI tool →
// models" two-level structure. CLI is a trusted identifier; every model
// entry is a logical model name — never a path, never a credential.
type CLIModels struct {
	// CLI is the trusted AI CLI identifier this catalog belongs to.
	CLI string `json:"cli"`
	// Models lists the logical model names observed under this CLI.
	// Duplicates are refused; an empty list reads as "no models observed",
	// distinct from an absent catalog (unknown).
	Models []string `json:"models,omitempty"`
}

func (m CLIModels) validate() error {
	if !validCLIToolName(m.CLI) {
		return errCapability("untrusted cli tool name")
	}
	seen := make(map[string]bool, len(m.Models))
	for _, name := range m.Models {
		if !validModelName(name, 128) {
			return errCapability("invalid model name")
		}
		if seen[name] {
			return errCapability(fmt.Sprintf("duplicate model %q", name))
		}
		seen[name] = true
	}
	return nil
}

// PathTool is one logical tool a declared custom path resolved to.
type PathTool struct {
	// Name is the logical tool name (e.g. "java"); never a path.
	Name string `json:"name"`
	// Version is the logical version the tool reports; optional.
	Version string `json:"version,omitempty"`
}

func (t PathTool) validate() error {
	if !validLogicalToken(t.Name, 128) {
		return errCapability("invalid path tool name")
	}
	if t.Version != "" && !validLogicalToken(t.Version, 64) {
		return errCapability("invalid path tool version")
	}
	return nil
}

// PathObservation is one locally declared custom path's probe result. The
// configured path itself never travels: Index is the zero-based position
// of the declaration within the Runner's local configured list of the same
// Kind, so the Server correlates the report to its declaration by order.
type PathObservation struct {
	// Kind is PathKindToolchain or PathKindCLI.
	Kind string `json:"kind"`
	// Index is the zero-based position within the local declarations of
	// the same Kind. Negative indexes are refused.
	Index int `json:"index"`
	// State is the path's availability: available (exists and usable),
	// unavailable (invalid, missing or refused) or unknown.
	State string `json:"state"`
	// Reason follows validateObservation: one fixed reason on unknown and
	// on unavailable, empty on available.
	Reason string `json:"reason,omitempty"`
	// Tools lists the logical tools the path resolved to; set only on a
	// concluded available observation is meaningful but not enforced here
	// beyond per-tool validity.
	Tools []PathTool `json:"tools,omitempty"`
}

func (o PathObservation) validate() error {
	if !ValidPathKind(o.Kind) {
		return errCapability("invalid path kind")
	}
	if o.Index < 0 {
		return errCapability("negative path index")
	}
	if err := validateObservation(o.State, o.Reason); err != nil {
		return err
	}
	seen := make(map[string]bool, len(o.Tools))
	for _, t := range o.Tools {
		if err := t.validate(); err != nil {
			return err
		}
		if seen[t.Name] {
			return errCapability(fmt.Sprintf("duplicate path tool %q", t.Name))
		}
		seen[t.Name] = true
	}
	return nil
}

// extendRunnerCapabilitiesValidate checks the #1079 additive blocks of one
// capability report. Called from RunnerCapabilities.Validate; kept in this
// file so the two waves' contracts stay side by side, each one file.
func extendRunnerCapabilitiesValidate(c RunnerCapabilities) error {
	seen := make(map[string]bool, len(c.CLITools))
	for _, o := range c.CLITools {
		if seen[o.Name] {
			return errCapability("duplicate cli tool observation")
		}
		seen[o.Name] = true
		if err := o.validate(); err != nil {
			return err
		}
	}
	seenCatalog := make(map[string]bool, len(c.ModelCatalog))
	for _, m := range c.ModelCatalog {
		if seenCatalog[m.CLI] {
			return errCapability("duplicate cli model catalog")
		}
		seenCatalog[m.CLI] = true
		if err := m.validate(); err != nil {
			return err
		}
	}
	seenPath := make(map[pathObservationKey]bool, len(c.CustomPaths))
	for _, o := range c.CustomPaths {
		key := pathObservationKey{kind: o.Kind, index: o.Index}
		if seenPath[key] {
			return errCapability("duplicate path observation")
		}
		seenPath[key] = true
		if err := o.validate(); err != nil {
			return err
		}
	}
	return nil
}

// pathObservationKey identifies one custom path report by the wire fact the
// Server correlates on: the declaration kind and its zero-based index.
type pathObservationKey struct {
	kind  string
	index int
}

// DegradeRuntimeMissingReason maps one unavailable reason onto the
// vocabulary a Server without the #1132 marker understands: runtime-missing
// degrades to the conservative sandbox-refused (the only sandbox-side
// unavailable reason pre-#1132 Servers accept), every other value is kept
// byte-for-byte. The mapping never invents or leaks text.
func DegradeRuntimeMissingReason(reason string) string {
	if reason == CLIReasonRuntimeMissing {
		return CLIReasonSandboxRefused
	}
	return reason
}

// DegradeRuntimeMissingCapabilities returns the capability block as it
// must travel to a Server whose support for runtime-missing is unproven:
// every runtime-missing unavailable reason — CLI tools, their sandbox
// sub-observations and the custom path observations — becomes
// sandbox-refused; everything else is preserved exactly. The result never
// aliases the input's slices and the input is never modified, so the
// Runner's published probe result stays byte-for-byte intact. nil stays
// nil; a block without runtime-missing is returned as-is (no copy).
func DegradeRuntimeMissingCapabilities(caps *RunnerCapabilities) *RunnerCapabilities {
	if caps == nil {
		return nil
	}
	need := false
	for _, o := range caps.CLITools {
		if o.Reason == CLIReasonRuntimeMissing ||
			(o.Sandbox != nil && o.Sandbox.Reason == CLIReasonRuntimeMissing) {
			need = true
			break
		}
	}
	if !need {
		for _, o := range caps.CustomPaths {
			if o.Reason == CLIReasonRuntimeMissing {
				need = true
				break
			}
		}
	}
	if !need {
		return caps
	}
	out := *caps
	if len(caps.CLITools) > 0 {
		tools := make([]CLIToolObservation, len(caps.CLITools))
		for i, o := range caps.CLITools {
			o.Reason = DegradeRuntimeMissingReason(o.Reason)
			if o.Sandbox != nil {
				sb := *o.Sandbox
				sb.Reason = DegradeRuntimeMissingReason(sb.Reason)
				o.Sandbox = &sb
			}
			tools[i] = o
		}
		out.CLITools = tools
	}
	if len(caps.CustomPaths) > 0 {
		paths := make([]PathObservation, len(caps.CustomPaths))
		for i, o := range caps.CustomPaths {
			o.Reason = DegradeRuntimeMissingReason(o.Reason)
			paths[i] = o
		}
		out.CustomPaths = paths
	}
	return &out
}

// CLIProbeReasons lists every fixed diagnostic reason the CLI probe may
// emit, unknown reasons first, then unavailable reasons. Used by tests and
// by later waves' renderer; it is an exhaustive enumeration, not a parser.
func CLIProbeReasons() []string {
	return []string{
		CapabilityReasonProbeFailed, CapabilityReasonProbeUnsupported,
		CLIReasonNotFound, CLIReasonSandboxRefused, CLIReasonTimeout, CLIReasonConfigInvalid, CLIReasonPathInvalid,
		CLIReasonRuntimeMissing,
	}
}
