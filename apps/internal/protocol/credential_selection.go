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
//   - The launch identity IS JournalUsageLaunch (#645), reused verbatim —
//     no parallel struct — so a selection, its usage.json and its journal
//     summary stay one provable unit. Attempt is the existing 1-based actual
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
// UsageDetail. No aggregation mixes the two. Requests is a pointer: nil
// means the launch did not record how many requests it made (no
// evidence), while a present 0 is a proven zero — the two stay
// distinguishable. Classified counts require the launch total.
//
// Attribution vocabulary — whether ONE request can actually be tied to
// this selection's credential. It is per request, stated on the
// UsageDetail sidecar, never inferred from the whole launch: one native
// session reused across rounds can carry a launch whose requests are
// partly proven and partly unknown, so a single launch-level verdict
// would guess. Known is stated only with request-anchored evidence;
// unknown carries exactly one fixed reason. Session reuse across a
// credential rotation, archives that predate attribution, and requests
// whose own evidence cannot be linked are unknown, never guessed (无法验
// 证的历史归属不猜测).
//
// Producer surfaces (wave 1 decides, wiring follows):
//
//   - Runner archives one selection record per launch/attempt as a NAMED
//     sidecar (CredentialSelectionName) next to usage.json, cited like
//     any other journal original; nothing is inlined into the public
//     JournalSummary. The Server reads it back through the same original
//     store by digest and serves it only on the admin surface.
//   - Intake archives the same record shape beside its existing call
//     record, and keeps credential content out of every public read
//     entry; its public readers must be checked and trimmed together
//     with the writer.
//   - The Server serves selections on the EXISTING UsageReport as an
//     additive admin sidecar (Selections/Unattributed), keeping the
//     original aggregate query and every existing field compatible — no
//     parallel report type. Details carry the per-request attribution
//     sidecar; a selection quoted without its details stays locatable
//     through its own outer project/issue/device and record locator
//     fields. The existing Agent dimension answers "which member"; no
//     synonymous Member query parameter is added.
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

// CredentialSelectionName is the Runner launch's credential-selection
// sidecar's spool relative name: one actual launch/attempt's selection
// record, archived as a named journal original beside usage.json
// (JournalUsageName) and cited by the same JournalSummary Files entry.
// Nothing selection-shaped is inlined into the public summary; the
// Server reads it back by digest through the same original store.
const CredentialSelectionName = "selection.json"

// CredentialSelectionSpoolName is the version-safe durable spool name of the
// same sidecar (#1194 mixed-version follow-up). A Runner rolled back to a
// release without the selection extension walks an unfinished spool with
// the legacy scanner, which lists every regular file except the fixed
// bookkeeping names and any "*.tmp" suffix — and hands each listed file to
// the ordinary original ingress, where an old Server publishes it to
// ordinary readers. The durable private bytes therefore live under a name
// that scanner can never enumerate: it ends in ".tmp", the legacy scanner's
// torn-write exclusion, so a rollback recovery publishes nothing instead of
// publishing the selection as an ordinary original. The name is also never
// any plain spool rel's transient write name (writeSpoolFile writes
// rel+".tmp"), so an ordinary spool write can never clobber it. The new Runner lists
// the name explicitly (spoolFileEntries) and hands it off under the
// admin-only private ingress kind; the archive-boundary citations match
// either name, so spools written by earlier builds of this extension
// archive privately too.
const CredentialSelectionSpoolName = "selection.admin.json.tmp"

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

