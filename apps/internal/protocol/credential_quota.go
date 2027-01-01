package protocol

// Issue #1195 wave 1: the shared per-credential quota-observation DTOs.
//
// This file extends CredentialReport with an optional set of quota
// observations, one per identified credential ID, so an administrator can
// see the actual provider-side plan tier, usage windows and reset times a
// node observed for the credential it configured — without the credential
// value, the raw vendor response or any account material ever reaching the
// Server.
//
// The observation lives on the node, where the credential and its trusted
// provider live; this contract only carries the redacted conclusions over
// the admin-restricted operations channel, exactly like CredentialReport.
//
// Vocabulary the contract must express, each with exactly one value set:
//
//   - State: what the node knows right now. fresh / stale mean a last
//     successful observation exists and the node knows whether it is
//     recent enough; unavailable means the latest attempt failed (one
//     fixed redacted reason) while a previous success may still be kept
//     and marked with its own time; unknown means no history at all (the
//     node can tell "old value" and "unknown" apart); not-provided means
//     the credential is identified but this node has no supported quota
//     source for it — an explicit "not provided", never a zero.
//   - Failure reason: fixed enum values only, one per verifiable cause
//     class. No error text, no HTTP bodies, no paths, no host facts — ever.
//   - Tier: the provider's plan tier as an explicitly allowed lowercase
//     label from a fixed, small allowlist. A tier the evidence does not
//     prove stays empty; a tier is NOT a reliable plan identity and
//     never identifies a plan by itself.
//   - Windows: the quota windows the provider reports, each named by a
//     fixed window kind. A window may be incomplete (usage ratio, reset
//     time, or both may be absent) — a missing window or missing field is
//     never filled with zero. Numbers and reset times are pointers on the
//     wire so "absent" and "explicitly zero" stay distinguishable. A
//     window kind never carries derived facts: legacy monthly windows
//     keep their own kind, and new-style point/token figures are never
//     converted into one another or into a window ratio.
//
// Invariants (binding on every producer and consumer):
//
//   - An observation exists only for a credential the same report
//     identifies (a CredentialRef with State identified); the CredentialID
//     links the two. Two candidates may share one ID (the same credential
//     used by several roles/CLIs); they share one observation, and the
//     node never reports two observations for one ID.
//   - Credential values, raw vendor responses, account values and private
//     endpoints never enter the observation. The window kind and tier are
//     closed/restricted vocabularies, not passthrough vendor text.
//
// Wave 1 scope: types, vocabularies and validation only. No provider
// parsing, no scheduling, no HTTP wiring, no Server route or storage.

import (
	"fmt"
	"time"
)

// Quota observation states. Exactly one per observation.
const (
	// CredentialQuotaStateFresh: a last successful observation exists and
	// the node considers it recent.
	CredentialQuotaStateFresh = "fresh"
	// CredentialQuotaStateStale: a last successful observation exists but
	// the node considers it no longer fresh; the snapshot stays usable
	// together with its observation time.
	CredentialQuotaStateStale = "stale"
	// CredentialQuotaStateUnavailable: the latest bounded attempt failed
	// with one fixed redacted reason; a previous success may be retained
	// with its own observation time, per the failure contract.
	CredentialQuotaStateUnavailable = "unavailable"
	// CredentialQuotaStateUnknown: no successful observation history —
	// distinct from "unavailable with an old value" and never rendered as
	// zero usage.
	CredentialQuotaStateUnknown = "unknown"
	// CredentialQuotaStateNotProvided: the credential is identified but
	// this node has no supported quota source for it. An explicit
	// "not provided", distinct from unknown.
	CredentialQuotaStateNotProvided = "not-provided"
)

// ValidCredentialQuotaState reports whether s is a wire-valid quota
// observation state.
func ValidCredentialQuotaState(s string) bool {
	switch s {
	case CredentialQuotaStateFresh, CredentialQuotaStateStale,
		CredentialQuotaStateUnavailable, CredentialQuotaStateUnknown,
		CredentialQuotaStateNotProvided:
		return true
	}
	return false
}

// Fixed, non-sensitive reasons a CredentialQuotaStateUnavailable
// observation carries. Each names one verifiable cause class; none carries
// error text, HTTP bodies, paths, host facts or any credential value. This
// set is closed: a producer that cannot classify its failure must not
// invent a reason.
const (
	// CredentialQuotaReasonTimeout: the bounded attempt did not complete
	// within its bound.
	CredentialQuotaReasonTimeout = "timeout"
	// CredentialQuotaReasonDenied: the provider refused the attempt
	// (rejected credential or insufficient permission to read the quota).
	CredentialQuotaReasonDenied = "denied"
	// CredentialQuotaReasonRateLimited: the provider rate-limited the
	// attempt.
	CredentialQuotaReasonRateLimited = "rate-limited"
	// CredentialQuotaReasonUnexpectedResponse: the provider answered but
	// the response does not match what this version understands.
	CredentialQuotaReasonUnexpectedResponse = "unexpected-response"
)

