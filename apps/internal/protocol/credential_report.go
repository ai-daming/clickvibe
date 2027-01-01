package protocol

// Issue #1193 wave 1: the shared configuration-credential report DTOs.
//
// The report answers one question per configured model source — which
// credential does this role/CLI/model binding actually use — in a form an
// administrator can read and the Server can aggregate across devices. The
// recognition itself happens locally where the credential lives (Runner or
// Intake); these types only carry the redacted conclusions.
//
// Vocabulary the contract must express, each with exactly one value set:
//
//   - Scope: where a model binding came from — the device default, or a
//     project / identity override on top of it. A report entry names its
//     scope so the administrator can tell a device default from an
//     override; it does not try to re-derive precedence.
//   - Role / CLI / Model: which role (lead, worker, reviewer, and the
//     optional intake), which AI CLI, which logical model ID. A value the
//     local evidence does not prove stays empty (unknown), never guessed.
//   - Candidates: the configured primary/backup model list in its
//     configured order. Position is the order; a candidate discovered as
//     merely available is never listed — discovery is the existing
//     capabilities report and is not "configured use".
//   - Credential state: identified (a derived credential ID exists),
//     unconfigured (the binding provably has no credential of its own, e.g.
//     a CLI login that is not configured) and unknown (recognition could
//     not conclude). Unknown always carries exactly one fixed, non-sensitive
//     reason; the administrator can thus tell "unknown" apart from "not
//     configured".
//   - Redaction reasons: fixed enum values only. No error text, no paths,
//     no host facts, no credential or account values — ever.
//
// Invariants (binding on every producer and consumer):
//
//   - A CredentialRef.ID is a protected identifier: comparable across
//     devices, useless for calling. It appears ONLY in the admin-restricted
//     report over the operations channel. Ordinary heartbeat capability
//     lists and every agent-visible context must not carry it.
//   - Credential values, account values, full commands and private paths
//     never enter the report. The report names services and states, never
//     secrets.
//
// Wave 1 scope: types, vocabulary and validation only. No Runner/Intake
// probe wiring, no Server route or storage, no call-site changes.

import "fmt"

// Configuration scopes, from the most general to the most specific. Each
// report entry names exactly one scope; more specific scopes override less
// specific ones by the existing configuration rules, which this report
// records but does not re-implement.
const (
	CredentialScopeDevice   = "device"   // the Runner/Intake device default configuration
	CredentialScopeProject  = "project"  // a project-level override
	CredentialScopeIdentity = "identity" // an identity-level override
)

// ValidCredentialScope reports whether s is a wire-valid configuration scope.
func ValidCredentialScope(s string) bool {
	return s == CredentialScopeDevice || s == CredentialScopeProject || s == CredentialScopeIdentity
}

// Roles a credential report entry can name. The first three are the Team
// roles; Intake is optional and reports only when it runs on this node.
const (
	CredentialRoleLead     = "lead"
	CredentialRoleWorker   = "worker"
	CredentialRoleReviewer = "reviewer"
	CredentialRoleIntake   = "intake"
)

// ValidCredentialRole reports whether r is a wire-valid report role.
func ValidCredentialRole(r string) bool {
	switch r {
	case CredentialRoleLead, CredentialRoleWorker, CredentialRoleReviewer, CredentialRoleIntake:
		return true
	}
	return false
}

// Credential recognition states. Exactly one per report entry.
const (
	// CredentialStateIdentified: a stable service identity and subject
	// evidence existed, and a derived credential ID was produced.
	CredentialStateIdentified = "identified"
	// CredentialStateUnconfigured: local evidence proves this binding has
	// no credential of its own (genuinely not configured).
	CredentialStateUnconfigured = "unconfigured"
	// CredentialStateUnknown: recognition ran but could not conclude. The
	// entry carries exactly one fixed redaction reason.
	CredentialStateUnknown = "unknown"
)

// ValidCredentialState reports whether s is a wire-valid recognition state.
func ValidCredentialState(s string) bool {
	return s == CredentialStateIdentified ||
		s == CredentialStateUnconfigured ||
		s == CredentialStateUnknown
}

// Fixed, non-sensitive reasons a CredentialStateUnknown entry carries. Each
// names one verifiable cause class; none carries error text, paths, host
// facts or any credential/account value. This set is closed: a producer
// that cannot classify its failure must not invent a reason.
const (
	// CredentialReasonUnrecognized: the local configuration was read but its
	// shape does not name a credential in a recognized way.
	CredentialReasonUnrecognized = "unrecognized"
	// CredentialReasonReadFailed: the local configuration could not be read
	// or parsed, so no recognition ran.
	CredentialReasonReadFailed = "read-failed"
	// CredentialReasonServiceUnresolved: no stable cross-device service
	// identity could be established (e.g. a custom provider without
	// endpoint evidence); same-name custom services stay separate.
	CredentialReasonServiceUnresolved = "service-unresolved"
	// CredentialReasonNoAccountEvidence: an OAuth login exists but the CLI
	// exposes no stable account identifier, and tokens are never used.
	CredentialReasonNoAccountEvidence = "no-account-evidence"
	// CredentialReasonKeyMissing: the operations channel has not delivered
	// the credential-ID key, so no ID can be derived on this node.
	CredentialReasonKeyMissing = "key-missing"
	// CredentialReasonProbeFailed: the recognition probe itself failed
	// (bounded timeout, refused launch).
	CredentialReasonProbeFailed = "probe-failed"
	// CredentialReasonUnsupported: the CLI or service kind is not supported
	// by this version's recognition.
	CredentialReasonUnsupported = "unsupported"
)

