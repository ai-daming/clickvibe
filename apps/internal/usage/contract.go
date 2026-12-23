// Package usage defines the shared, per-request model usage contract for
// Issue #645. Team, Intake and Server all speak these types so that a
// request fact is recorded once, at the source, and every later consumer
// (queries, Token Monitor compatibility output, external sync) merges the
// same way.
//
// The contract follows the identifiers and archive conventions already
// shipped by the native capture work (#641 evidence records, #639 archive
// index, #705 persistence flags): a fact anchors to a CLI, a native
// session and a provider request identity, and cites the allowlisted
// original file and line it was read from.
//
// Invariants (#645):
//   - Actual usage, unknown and a measured zero are three different
//     things. Absent fields stay absent; explicit zeros survive.
//   - Provider semantics are preserved verbatim: input, output, cache
//     read/write and any other reported item keep the original JSON
//     object; the typed fields are convenience projections only.
//   - Costs distinguish actual paid, estimated and a pricing version.
//   - Time is the moment the request actually happened, RFC 3339, so a
//     day can be checked in a stated timezone.
//
// Wave 1 is the contract and the merge boundary only: no Team/Intake
// production entry point, no Server query, no external sync.
package usage

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Origin names where a per-request fact was observed. The ranking below is
// the merge precedence: the native session transcript is authoritative,
// the raw stdout stream supplements it, and the terminal result line is
// the weakest summary.
const (
	OriginNative   = "native-session"
	OriginStream   = "stdout-stream"
	OriginTerminal = "terminal"
)

// Cost bases. Actual is a paid amount reported by the provider; Estimated
// is derived from a price table; Unknown means no verifiable amount. A
// PricingVersion pins the price table an estimate or billed amount was
// computed against.
const (
	CostActual    = "actual"
	CostEstimated = "estimated"
	CostUnknown   = "unknown"
)

// Fact is one model request and everything actually observed about it.
// Pointer and RawMessage fields separate "not reported" (nil) from a
// reported value, including a reported zero. A request that ran but whose
// usage was never reported contributes a missing-report fact, never a
// fabricated zero.
type Fact struct {
	// Identity. CLI and NativeSessionID reuse the #641 evidence
	// identifiers; the provider RequestID or MessageID, when the
	// provider emitted one, is the stable request identity that makes
	// deduplication immune to replay, rescan and dual sources.
	CLI             string `json:"cli,omitempty"`
	NativeSessionID string `json:"native_session_id,omitempty"`
	RequestID       string `json:"request_id,omitempty"`
	MessageID       string `json:"message_id,omitempty"`
	// Index is the per-source request sequence within the source the
	// fact was read from. It is evidence bookkeeping, not identity.
	Index int `json:"index,omitempty"`

	// Source and original. Origin ranks the observation channel; File is
	// the allowlisted relative name and Line the record inside it, the
	// same anchors the #639 archive index already stores, so an
	// aggregate can always be drilled down to the original bytes.
	Origin   string          `json:"origin,omitempty"`
	File     string          `json:"file,omitempty"`
	Line     int             `json:"line,omitempty"`
	RawUsage json.RawMessage `json:"raw_usage,omitempty"`

	// Time is when the request actually happened, RFC 3339 with offset.
	// Empty means the source did not date the request; it is unknown,
	// never silently reassigned to another day.
	OccurredAt string `json:"occurred_at,omitempty"`

	// Request attributes exactly as reported.
	Model      string `json:"model,omitempty"`
	Provider   string `json:"provider,omitempty"`
	API        string `json:"api,omitempty"`
	StopReason string `json:"stop_reason,omitempty"`
	IsError    *bool  `json:"is_error,omitempty"`
	ErrorKind  string `json:"error_kind,omitempty"`

	// Tokens keep provider semantics: Input includes what the provider
	// includes and excludes what it excludes; cache read and write stay
	// separate items. A nil field was not reported; a non-nil zero is a
	// measured zero.
	InputTokens      *int64 `json:"input_tokens,omitempty"`
	OutputTokens     *int64 `json:"output_tokens,omitempty"`
	CacheReadTokens  *int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens *int64 `json:"cache_write_tokens,omitempty"`

	// Cost. A nil Cost is unknown cost; a Cost with a nil Amount is a
	// reported cost record without a usable amount, still cited.
	Cost *Cost `json:"cost,omitempty"`

	// Provider switch (fallback). A fact for the request that actually
	// succeeded after a switch cites which model/provider was tried
	// before it and why the switch happened, so a failed-then-switched
	// request is distinguishable from a plain success.
	Attempt          int    `json:"attempt,omitempty"`
	PreviousModel    string `json:"previous_model,omitempty"`
	PreviousProvider string `json:"previous_provider,omitempty"`
	SwitchReason     string `json:"switch_reason,omitempty"`
}