// CredentialLaunch is the actual launch (Team) or call (Intake) identity
// a selection belongs to: exactly the existing JournalUsageLaunch (#645),
// reused — the same identities anchor the journal summary, the usage.json
// and the selection record, and none is re-derived here.
type CredentialLaunch = JournalUsageLaunch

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
	ID                string           `json:"id,omitempty"`                // producer's archive identity of THIS record; per-request details cite it
	Launch            CredentialLaunch `json:"launch"`                      // actual launch/call identity (JournalUsageLaunch, #645)
	Kind              string           `json:"kind"`                        // CredentialSelection*
	CandidatePosition int              `json:"candidate_position"`          // configured 0-based position of the used credential
	Credential        CredentialRef    `json:"credential"`                  // #1193 redacted conclusion; admin-only
	CLI               string           `json:"cli,omitempty"`               // trusted CLI identifier; empty = unattributed
	Provider          string           `json:"provider,omitempty"`          // public service/Provider label; empty = unknown
	Model             string           `json:"model,omitempty"`             // configured logical model ID; empty = unknown
	Skipped           []CredentialSkip `json:"skipped,omitempty"`           // cooldown-skip (and skipped-then-switch) evidence
	PreviousProvider  string           `json:"previous_provider,omitempty"` // failure-switch: candidate that failed immediately before, when known
	PreviousModel     string           `json:"previous_model,omitempty"`    // failure-switch: model that failed immediately before, when known
	SwitchReason      string           `json:"switch_reason,omitempty"`     // failure-switch: bounded redacted cause
	// CallID is the producer's own non-sensitive marker for the ONE model
	// call this record belongs to (#1194 grouping evidence): a Team round's
	// fallback candidates launch as adjacent launches with incrementing
	// attempts, and this marker is the direct same-round anchor that keeps
	// them one execution without time or adjacency guessing. A record whose
	// source never grouped its fallbacks (old archives) leaves it empty —
	// absence is honest, never inferred. Never a secret, never a prompt
	// reference; an opaque bounded producer label only.
	CallID  string `json:"call_id,omitempty"`
	Outcome string `json:"outcome"` // CredentialOutcome*
	// Outer locator (#645 dimensions): where this record was archived, so
	// a selection quoted independently of its details stays joinable to
	// the outer project/issue/device and record context. Every field is
	// the archived record's own value; one the source cannot prove stays
	// empty, never guessed.
	Project            string `json:"project,omitempty"`
	Issue              string `json:"issue,omitempty"`
	Device             string `json:"device,omitempty"`
	RecordChannel      string `json:"record_channel,omitempty"`      // intake channel or team source
	RecordConversation string `json:"record_conversation,omitempty"` // intake conversation identity
	RecordKey          string `json:"record_key,omitempty"`          // Intake record key / Team session key
	// Launch totals (#645 semantics): how many requests the launch made
	// and how their usage evidence classifies. They never enter
	// per-request rows. Requests is nil when the launch did not record a
	// request count — no evidence — and a present 0 is a proven zero;
	// classified counts require the total.
	Requests *int `json:"requests,omitempty"`
	Reported int  `json:"reported,omitempty"`
	TrueZero int  `json:"true_zero,omitempty"`
	Missing  int  `json:"missing,omitempty"`
	// OccurredAt is when the launch/call actually started, RFC 3339 with
	// offset; empty means the source did not date it (unknown, never
	// reassigned).
	OccurredAt string `json:"occurred_at,omitempty"`
	// RequestKeys cites the usage.Fact.Key() identities of the requests
	// actually anchored to THIS launch/call: for the Runner, the stdout-
	// stream and terminal facts of its own raw capture plus native-session
	// facts whose recorded time provably falls inside this launch, and the
	// same anchoring discipline for Intake's archived call facts. A request
	// whose key cannot be proven to belong to this selection is omitted —
	// an absent or empty key is not proof, and a reused session's earlier
	// requests are never claimed by a later launch (#1194: true request
	// evidence stays separate from startup; session reuse, rotation and
	// recovery never widen the anchor). Entries are non-empty and unique;
	// the launch total bounds them.
	RequestKeys []string `json:"request_keys,omitempty"`
}

// ValidateCredentialAttribution checks one per-request attribution
// sidecar (UsageDetail): a proven request states known without a reason;
// an unprovable request states unknown with exactly one fixed reason; a
// reason without a state is never accepted.
func ValidateCredentialAttribution(state, reason string) error {
	switch state {
	case CredentialAttributionKnown:
		if reason != "" {
			return fmt.Errorf("known attribution carries a reason")
		}
		return nil
	case CredentialAttributionUnknown:
		if !ValidCredentialAttributionReason(reason) {
			return fmt.Errorf("unknown attribution needs a fixed reason")
		}
		return nil
	case "":
		if reason != "" {
			return fmt.Errorf("attribution reason without an attribution state")
		}
		return nil
	default:
		return fmt.Errorf("credential attribution is not valid")
	}
}

// Validate enforces the selection contract. It keeps each kind meaning
// exactly one verified cause: initial has nothing before it,
// cooldown-skip cites at least one strictly-lower skipped position, and
// failure-switch follows at least one real earlier attempt and cites the
// failed previous candidate when its labels are known, or at least its
// recorded bounded cause when they are not. Credential values, paths and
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
	if s.CandidatePosition < 0 {
		return fmt.Errorf("candidate position must be non-negative")
	}
	if s.Launch.Attempt < 0 || s.Launch.Delegation < 0 || s.Launch.Launch < 0 {
		return fmt.Errorf("launch identity must be non-negative")
	}
	if s.Requests != nil && *s.Requests < 0 {
		return fmt.Errorf("launch totals must be non-negative")
	}
	if s.Reported < 0 || s.TrueZero < 0 || s.Missing < 0 {
		return fmt.Errorf("launch totals must be non-negative")
	}
	if s.Requests == nil && (s.Reported != 0 || s.TrueZero != 0 || s.Missing != 0) {
		return fmt.Errorf("classified request counts need the launch total")
	}
	if s.Requests != nil && s.Reported+s.TrueZero+s.Missing > *s.Requests {
		return fmt.Errorf("classified request counts exceed the launch total")
	}
	seenKeys := map[string]bool{}
	for i, key := range s.RequestKeys {
		if key == "" {
			return fmt.Errorf("request_keys[%d]: a request key is never empty", i)
		}
		if seenKeys[key] {
			return fmt.Errorf("request_keys[%d]: request keys are unique", i)
		}
		seenKeys[key] = true
	}
	if len(s.RequestKeys) > 0 {
		if s.Requests == nil {
			return fmt.Errorf("request keys need the launch total")
		}
		if len(s.RequestKeys) > *s.Requests {
			return fmt.Errorf("request keys exceed the launch total")
		}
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
		// The previous attempt's labels may be unknown (no explicit model
		// tag recorded); the switch itself is still proven by the actual
		// attempt ordinal and the recorded cause. At least one citation —
		// the failed candidate's identity or its bounded redacted cause —
		// must exist, so an unexplained switch is never accepted.
		if s.PreviousProvider == "" && s.PreviousModel == "" && s.SwitchReason == "" {
			return fmt.Errorf("failure switch must cite the candidate that failed before it or its recorded cause")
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
// per-request attribution state.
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