// ValidCredentialReason reports whether r is a wire-valid unknown reason.
func ValidCredentialReason(r string) bool {
	switch r {
	case CredentialReasonUnrecognized, CredentialReasonReadFailed,
		CredentialReasonServiceUnresolved, CredentialReasonNoAccountEvidence,
		CredentialReasonKeyMissing, CredentialReasonProbeFailed,
		CredentialReasonUnsupported:
		return true
	}
	return false
}

// CredentialRef is one binding's redacted credential conclusion. ID is the
// derived credential ID (CredentialIDPrefix form) and is set only with
// State identified; Subject names the evidence class that backed the ID.
// A subject the local evidence cannot prove stays empty — never guessed.
type CredentialRef struct {
	State   string `json:"state"`             // CredentialState* values
	Subject string `json:"subject,omitempty"` // CredentialSubject* values; empty when unknown/unconfigured
	ID      string `json:"id,omitempty"`      // derived credential ID; only with State identified
	Reason  string `json:"reason,omitempty"`  // fixed CredentialReason*; only with State unknown
}

// Validate enforces the state/subject/ID/reason contract.
func (c CredentialRef) Validate() error {
	if !ValidCredentialState(c.State) {
		return fmt.Errorf("credential state %q is not valid", c.State)
	}
	switch c.State {
	case CredentialStateIdentified:
		if !ValidCredentialSubject(c.Subject) {
			return fmt.Errorf("identified credential subject %q is not valid", c.Subject)
		}
		if c.ID == "" {
			return fmt.Errorf("identified credential is missing its ID")
		}
		if c.Reason != "" {
			return fmt.Errorf("identified credential carries a reason")
		}
	case CredentialStateUnconfigured:
		if c.Subject != "" || c.ID != "" || c.Reason != "" {
			return fmt.Errorf("unconfigured credential carries subject, ID or reason")
		}
	case CredentialStateUnknown:
		if !ValidCredentialReason(c.Reason) {
			return fmt.Errorf("unknown credential reason %q is not valid", c.Reason)
		}
		if c.Subject != "" || c.ID != "" {
			return fmt.Errorf("unknown credential carries subject or ID")
		}
	}
	return nil
}

// CredentialCandidate is one entry of a configured primary/backup model
// list. Position is the 0-based configured order — the primary/backup
// order is exactly this order, never a separate flag. Model is the
// configured logical model ID and stays empty when the local evidence
// does not prove one (unknown), never guessed.
type CredentialCandidate struct {
	Position   int           `json:"position"`        // 0-based configured primary/backup order
	Model      string        `json:"model,omitempty"` // configured logical model ID; empty = unknown
	Credential CredentialRef `json:"credential"`
}

// CredentialUsage is one configured model source: which scope overrode
// what, for which role, through which CLI, with the candidate list in its
// configured order. Service is the stable identity of the service the
// candidates' credentials belong to; its Canonical() form is what makes
// the same key comparable across devices and different keys separate even
// under identical names, models and plans. CLI is one of the trusted CLI
// identifiers (or empty for a source the local evidence cannot attribute
// to a supported CLI).
type CredentialUsage struct {
	Scope      string                `json:"scope"`                // CredentialScope* values
	Role       string                `json:"role"`                 // CredentialRole* values
	CLI        string                `json:"cli,omitempty"`        // trusted CLI identifier; empty = unattributed
	Service    ServiceIdentity       `json:"service"`              // stable service identity
	Candidates []CredentialCandidate `json:"candidates,omitempty"` // configured order; empty = nothing configured
}

// Validate enforces the entry contract: a known scope and role, a
// CLI that is either empty or a trusted identifier, a service identity of
// a known kind, and every candidate's credential valid with a distinct,
// ordered position.
func (u CredentialUsage) Validate() error {
	if !ValidCredentialScope(u.Scope) {
		return fmt.Errorf("credential scope %q is not valid", u.Scope)
	}
	if !ValidCredentialRole(u.Role) {
		return fmt.Errorf("credential role %q is not valid", u.Role)
	}
	if u.CLI != "" && !validCLIToolName(u.CLI) {
		return fmt.Errorf("credential CLI %q is not valid", u.CLI)
	}
	if !ValidServiceKind(u.Service.Kind) {
		return fmt.Errorf("credential service kind %q is not valid", u.Service.Kind)
	}
	seen := make(map[int]bool, len(u.Candidates))
	for i, c := range u.Candidates {
		if c.Position < 0 {
			return fmt.Errorf("candidates[%d]: negative position", i)
		}
		if seen[c.Position] {
			return fmt.Errorf("candidates[%d]: duplicate position %d", i, c.Position)
		}
		seen[c.Position] = true
		if err := c.Credential.Validate(); err != nil {
			return fmt.Errorf("candidates[%d]: %v", i, err)
		}
	}
	return nil
}

// CredentialReport is the whole per-node configuration-credential result
// the Runner (and, when it runs there, Intake) reports over the
// admin-restricted operations channel. Node is the node's own stable
// identity as the Server already knows it; the Server groups entries by
// derived credential ID to show reuse across devices. It carries no
// credential values, account values, full commands or private paths, and
// it never rides on ordinary heartbeats or agent-visible context.
type CredentialReport struct {
	Node   string            `json:"node"`   // the reporting node's stable identity
	Usages []CredentialUsage `json:"usages"` // one entry per configured model source
}

// Validate enforces every entry; it does not require a nonempty Node —
// the transport layer that owns node authentication validates that in its
// own terms.
func (r CredentialReport) Validate() error {
	for i, u := range r.Usages {
		if err := u.Validate(); err != nil {
			return fmt.Errorf("usages[%d]: %v", i, err)
		}
	}
	return nil
}