// Cost is one verifiable money fact attached to a request.
type Cost struct {
	// Amount is nil when unknown and a real zero when billed as zero.
	Amount *float64 `json:"amount,omitempty"`
	// Currency is the reported currency code; empty when unreported.
	Currency string `json:"currency,omitempty"`
	// Basis is CostActual, CostEstimated or CostUnknown.
	Basis string `json:"basis,omitempty"`
	// PricingVersion pins the price table behind an estimate or bill.
	PricingVersion string `json:"pricing_version,omitempty"`
	// Source names where the money fact came from (for example the
	// provider usage record or a named price table).
	Source string `json:"source,omitempty"`
}

// State classifies one fact's usage evidence.
type State string

const (
	// StateReported: at least one usage item was reported.
	StateReported State = "reported"
	// StateTrueZero: a usage record was reported with at least one known
	// token item and every known token item is an explicit zero — a real
	// zero, never reinterpreted.
	StateTrueZero State = "true-zero"
	// StateMissing: the request ran but no verifiable usage record was
	// reported. It counts as a missing report, never as zero.
	StateMissing State = "missing"
)

// State classifies the fact per the #645 invariant that actual usage,
// unknown and a real zero stay distinct.
func (f Fact) State() State {
	hasKnownZero := false
	for _, v := range []*int64{f.InputTokens, f.OutputTokens, f.CacheReadTokens, f.CacheWriteTokens} {
		if v == nil {
			continue
		}
		if *v != 0 {
			return StateReported
		}
		hasKnownZero = true
	}
	if hasKnownZero {
		// At least one token item was reported as an explicit zero and
		// none reported a value: a real zero, never reinterpreted.
		return StateTrueZero
	}
	// A raw usage object alone is not a zero. An empty object or one
	// carrying none of the four token items (an API-error line's
	// "usage":{} is the common shape) reports nothing verifiable about
	// tokens — the record ran but its usage stays unknown, so it counts
	// as a missing report. The raw bytes stay verbatim on the fact for
	// drill-down; the classification just refuses to call it a zero.
	return StateMissing
}

// Key returns the stable dedup identity of a fact. Two facts describe the
// same request — across replay, repeated sync and dual sources — exactly
// when their keys are equal:
//
//  1. CLI + native session + provider RequestID, when the provider
//     emitted one;
//  2. otherwise CLI + native session + MessageID;
//  3. otherwise CLI + native session + origin-ranked channel + the
//     per-source request index, the weakest identity: two channels
//     without provider identifiers cannot prove they saw the same
//     request, so they stay distinct rather than risk double counting by
//     guesswork.
//
// An empty key ("") means the fact has neither a session nor a source
// index and cannot be deduplicated; Merge keeps such facts as-is.
func (f Fact) Key() string {
	if f.CLI == "" && f.NativeSessionID == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(f.CLI)
	b.WriteByte('\x1f')
	b.WriteString(f.NativeSessionID)
	b.WriteByte('\x1f')
	switch {
	case f.RequestID != "":
		b.WriteString("req:")
		b.WriteString(f.RequestID)
	case f.MessageID != "":
		b.WriteString("msg:")
		b.WriteString(f.MessageID)
	default:
		b.WriteString("idx:")
		b.WriteString(originRankLabel(f.Origin))
		b.WriteByte(':')
		b.WriteString(strconv.Itoa(f.Index))
	}
	return b.String()
}

// originRank maps an origin to its merge precedence label: native first,
// then the stream, then the terminal summary. Unknown origins rank last.
func originRank(origin string) int {
	switch origin {
	case OriginNative:
		return 0
	case OriginStream:
		return 1
	case OriginTerminal:
		return 2
	}
	return 3
}

func originRankLabel(origin string) string {
	return strconv.Itoa(originRank(origin))
}