// ValidCredentialQuotaReason reports whether r is a wire-valid quota
// failure reason.
func ValidCredentialQuotaReason(r string) bool {
	switch r {
	case CredentialQuotaReasonTimeout, CredentialQuotaReasonDenied,
		CredentialQuotaReasonRateLimited, CredentialQuotaReasonUnexpectedResponse:
		return true
	}
	return false
}

// Fixed quota window kinds. The set is closed on purpose: a free-form kind
// would let raw vendor text leak onto the wire. A window the vendor
// reports but this vocabulary does not name stays out of the observation
// entirely — never mapped onto a wrong kind, never reported as zero
// usage. Adding a kind is a protocol change, not a producer's choice.
const (
	// CredentialQuotaWindowFiveHour: the provider's rolling ~5-hour
	// usage window.
	CredentialQuotaWindowFiveHour = "five-hour"
	// CredentialQuotaWindowWeekly: the provider's weekly usage window.
	// Its absence is a vendor fact: a missing weekly window is not zero
	// usage and not unlimited usage.
	CredentialQuotaWindowWeekly = "weekly"
	// CredentialQuotaWindowMCPMonthly: a monthly usage window reported by
	// a trusted legacy source whose vocabulary names it a TIME_LIMIT
	// month window. It exists so such a window is reported under its own
	// name instead of being dropped or reshaped; facts from new-style
	// point/token sources are never mapped onto it and vice versa —
	// no producer derives one kind's numbers from another's.
	CredentialQuotaWindowMCPMonthly = "mcp-monthly"
)

// ValidCredentialQuotaWindowKind reports whether k is a wire-valid window
// kind.
func ValidCredentialQuotaWindowKind(k string) bool {
	switch k {
	case CredentialQuotaWindowFiveHour, CredentialQuotaWindowWeekly,
		CredentialQuotaWindowMCPMonthly:
		return true
	}
	return false
}

const (
	// CredentialQuotaTierLite: the provider's entry plan tier.
	CredentialQuotaTierLite = "lite"
	// CredentialQuotaTierPro: the provider's pro plan tier.
	CredentialQuotaTierPro = "pro"
	// CredentialQuotaTierMax: the provider's max plan tier.
	CredentialQuotaTierMax = "max"
)

// ValidCredentialQuotaTier reports whether s is a wire-valid plan tier
// label. The set is explicitly allowed and closed: an arbitrary provider
// token — however well-formed — stays off the wire, and a tier the
// evidence does not name is omitted entirely (empty), never guessed.
func ValidCredentialQuotaTier(s string) bool {
	switch s {
	case CredentialQuotaTierLite, CredentialQuotaTierPro, CredentialQuotaTierMax:
		return true
	}
	return false
}

// CredentialQuotaWindow is one named provider quota window. Kind is a
// fixed vocabulary value. UsedRatio and ResetAt are pointers so the wire
// keeps absent (nil) and explicitly zero apart — a missing value is never
// filled with zero. At least one of the two must be present: a window the
// node cannot read any fact for is not reported as a window at all.
type CredentialQuotaWindow struct {
	Kind string `json:"kind"` // CredentialQuotaWindow* values
	// UsedRatio is the reported usage as a fraction of the window
	// (0 = nothing used, 1 = fully used). nil = not reported.
	UsedRatio *float64 `json:"used_ratio,omitempty"`
	// ResetAt is the provider-reported moment the window resets.
	// nil = not reported. A real reset time is never the zero instant, so
	// nil stays the only "absent" representation.
	ResetAt *time.Time `json:"reset_at,omitempty"`
}

// Validate enforces the window contract: a known kind, a ratio within
// [0,1] when present, a non-zero reset time when present, and at least one
// observed fact. Error messages name the field, never the rejected value.
func (w CredentialQuotaWindow) Validate() error {
	if !ValidCredentialQuotaWindowKind(w.Kind) {
		return fmt.Errorf("quota window kind is not valid")
	}
	if w.UsedRatio != nil && (*w.UsedRatio < 0 || *w.UsedRatio > 1) {
		return fmt.Errorf("quota window used_ratio is out of range")
	}
	if w.ResetAt != nil && w.ResetAt.IsZero() {
		return fmt.Errorf("quota window reset_at is zero")
	}
	if w.UsedRatio == nil && w.ResetAt == nil {
		return fmt.Errorf("quota window carries no observed fact")
	}
	return nil
}

