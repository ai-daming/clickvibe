package protocol

// Issue #1194 wave 1: the shared credential-selection and historical
// attribution contract. It records, per actual CLI launch (Team) or model
// call (Intake), which configured credential was actually used, why that
// candidate was chosen, and how the selection's outcome relates to the
// per-request usage facts already archived by #645.
//
// The contract reuses, and never redefines, the existing identifiers:
//
//   - CredentialRef and the derived credential ID (#1193) name the
//     credential itself. They are protected identifiers: they appear ONLY
//     on the admin-restricted surfaces this contract defines. They must
//     never be added to ordinary heartbeats, agent-visible context, or
//     the raw public journal/snapshot payloads — those stay as shipped.
//   - CredentialCandidate.Position (#1193) is the configured 0-based
//     primary/backup order. This contract's CandidatePosition cites it
//     verbatim; it never re-derives precedence.
//   - The launch identity fields (session/member/delegation/launch/
//     attempt/instance) mirror JournalUsageLaunch (#645) and the existing
//     LaunchIdent, so a selection, its usage.json and its journal summary
//     stay one provable unit. Attempt is the existing 1-based actual
//     attempt number the Team assigns AFTER filtering cooled-down
//     candidates — it is an actual-attempt ordinal, never a configured
//     position. That is exactly the pre-cooldown position vs actual
//     attempt distinction #1194 asks for.
//
// Selection vocabulary — one value per launch/attempt, each meaning one
// verified cause:
//
//   - initial: the round's first candidate, chosen in configured order
//     with nothing skipped and nothing failed before it (旧团队沿用旧主用
//     与新团队按新配置走新主用都落在这里：配置顺序来自当时的报告).
//   - cooldown-skip: this attempt's candidate is the first configured
//     candidate NOT under cooldown — one or more higher-priority
//     candidates were provably skipped, each recorded in Skipped with its
//     configured position and the bounded redacted cooldown cause
//     (主用冷却直接走备用).
//   - failure-switch: the previous actual attempt failed and this attempt
//     switched — PreviousProvider/PreviousModel/SwitchReason cite the
//     candidate that failed immediately before, with the same bounded
//     redacted semantics as usage.Fact (#645) (主用失败切到备用).
//
// A 429 rate limit is a cooldown cause, never itself evidence of quota
// exhaustion: SwitchReason and Skip reasons carry the bounded redacted
// cause verbatim; they are never rewritten into a quota verdict.
//
// Outcome vocabulary — one value per selection, independent of the native
// request/usage records: confirmed means at least one request's usage
// fact is verified under this selection; unreported means requests ran
// but no usage was verifiable; failed means recorded failure(s) with no
// successful request; unknown means the evidence to classify is absent.
// Missing evidence is labelled, never filled with a zero or a success,
// and a selection without launch evidence never claims billing.
//
// Launch totals (Requests/Reported/TrueZero/Missing) live ONLY on the
// selection record; per-request facts stay usage.Fact rows inside
// UsageDetail. No aggregation mixes the two.
//
// Attribution vocabulary — whether the requests of a record can actually
// be tied to this selection's credential. Known is stated only with
// launch-anchored evidence; unknown carries exactly one fixed reason.
// Session reuse across a credential rotation, archives that predate
// attribution, and requests whose own evidence cannot be linked are
// unknown, never guessed (无法验证的历史归属不猜测).
//
// Wave 1 scope: types, vocabulary and validation only. No Team/Intake/
// Server wiring, no storage or route changes, and — by decision — no new
// field on MemberSnapshot/TeamSnapshot: the live snapshot already exposes
// the proven active Model/Provider, and the credential ID belongs to this
// admin-only historical surface, not to the real-time tick.

import (
	"fmt"
	"time"
)

// Selection kinds. Exactly one per selection record.
const (
	CredentialSelectionInitial       = "initial"
	CredentialSelectionCooldownSkip  = "cooldown-skip"
	CredentialSelectionFailureSwitch = "failure-switch"
)

// ValidCredentialSelection reports whether k is a wire-valid selection kind.
func ValidCredentialSelection(k string) bool {
	switch k {
	case CredentialSelectionInitial, CredentialSelectionCooldownSkip,
		CredentialSelectionFailureSwitch:
		return true
	}
	return false
}

