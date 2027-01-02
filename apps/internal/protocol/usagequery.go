package protocol

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// Usage query contract (#645) --------------------------------------------
//
// The Server aggregates per-request model usage facts that Team and Intake
// already archive inside their existing records (no separate store), and
// serves both a drillable aggregation and the per-request detail behind it.
// Every dimension a row carries comes from the archived record's outer
// context; a dimension the source cannot prove stays empty, never guessed.

// Usage states a query can narrow to. They mirror usage.State so a filter
// for "true zero" cannot silently include an unknown.
const (
	UsageStateReported = usage.StateReported
	UsageStateTrueZero = usage.StateTrueZero
	UsageStateMissing  = usage.StateMissing
)

// ErrUsageQuery marks an invalid usage query: a bad date or timezone, an
// unknown state, or a negative limit.
var ErrUsageQuery = errors.New("invalid usage query")

// UsageQuery narrows one usage read. Every text field is an exact match on
// the archived dimension; an empty field filters nothing. Date selects one
// calendar day (YYYY-MM-DD) bucketed in TimeZone (empty means UTC) by the
// moment the request actually happened — a fact without a usable timestamp
// never matches a day, it stays "unknown" in an unfiltered read. State
// narrows to one usage evidence class; Limit caps the returned details
// (newest first, 0 keeps everything).
type UsageQuery struct {
	Project      string `json:"project,omitempty"`
	Issue        string `json:"issue,omitempty"`
	Channel      string `json:"channel,omitempty"`      // intake channel (web, feishu) or team source
	Conversation string `json:"conversation,omitempty"` // intake conversation identity
	// Session narrows to one Team run's non-secret session marker
	// (UsageDetail.RecordKey for channel=team). It never carries a claim
	// credential and never matches private intake conversations; empty
	// filters nothing. Additive #832 field.
	Session  string `json:"session,omitempty"`
	Role     string `json:"role,omitempty"` // team role, or "intake"
	Agent    string `json:"agent,omitempty"`
	Device   string `json:"device,omitempty"`
	CLI      string `json:"cli,omitempty"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Credential narrows to one derived credential ID (the #1193
	// CredentialIDPrefix form, admin-restricted). Shape-checked only; the
	// Server matches exact archived IDs. Additive #1194 field; empty
	// filters nothing and old behaviour is unchanged.
	Credential string `json:"credential,omitempty"`
	State      string `json:"state,omitempty"` // reported, true-zero, missing
	Date       string `json:"date,omitempty"`  // YYYY-MM-DD in TimeZone
	TimeZone   string `json:"time_zone,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

// Validate reports whether the query is well-formed. The diagnostic says
// what the parameter needs and never echoes a raw filesystem path.
func (q UsageQuery) Validate() error {
	if q.Date != "" {
		if _, err := time.Parse("2006-01-02", q.Date); err != nil {
			return errors.New("date 需要 YYYY-MM-DD 格式")
		}
	}
	if q.TimeZone != "" {
		if _, err := time.LoadLocation(q.TimeZone); err != nil {
			if _, err2 := parseFixedZone(q.TimeZone); err2 != nil {
				return errors.New("time_zone 需要 IANA 时区名或 UTC 偏移（如 +08:00）")
			}
		}
	}
	switch usage.State(q.State) {
	case "", usage.StateReported, usage.StateTrueZero, usage.StateMissing:
	default:
		return errors.New("state 需要 reported、true-zero 或 missing")
	}
	if q.Limit < 0 {
		return errors.New("limit 需要非负整数")
	}
	if q.Credential != "" && !validCredentialIDShape(q.Credential) {
		return errors.New("credential 需要派生凭据 ID（cvv1- 前缀）")
	}
	return nil
}

// Location resolves the query's timezone, defaulting to UTC.
func (q UsageQuery) Location() (*time.Location, error) {
	if q.TimeZone == "" {
		return time.UTC, nil
	}
	if loc, err := time.LoadLocation(q.TimeZone); err == nil {
		return loc, nil
	}
	return parseFixedZone(q.TimeZone)
}

// parseFixedZone accepts a UTC offset like "+08:00" or "-0530".
func parseFixedZone(name string) (*time.Location, error) {
	name = strings.ReplaceAll(name, ":", "")
	if len(name) != 5 || (name[0] != '+' && name[0] != '-') {
		return nil, ErrUsageQuery
	}
	hh, err := strconv.Atoi(name[1:3])
	if err != nil || hh > 23 {
		return nil, ErrUsageQuery
	}
	mm, err := strconv.Atoi(name[3:5])
	if err != nil || mm > 59 {
		return nil, ErrUsageQuery
	}
	off := hh*3600 + mm*60
	if name[0] == '-' {
		off = -off
	}
	return time.FixedZone(name, off), nil
}

// UsageCostRow is one money bucket inside an aggregate row: requests that
// share the same reported cost source, currency, basis and pricing version.
// Amount is nil when no request in the bucket carried a usable amount; a
// reported zero stays a zero. CostUnknown counts the row's requests with
// no verifiable money fact at all — unknown stays visible, never folded in.
type UsageCostRow struct {
	Currency       string   `json:"currency,omitempty"`
	Basis          string   `json:"basis,omitempty"` // actual, estimated, unknown
	PricingVersion string   `json:"pricing_version,omitempty"`
	Source         string   `json:"source,omitempty"`
	Amount         *float64 `json:"amount,omitempty"`
	Requests       int      `json:"requests"`
}

// UsageRow is one aggregation bucket across all requested dimensions. Two
// facts land in the same row exactly when every dimension matches. Token
// sums keep provider semantics: input is what the provider counts as input,
// cache read and write are separate items and are never folded into input.
// A nil token sum means no fact in the row reported that item — unknown,
// never zero; a non-nil sum may legitimately be zero.
type UsageRow struct {
	Date             string `json:"date,omitempty"` // YYYY-MM-DD in the query timezone, or "unknown"
	Project          string `json:"project,omitempty"`
	Issue            string `json:"issue,omitempty"`
	Channel          string `json:"channel,omitempty"`
	Role             string `json:"role,omitempty"`
	Agent            string `json:"agent,omitempty"`
	Device           string `json:"device,omitempty"`
	CLI              string `json:"cli,omitempty"`
	Provider         string `json:"provider,omitempty"`
	Model            string `json:"model,omitempty"`
	Requests         int    `json:"requests"`
	Reported         int    `json:"reported"`
	TrueZero         int    `json:"true_zero"`
	Missing          int    `json:"missing"`
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`

	Costs       []UsageCostRow `json:"costs,omitempty"`
	CostUnknown int            `json:"cost_unknown"`
}

// UsageDetail is one deduplicated request with the context it was archived
// under and the fact itself. RecordChannel/RecordConversation/RecordKey
// locate the archived record; Fact.File and Fact.Line cite the original
// bytes, so every aggregate number can be drilled to its source.
type UsageDetail struct {
	// Request context.
	Date    string `json:"date,omitempty"` // bucket in the query timezone, or "unknown"
	Project string `json:"project,omitempty"`
	Issue   string `json:"issue,omitempty"`
	Channel string `json:"channel,omitempty"`
	Role    string `json:"role,omitempty"`
	Agent   string `json:"agent,omitempty"`
	Device  string `json:"device,omitempty"`
	CLI     string `json:"cli,omitempty"`
	// Archived record locator.
	RecordChannel      string `json:"record_channel,omitempty"`
	RecordConversation string `json:"record_conversation,omitempty"`
	RecordKey          string `json:"record_key,omitempty"`
	RecordKind         string `json:"record_kind,omitempty"`
	CallKind           string `json:"call_kind,omitempty"`
	RecordTime         string `json:"record_time,omitempty"`
	// Original-record linkage proven from the archived facts, never
	// inferred: RecordEventID is the exact archived journal summary event
	// (Team entries; empty for private Intake records with no public log
	// event), RecordDigest the archived original digest the entry was read
	// from or cites, RecordRel that original's archive-relative name, and
	// RecordAttempt the launch attempt identity when the source recorded
	// one. Empty fields mean unproven/missing, never an empty value.
	RecordEventID string `json:"record_event_id,omitempty"`
	RecordDigest  string `json:"record_digest,omitempty"`
	RecordRel     string `json:"record_rel,omitempty"`
	RecordAttempt int    `json:"record_attempt,omitempty"`
	// The deduplicated per-request fact.
	Fact usage.Fact `json:"fact"`

	// Admin credential-attribution sidecar (#1194, additive; empty on
	// every non-admin surface). CredentialSelection cites the archived
	// selection record's ID (CredentialSelection.ID) when this request's
	// credential is provably that selection's; CredentialAttribution
	// states known/unknown for THIS request alone, with exactly one fixed
	// reason when unknown — one native session reused across rounds can
	// carry a launch whose requests are partly proven and partly unknown,
	// so attribution is per request and never inferred from the whole
	// launch. Empty fields mean unproven, never a filled-in answer.
	CredentialSelection         string `json:"credential_selection,omitempty"`
	CredentialAttribution       string `json:"credential_attribution,omitempty"`
	CredentialAttributionReason string `json:"credential_attribution_reason,omitempty"`
	// Admin plan citation (#1197, additive; empty on every non-admin
	// surface). PlanID/PlanName cite the confirmed #1196 plan that contains
	// THIS request's own attributed credential — a CURRENT, re-checkable
	// association looked up at read time through the existing plan store,
	// never evidence that the plan already covered the credential when the
	// request ran. The lookup follows the request's proven attribution
	// alone, so a rotated request whose attribution is unknown never
	// inherits another attempt's plan. A credential outside every
	// confirmed plan, an unprovable attribution and a failed plan read all
	// leave the fields empty: unproven, never guessed.
	PlanID   string `json:"plan_id,omitempty"`
	PlanName string `json:"plan_name,omitempty"`
}

// UsageReport is one usage read: the full aggregation over the matching
// requests, up to Limit drill-down details (newest first), and the bounded
// gaps — scopes that could not be read. A report with gaps is not a
// complete answer and says so; an unread period is never served as zero.
//
// Admin credential sidecar (#1194, additive): Selections carries the
// launch-level credential-selection records behind the matching requests,
// and Unattributed counts matching requests whose credential attribution
// is not provable (old archives, unlinked requests, session rotation).
// They are counted and labelled, never guessed into a selection. The
// original aggregation and every existing field are unchanged — the same
// report serves both surfaces; there is no parallel report type.
type UsageReport struct {
	Generated string        `json:"generated"`
	TimeZone  string        `json:"time_zone"`
	Rows      []UsageRow    `json:"rows"`
	Details   []UsageDetail `json:"details,omitempty"`
	Gaps      []LogGap      `json:"gaps,omitempty"`

	Selections   []CredentialSelection `json:"selections,omitempty"`
	Unattributed int                   `json:"unattributed,omitempty"`
}

// Validate enforces the additive admin sidecar: every selection record
// and every per-request attribution citation must be well-formed, and the
// unattributed count is non-negative. Existing fields carry no new
// constraints, so previously valid reports stay valid.
func (r UsageReport) Validate() error {
	if r.Unattributed < 0 {
		return fmt.Errorf("unattributed must be non-negative")
	}
	for i, s := range r.Selections {
		if err := s.Validate(); err != nil {
			return fmt.Errorf("selections[%d]: %v", i, err)
		}
	}
	for i, d := range r.Details {
		if err := ValidateCredentialAttribution(d.CredentialAttribution, d.CredentialAttributionReason); err != nil {
			return fmt.Errorf("details[%d]: %v", i, err)
		}
		if d.CredentialSelection != "" && d.CredentialAttribution == "" {
			return fmt.Errorf("details[%d]: cites a selection without an attribution state", i)
		}
	}
	return nil
}