// CredentialQuotaSnapshot is the last successful observation's payload:
// when it was observed, the plan tier the provider reported (optional —
// the evidence may not prove one), and the quota windows the provider
// reported (optional and possibly incomplete). Absent facts stay absent:
// missing windows and missing fields are never filled with zero, and the
// snapshot never carries raw vendor response text.
type CredentialQuotaSnapshot struct {
	// ObservedAt is when the node successfully observed the snapshot. It
	// must not be later than the observation's LastAttempt.
	ObservedAt time.Time `json:"observed_at,omitzero"`
	Tier       string    `json:"tier,omitempty"` // allowed tier label (CredentialQuotaTier*); empty = not reported
	// Windows is the set of windows the provider reported, at most one per
	// kind. nil/empty = the provider reported no window this time (a
	// vendor fact, not zero usage).
	Windows []CredentialQuotaWindow `json:"windows,omitempty"`
}

// Validate enforces the snapshot contract: a non-zero observation time, a
// well-formed tier when set, and every window valid with no duplicated
// kind. Error messages name the field, never the rejected value.
func (s CredentialQuotaSnapshot) Validate() error {
	if s.ObservedAt.IsZero() {
		return fmt.Errorf("quota snapshot observed_at is zero")
	}
	if s.Tier != "" && !ValidCredentialQuotaTier(s.Tier) {
		return fmt.Errorf("quota snapshot tier is not a valid label")
	}
	seen := make(map[string]bool, len(s.Windows))
	for i, w := range s.Windows {
		if err := w.Validate(); err != nil {
			return fmt.Errorf("windows[%d]: %v", i, err)
		}
		if seen[w.Kind] {
			return fmt.Errorf("windows[%d]: quota window kind is duplicated", i)
		}
		seen[w.Kind] = true
	}
	return nil
}

// CredentialQuotaObservation is one identified credential's quota
// observation on this node. CredentialID links the observation to the
// CredentialRef the same report identifies — it is the derived,
// redacted credential ID and nothing else. State is exactly one of the
// quota states; Reason is a fixed failure reason and appears only with
// State unavailable. LastSuccess carries the previous successful payload
// for fresh/stale (always) and unavailable (retained old value, per the
// failure contract), and never appears with unknown/not-provided.
type CredentialQuotaObservation struct {
	CredentialID string                   `json:"credential_id"`
	State        string                   `json:"state"` // CredentialQuotaState* values
	Reason       string                   `json:"reason,omitempty"`
	LastAttempt  time.Time                `json:"last_attempt,omitzero"`
	LastSuccess  *CredentialQuotaSnapshot `json:"last_success,omitempty"`
}

// Validate enforces the observation contract: a well-formed credential ID,
// a known state, the reason only with State unavailable, a last-attempt
// time required whenever the node claims knowledge (a success exists or an
// attempt failed), and the snapshot presence rules per state.
func (o CredentialQuotaObservation) Validate() error {
	if !ValidCredentialID(o.CredentialID) {
		return fmt.Errorf("quota observation credential_id is not a valid credential ID")
	}
	if !ValidCredentialQuotaState(o.State) {
		return fmt.Errorf("quota observation state is not valid")
	}
	switch o.State {
	case CredentialQuotaStateFresh, CredentialQuotaStateStale:
		if o.Reason != "" {
			return fmt.Errorf("quota observation carries a reason without being unavailable")
		}
		if o.LastSuccess == nil {
			return fmt.Errorf("quota observation with a fresh or stale state is missing its last success")
		}
	case CredentialQuotaStateUnavailable:
		if !ValidCredentialQuotaReason(o.Reason) {
			return fmt.Errorf("unavailable quota observation needs exactly one fixed reason")
		}
	case CredentialQuotaStateUnknown, CredentialQuotaStateNotProvided:
		if o.Reason != "" {
			return fmt.Errorf("quota observation carries a reason without being unavailable")
		}
		if o.LastSuccess != nil {
			return fmt.Errorf("quota observation with an unknown or not-provided state carries a last success")
		}
	}
	switch o.State {
	case CredentialQuotaStateFresh, CredentialQuotaStateStale, CredentialQuotaStateUnavailable:
		if o.LastAttempt.IsZero() {
			return fmt.Errorf("quota observation is missing its last attempt time")
		}
	}
	if o.LastSuccess != nil {
		if err := o.LastSuccess.Validate(); err != nil {
			return fmt.Errorf("last_success: %v", err)
		}
		if o.LastSuccess.ObservedAt.After(o.LastAttempt) {
			return fmt.Errorf("quota snapshot observed_at is later than last_attempt")
		}
	}
	return nil
}