// Provenance of a selection record: which producer archived it. The Team
// journal and the Intake call archive each record their own selections;
// neither invents the other's.
const (
	CredentialSourceTeam   = "team"
	CredentialSourceIntake = "intake"
)

// ValidCredentialSource reports whether s is a wire-valid provenance.
func ValidCredentialSource(s string) bool {
	return s == CredentialSourceTeam || s == CredentialSourceIntake
}

// Outcome classes of one selection, independent of the native
// request/usage records. Unknown is a labelled evidence gap, never a
// filled-in success or zero.
const (
	CredentialOutcomeConfirmed  = "confirmed"
	CredentialOutcomeUnreported = "unreported"
	CredentialOutcomeFailed     = "failed"
	CredentialOutcomeUnknown    = "unknown"
)

// ValidCredentialOutcome reports whether o is a wire-valid outcome.
func ValidCredentialOutcome(o string) bool {
	switch o {
	case CredentialOutcomeConfirmed, CredentialOutcomeUnreported,
		CredentialOutcomeFailed, CredentialOutcomeUnknown:
		return true
	}
	return false
}

// Attribution states of a record's request-to-credential linkage.
const (
	CredentialAttributionKnown   = "known"
	CredentialAttributionUnknown = "unknown"
)

// Fixed, non-sensitive reasons a CredentialAttributionUnknown record
// carries. The set is closed: a producer that cannot classify the gap
// must not invent a reason.
const (
	// CredentialAttributionReasonPreArchive: the record predates
	// credential attribution, so no selection evidence exists (旧数据沿用
	// 未知语义，不按当前配置反推).
	CredentialAttributionReasonPreArchive = "pre-archive"
	// CredentialAttributionReasonUnlinked: the request's own evidence
	// (session/request identity) cannot be tied to a launch selection.
	CredentialAttributionReasonUnlinked = "unlinked-request"
	// CredentialAttributionReasonSessionRotated: the native session was
	// reused across a credential rotation, so launch-time selection does
	// not prove the request's credential.
	CredentialAttributionReasonSessionRotated = "session-rotated"
)

// ValidCredentialAttributionReason reports whether r is a wire-valid
// unknown-attribution reason.
func ValidCredentialAttributionReason(r string) bool {
	switch r {
	case CredentialAttributionReasonPreArchive,
		CredentialAttributionReasonUnlinked,
		CredentialAttributionReasonSessionRotated:
		return true
	}
	return false
}

// CredentialLaunch identifies the actual launch (Team) or call (Intake) a
// selection belongs to. The fields mirror JournalUsageLaunch (#645) and
// the existing LaunchIdent so the same identities anchor the journal
// summary, the usage.json and the selection record. All fields reuse the
// existing derivations; none is re-derived here.
type CredentialLaunch struct {
	Session    string `json:"session,omitempty"`
	Member     string `json:"member,omitempty"`
	Delegation int    `json:"delegation,omitempty"`
	Launch     int    `json:"launch,omitempty"`
	Attempt    int    `json:"attempt,omitempty"` // 1-based actual attempt; 0 = not recorded
	Instance   string `json:"instance,omitempty"`
}

// CredentialSkip records one higher-priority configured candidate that
// was provably skipped before this attempt. Position is the configured
// 0-based order (CredentialCandidate.Position) and is strictly lower than
// the chosen candidate's position. Reason is the bounded, redacted
// cooldown/failure cause verbatim — a 429 stays a rate-limit cause, never
// a quota verdict — and stays empty when the cause was not recorded.
type CredentialSkip struct {
	Position int    `json:"position"`
	Reason   string `json:"reason,omitempty"`
}

