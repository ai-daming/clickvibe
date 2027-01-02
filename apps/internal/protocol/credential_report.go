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

// CredentialQuotaReportVersion is the bootstrap protocol version that
// marks a Server as quota-report compatible. An older Server decodes the
// report with strict JSON decoding, so a node that carries quota
// observations toward it would break the report; the node therefore only
// includes QuotaObservations when its bootstrap response advertises this
// version. This is the configuration-free protocol compatibility gate.
const CredentialQuotaReportVersion = 1

// Configuration scopes, from the most general to the most specific. Each
// report entry names exactly one scope; more specific scopes override less
// specific ones by the existing configuration rules, which this report
// records but does not re-implement.
const (
	CredentialScopeDevice   = "device"   // the Runner/Intake device default configuration
	CredentialScopeProject  = "project"  // a project-level override
	CredentialScopeIdentity = "identity" // an identity-level override
	// CredentialScopeUnknown: the reporting node could not attribute the
	// binding to one of the three scopes above (for example an older
	// Server's bootstrap projection carries no tier evidence). The known
	// project/identity pairing stays on the entry; the scope itself stays
	// unknown and is never guessed.
	CredentialScopeUnknown = "unknown"
)

// ValidCredentialScope reports whether s is a wire-valid configuration scope.
func ValidCredentialScope(s string) bool {
	return s == CredentialScopeDevice || s == CredentialScopeProject ||
		s == CredentialScopeIdentity || s == CredentialScopeUnknown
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
// order is exactly this order, never a separate flag — and all candidates
// of a usage form one real, contiguous 0-based sequence. A candidate can
// span CLIs and services, so the CLI and the public service/Provider label
// live here, on the candidate, not on the usage. Model is the configured
// logical model ID and stays empty when the local evidence does not prove
// one (unknown), never guessed.
type CredentialCandidate struct {
	Position   int           `json:"position"`           // 0-based configured primary/backup order
	Model      string        `json:"model,omitempty"`    // configured logical model ID; empty = unknown
	CLI        string        `json:"cli,omitempty"`      // trusted CLI identifier; empty = unattributed
	Provider   string        `json:"provider,omitempty"` // public service/Provider label; empty = unknown
	Credential CredentialRef `json:"credential"`
}

// ValidCredentialProvider reports whether s is a wire-valid public
// service/Provider label, using the same restricted configuration-selector
// shape as the other credential metadata: one lowercase token
// ([a-z0-9][a-z0-9._-]*) within 64 bytes. It validates shape only — it is
// not an enumeration of known providers.
func ValidCredentialProvider(s string) bool {
	return ValidIdentityCLI(s)
}

// CredentialUsage is one configured model source: the scope that sourced
// the effective model (device default, or a project/identity override),
// for one role, with the candidate list in its configured order. Scope is
// where the model came from; Project and Identity attribute the usage to
// the logical project and identity that runs it — the two are independent
// facts, not the same key, so a device-sourced model used through a
// project's identity still reports the device scope together with the
// attribution IDs. The IDs are logical IDs only — never paths — and are
// optional: a device-level role usage names neither. Which CLI and service each
// candidate uses is the candidate's own business (see CredentialCandidate);
// ServiceIdentity stays a local derivation parameter and is never part of
// the wire DTO.
type CredentialUsage struct {
	Scope      string                `json:"scope"`                // CredentialScope* values
	Role       string                `json:"role"`                 // CredentialRole* values
	Project    string                `json:"project,omitempty"`    // logical project ID; empty = device-level
	Identity   string                `json:"identity,omitempty"`   // logical identity ID; empty = role-level
	Candidates []CredentialCandidate `json:"candidates,omitempty"` // configured order; empty = nothing configured
}

// Validate enforces the entry contract: a known scope and role, logical
// project/identity IDs when set, and every candidate valid — a trusted CLI
// and provider label when set, a well-formed model ID when set, a valid
// credential, and one real contiguous 0-based position sequence. Error
// messages name the field, never the rejected value: a user-controlled
// field must not be echoed back.
func (u CredentialUsage) Validate() error {
	if !ValidCredentialScope(u.Scope) {
		return fmt.Errorf("credential scope is not valid")
	}
	if !ValidCredentialRole(u.Role) {
		return fmt.Errorf("credential role is not valid")
	}
	if u.Project != "" && !ValidID(u.Project) {
		return fmt.Errorf("credential project is not a valid logical ID")
	}
	if u.Identity != "" && !ValidIdentityID(u.Identity) {
		return fmt.Errorf("credential identity is not a valid logical ID")
	}
	for i, c := range u.Candidates {
		if c.Position != i {
			return fmt.Errorf("candidates[%d]: position must be the contiguous 0-based order", i)
		}
		if c.Model != "" && !ValidIdentityModel(c.Model) {
			return fmt.Errorf("candidates[%d]: model is not a valid logical model ID", i)
		}
		if c.CLI != "" && !validCLIToolName(c.CLI) {
			return fmt.Errorf("candidates[%d]: cli is not a trusted identifier", i)
		}
		if c.Provider != "" && !ValidCredentialProvider(c.Provider) {
			return fmt.Errorf("candidates[%d]: provider is not a valid label", i)
		}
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
	// QuotaObservations is the optional per-identified-credential quota
	// observation set (#1195). Each entry's CredentialID must be the ID of
	// a credential this same report identifies; the field may be omitted
	// entirely, which keeps older nodes wire-compatible.
	QuotaObservations []CredentialQuotaObservation `json:"quota_observations,omitempty"`
}

// Validate enforces every entry and the quota-observation set: each
// observation well-formed and unique per credential ID, and each
// observation's CredentialID linked to a credential this report identifies
// (a CredentialRef with State identified). It does not require a nonempty
// Node — the transport layer that owns node authentication validates that
// in its own terms.
func (r CredentialReport) Validate() error {
	for i, u := range r.Usages {
		if err := u.Validate(); err != nil {
			return fmt.Errorf("usages[%d]: %v", i, err)
		}
	}
	identified := make(map[string]bool)
	for _, u := range r.Usages {
		for _, c := range u.Candidates {
			if c.Credential.State == CredentialStateIdentified {
				identified[c.Credential.ID] = true
			}
		}
	}
	for i, o := range r.QuotaObservations {
		if err := o.Validate(); err != nil {
			return fmt.Errorf("quota_observations[%d]: %v", i, err)
		}
		if !identified[o.CredentialID] {
			return fmt.Errorf("quota_observations[%d]: credential_id is not identified by this report", i)
		}
		for j := 0; j < i; j++ {
			if r.QuotaObservations[j].CredentialID == o.CredentialID {
				return fmt.Errorf("quota_observations[%d]: credential_id is duplicated", i)
			}
		}
	}
	return nil
}

// Bootstrap wire paths for the credential key distribution and the
// configuration-credential report, kept as separate internal constants so
// the parallel wiring wave can attach handlers without inventing strings.
// Both live only on the node-authenticated operations channel: the
// bootstrap payload in particular is node-authentication material and must
// never reach admin results, heartbeats or logs.
const (
	CredentialBootstrapPath = "/v1/ops/model-credentials/bootstrap"
	CredentialReportPath    = "/v1/ops/model-credentials/report"
)

// CredentialIdentityModel is one identity's model projection for the
// bootstrap payload: the logical identity ID, its role, the resolved
// model preference (existing IdentityModel), and — when the Server can
// attribute it — the winning configuration tier as a CredentialScope*
// value (identity model > project default > runner/global default, mapped
// to identity > project > device). An unattributable projection leaves
// Scope empty; the consumer then reports CredentialScopeUnknown instead
// of guessing. Model is nil when the projection could not be solved — the
// payload expresses a solve failure as unknown, never as a guess.
type CredentialIdentityModel struct {
	Identity string         `json:"identity"`
	Role     string         `json:"role,omitempty"`
	Scope    string         `json:"scope,omitempty"`
	Model    *IdentityModel `json:"model,omitempty"` // nil = unknown
}

// CredentialProjectModels is one project's entry of the bootstrap payload:
// the logical project ID and the per-identity model projections the node
// needs to recognize configuration credentials. An Intake node receives no
// project entries.
type CredentialProjectModels struct {
	Project string                    `json:"project"`
	Models  []CredentialIdentityModel `json:"models"`
}

// CredentialSelectionArchiveVersion is the bootstrap protocol version that
// marks a Server as credential-selection compatible (#1194). A Server that
// advertises it (a) accepts the private original ingress kind
// (OriginalPrivateKind) and persists admin visibility atomically at write
// time, and (b) strict-decodes IntakeCall.CredentialSelection on the intake
// archive instead of rejecting the whole call record with 400. An older
// Server omits the field, so a node keeps every selection-shaped payload —
// private journal originals and intake call selections — off the wire
// toward it and retains the evidence locally per the private retention
// semantics. This is the configuration-free protocol compatibility gate for
// the selection evidence; no flag, env var or product switch exists.
const CredentialSelectionArchiveVersion = 1

// CredentialBootstrap is the GET response of the bootstrap endpoint: the
// derived credential-ID key plus the node's project/identity model
// projections. It rides only the node-authenticated operations channel and
// must never appear in admin results, heartbeats or logs.
type CredentialBootstrap struct {
	Key      []byte                    `json:"key"`
	Projects []CredentialProjectModels `json:"projects"`
	// QuotaReportVersion, when present and at least
	// CredentialQuotaReportVersion, tells the node this Server accepts
	// quota observations in the credential report. An older Server omits
	// the field; the node then leaves QuotaObservations empty, which keeps
	// the old Server's strict JSON decoding intact.
	QuotaReportVersion int `json:"quota_report_version,omitempty"`
	// SelectionArchiveVersion, when present and at least
	// CredentialSelectionArchiveVersion, tells the node this Server accepts
	// the credential-selection evidence (#1194): the private original
	// ingress kind and the intake call's credential_selection field. An
	// older Server omits the field (and strict-decodes both surfaces), so
	// the node keeps selection evidence off the wire toward it.
	SelectionArchiveVersion int `json:"selection_archive_version,omitempty"`
}

// Validate enforces the bootstrap payload shape: each project entry a
// valid logical project ID, each projection a valid logical identity ID,
// a known role when set, and a well-formed model preference when present.
// Error messages name the field, never the rejected value.
func (b CredentialBootstrap) Validate() error {
	for i, p := range b.Projects {
		if !ValidID(p.Project) {
			return fmt.Errorf("projects[%d]: project is not a valid logical ID", i)
		}
		for j, m := range p.Models {
			if !ValidIdentityID(m.Identity) {
				return fmt.Errorf("projects[%d].models[%d]: identity is not a valid logical ID", i, j)
			}
			if m.Role != "" && !ValidCredentialRole(m.Role) {
				return fmt.Errorf("projects[%d].models[%d]: role is not valid", i, j)
			}
			if m.Scope != "" && !ValidCredentialScope(m.Scope) {
				return fmt.Errorf("projects[%d].models[%d]: scope is not valid", i, j)
			}
			if m.Model != nil {
				if m.Model.CLI != "" && !ValidIdentityCLI(m.Model.CLI) {
					return fmt.Errorf("projects[%d].models[%d]: model cli is not valid", i, j)
				}
				if m.Model.Model != "" && !ValidIdentityModel(m.Model.Model) {
					return fmt.Errorf("projects[%d].models[%d]: model is not a valid logical model ID", i, j)
				}
				if m.Model.Effort != "" && !ValidIdentityEffort(m.Model.Effort) {
					return fmt.Errorf("projects[%d].models[%d]: model effort is not valid", i, j)
				}
			}
		}
	}
	return nil
}