// CredentialSelection is one launch's/call's redacted credential-selection
// record. Source names the producer; Launch the actual identity; Kind why
// this candidate was chosen; CandidatePosition the chosen candidate's
// configured position; Credential the redacted conclusion for the
// credential actually used. Outcome and the launch totals are launch-level
// facts, independent of and never merged into per-request rows.
type CredentialSelection struct {
	Source            string           `json:"source"`                      // CredentialSource*
	Launch            CredentialLaunch `json:"launch"`                      // actual launch/call identity
	Kind              string           `json:"kind"`                        // CredentialSelection*
	CandidatePosition int              `json:"candidate_position"`          // configured 0-based position of the used credential
	Credential        CredentialRef    `json:"credential"`                  // #1193 redacted conclusion; admin-only
	CLI               string           `json:"cli,omitempty"`               // trusted CLI identifier; empty = unattributed
	Provider          string           `json:"provider,omitempty"`          // public service/Provider label; empty = unknown
	Model             string           `json:"model,omitempty"`             // configured logical model ID; empty = unknown
	Skipped           []CredentialSkip `json:"skipped,omitempty"`           // cooldown-skip (and skipped-then-switch) evidence
	PreviousProvider  string           `json:"previous_provider,omitempty"` // failure-switch: candidate that failed immediately before
	PreviousModel     string           `json:"previous_model,omitempty"`    // failure-switch: model that failed immediately before
	SwitchReason      string           `json:"switch_reason,omitempty"`     // failure-switch: bounded redacted cause
	Outcome           string           `json:"outcome"`                     // CredentialOutcome*
	// Launch totals (#645 semantics): requests the launch made and how
	// their usage evidence classifies. They never enter per-request rows.
	Requests int `json:"requests"`
	Reported int `json:"reported,omitempty"`
	TrueZero int `json:"true_zero,omitempty"`
	Missing  int `json:"missing,omitempty"`
	// Attribution of the record's requests to this selection's credential.
	Attribution       string `json:"attribution"`                  // CredentialAttribution*
	AttributionReason string `json:"attribution_reason,omitempty"` // fixed reason; only with unknown
	// OccurredAt is when the launch/call actually started, RFC 3339 with
	// offset; empty means the source did not date it (unknown, never
	// reassigned).
	OccurredAt string `json:"occurred_at,omitempty"`
}

// Validate enforces the selection contract. It keeps each kind meaning
// exactly one verified cause: initial has nothing before it,
// cooldown-skip cites at least one strictly-lower skipped position, and
// failure-switch cites the candidate that failed immediately before and
// follows at least one real earlier attempt. Credential values, paths and
// error text are structurally impossible here: CredentialRef redacts, and
// reasons are producer-supplied bounded strings. Error messages name the
// field, never the rejected value.
func (s CredentialSelection) Validate() error {
	if !ValidCredentialSource(s.Source) {
		return fmt.Errorf("credential selection source is not valid")
	}
	if !ValidCredentialSelection(s.Kind) {
		return fmt.Errorf("credential selection kind is not valid")
	}
	if !ValidCredentialOutcome(s.Outcome) {
		return fmt.Errorf("credential selection outcome is not valid")
	}
	if !ValidCredentialAttribution(s.Attribution) {
		return fmt.Errorf("credential attribution is not valid")
	}
	if s.Attribution == CredentialAttributionUnknown && !ValidCredentialAttributionReason(s.AttributionReason) {
		return fmt.Errorf("unknown attribution needs a fixed reason")
	}
	if s.Attribution == CredentialAttributionKnown && s.AttributionReason != "" {
		return fmt.Errorf("known attribution carries a reason")
	}
	if s.CandidatePosition < 0 {
		return fmt.Errorf("candidate position must be non-negative")
	}
	if s.Launch.Attempt < 0 || s.Launch.Delegation < 0 || s.Launch.Launch < 0 {
		return fmt.Errorf("launch identity must be non-negative")
	}
	if s.Requests < 0 || s.Reported < 0 || s.TrueZero < 0 || s.Missing < 0 {
		return fmt.Errorf("launch totals must be non-negative")
	}
	if s.Reported+s.TrueZero+s.Missing > s.Requests {
		return fmt.Errorf("classified request counts exceed the launch total")
	}
	if s.CLI != "" && !validCLIToolName(s.CLI) {
		return fmt.Errorf("cli is not a trusted identifier")
	}
	if s.Provider != "" && !ValidCredentialProvider(s.Provider) {
		return fmt.Errorf("provider is not a valid label")
	}
	if s.Model != "" && !ValidIdentityModel(s.Model) {
		return fmt.Errorf("model is not a valid logical model ID")
	}
	if s.OccurredAt != "" {
		if _, err := time.Parse(time.RFC3339, s.OccurredAt); err != nil {
			return fmt.Errorf("occurred_at needs RFC 3339 format")
		}
	}
	if err := s.Credential.Validate(); err != nil {
		return fmt.Errorf("credential: %v", err)
	}
	switch s.Kind {
	case CredentialSelectionInitial:
		if len(s.Skipped) > 0 {
			return fmt.Errorf("initial selection cannot cite skipped candidates")
		}
		if s.PreviousProvider != "" || s.PreviousModel != "" || s.SwitchReason != "" {
			return fmt.Errorf("initial selection cannot cite a previous candidate")
		}
		if s.Launch.Attempt > 1 {
			return fmt.Errorf("initial selection cannot follow earlier attempts")
		}
	case CredentialSelectionCooldownSkip:
		if len(s.Skipped) == 0 {
			return fmt.Errorf("cooldown skip must cite the skipped candidates")
		}
		if s.PreviousProvider != "" || s.PreviousModel != "" || s.SwitchReason != "" {
			return fmt.Errorf("cooldown skip cannot cite a previous candidate")
		}
		if s.Launch.Attempt > 1 {
			return fmt.Errorf("cooldown skip cannot follow earlier attempts")
		}
		for i, skip := range s.Skipped {
			if skip.Position < 0 || skip.Position >= s.CandidatePosition {
				return fmt.Errorf("skipped[%d]: position must be a strictly lower configured position", i)
			}
		}
	case CredentialSelectionFailureSwitch:
		if s.PreviousProvider == "" && s.PreviousModel == "" {
			return fmt.Errorf("failure switch must cite the candidate that failed before it")
		}
		if s.Launch.Attempt < 2 {
			return fmt.Errorf("failure switch must follow at least one earlier attempt")
		}
		for i, skip := range s.Skipped {
			if skip.Position < 0 || skip.Position >= s.CandidatePosition {
				return fmt.Errorf("skipped[%d]: position must be a strictly lower configured position", i)
			}
		}
	}
	return nil
}

// ValidCredentialAttribution reports whether a is a wire-valid
// attribution state.
func ValidCredentialAttribution(a string) bool {
	return a == CredentialAttributionKnown || a == CredentialAttributionUnknown
}

// validCredentialIDShape reports whether s has the derived credential ID
// shape (#1193): the versioned prefix followed by 64 lowercase hex
// characters. Shape only — the Server matches exact archived IDs.
func validCredentialIDShape(s string) bool {
	const prefix = CredentialIDPrefix + "-"
	if len(s) != len(prefix)+64 || s[:len(prefix)] != prefix {
		return false
	}
	for _, c := range s[len(prefix):] {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// CredentialHistoryReport is one admin historical read (#1194): the
// launch-level selection records behind the queried criteria, the
// deduplicated per-request details that cite them (the existing
// UsageDetail rows, optionally narrowed by credential), and the count of
// matching requests whose credential attribution is not provable. A
// report without launch evidence for a period states the gap through the
// unattributed count and Gaps; it never fabricates selections or zeroes.
type CredentialHistoryReport struct {
	Generated  string                `json:"generated"`
	TimeZone   string                `json:"time_zone"`
	Selections []CredentialSelection `json:"selections,omitempty"`
	Details    []UsageDetail         `json:"details,omitempty"`
	// Unattributed counts matching requests with no provable credential
	// attribution (old archives, unlinked requests, session rotation).
	// They are counted, never guessed into a selection.
	Unattributed int      `json:"unattributed"`
	Gaps         []LogGap `json:"gaps,omitempty"`
}

// Validate enforces every selection record and a non-negative
// unattributed count.
func (r CredentialHistoryReport) Validate() error {
	for i, s := range r.Selections {
		if err := s.Validate(); err != nil {
			return fmt.Errorf("selections[%d]: %v", i, err)
		}
	}
	if r.Unattributed < 0 {
		return fmt.Errorf("unattributed must be non-negative")
	}
	return nil
}
