package team

// Per-request usage facts for the Team path (#645). Every fact is derived
// only from what a launch actually preserved — the normalized evidence's
// requests and terminal record — and cites the allowlisted original file it
// was read from, so an aggregate can always be drilled back to the bytes.
// Nothing is estimated from characters, no absent field is zero-filled and
// a request that ran without a verifiable usage record stays a missing
// report, never a fabricated zero.
//
// The facts are written as spoolDir/usage.json next to evidence.json and
// travel to the permanent original store by the launch's existing handoff:
// replay, resumed handoff and full rescan stay deduplicated by the store's
// digest ledger, and the bounded counts live inside evidence.json so the
// archived originals remain self-describing.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// usageName is the spool-relative per-request usage fact file.
const usageName = "usage.json"

// usageCounts is the bounded, self-describing summary of one launch's
// per-request facts: how many requests were seen, how many reported real
// usage, how many reported a real zero and how many ran without a
// verifiable usage record. Absent kinds stay absent.
type usageCounts struct {
	Requests int `json:"requests"`
	Reported int `json:"reported,omitempty"`
	TrueZero int `json:"true_zero,omitempty"`
	Missing  int `json:"missing,omitempty"`
}

// usageRecord is the body of usage.json.
type usageRecord struct {
	Launch *protocol.JournalUsageLaunch `json:"launch,omitempty"`
	Facts  []usage.Fact                 `json:"facts"`
	Counts usageCounts                  `json:"counts"`
}

// usageLaunchOf projects the launch identity into the usage record. An
// unset identity (direct capture tests) stays absent; a real launch always
// carries its identity so an empty or repeated fact set is still bound to
// that one launch, never to another launch's identical bytes.
func usageLaunchOf(id LaunchIdent) *protocol.JournalUsageLaunch {
	if id == (LaunchIdent{}) {
		return nil
	}
	return &protocol.JournalUsageLaunch{
		Session: id.Session, Member: id.Member, Delegation: id.Deleg,
		Launch: id.Launch, Attempt: id.Attempt, Instance: id.Inst,
	}
}

// writeUsageFacts derives the per-request facts from the normalized
// evidence, writes spoolDir/usage.json with the launch identity and
// returns the bounded counts together with the facts themselves — the
// caller may cite only what the launch actually preserved. It runs only
// on facts already in memory: a failure here is a spool failure like an
// evidence write failure, never silently dropped.
func writeUsageFacts(spoolDir string, ev nativeEvidence, launch LaunchIdent) (usageCounts, []usage.Fact, error) {
	facts := usageFactsFromEvidence(ev)
	counts := usageCounts{Requests: len(facts)}
	for _, f := range facts {
		switch f.State() {
		case usage.StateReported:
			counts.Reported++
		case usage.StateTrueZero:
			counts.TrueZero++
		case usage.StateMissing:
			counts.Missing++
		}
	}
	body, err := json.Marshal(usageRecord{Launch: usageLaunchOf(launch), Facts: facts, Counts: counts})
	if err != nil {
		return counts, facts, err
	}
	return counts, facts, os.WriteFile(filepath.Join(spoolDir, usageName), body, 0o600)
}

// originFromSource maps the evidence's per-record source label to the
// contract's origin ranking: the raw stdout stream supplements, everything
// else was read from a native session file.
func originFromSource(source string) string {
	if source == "stdout" {
		return usage.OriginStream
	}
	return usage.OriginNative
}

// usageReportOf keeps every JSON-object usage record verbatim — including
// the empty "{}" an API-error line carries — so the original report stays
// drillable (see usage.ParseReportedUsage). The classification to missing
// vs true zero is Fact.State's job and never rewrites the raw report (#645).
func usageReportOf(raw json.RawMessage) json.RawMessage {
	return usage.ParseReportedUsage(raw)
}

// usageFactsFromEvidence builds one fact per observed model request, plus
// a terminal-origin fact whenever no request was observed at all and the
// evidence still carries a terminal result line — the stdout-only
// fallback path. The terminal record is then the only proof a request
// ran: one fact is emitted whatever its usage carries. A failure result
// with no usage object is a missing report (Intake emits the same fact);
// an empty usage object is likewise missing, never a real zero; explicit
// zeros and real usage on a failed request keep their reported values.
// A terminal summary that merely repeats usage already recorded per
// request is never emitted as a second fact: the per-request record is
// authoritative and a summary would risk double counting.
func usageFactsFromEvidence(ev nativeEvidence) []usage.Fact {
	facts := make([]usage.Fact, 0, len(ev.Requests)+1)
	// The launch's own attempt identity: facts of a fallback attempt cite
	// which candidate failed before them and why the round switched, so a
	// failed-then-switched request is distinguishable from a plain
	// success. A first attempt leaves all four fields unset.
	applySwitch := func(f *usage.Fact) {
		if ev.Attempt <= 0 {
			return
		}
		f.Attempt = ev.Attempt
		f.PreviousProvider = ev.PreviousProvider
		f.PreviousModel = ev.PreviousModel
		f.SwitchReason = ev.SwitchReason
	}
	for _, r := range ev.Requests {
		f := usage.Fact{
			CLI:             ev.CLI,
			NativeSessionID: ev.NativeSessionID,
			RequestID:       r.RequestID,
			MessageID:       r.MessageID,
			Index:           r.Index,
			Origin:          originFromSource(r.Source),
			File:            r.File,
			RawUsage:        usageReportOf(r.Usage),
			OccurredAt:      r.Timestamp,
			Model:           r.Model,
			Provider:        r.Provider,
			API:             r.API,
			StopReason:      r.StopReason,
			IsError:         r.IsError,
			ErrorKind:       r.ErrorKind,
		}
		f.InputTokens, f.OutputTokens, f.CacheReadTokens, f.CacheWriteTokens = usageTokensOf(r.Usage)
		f.Cost = usageCostOf(r.Usage)
		applySwitch(&f)
		facts = append(facts, f)
	}
	if len(facts) == 0 && ev.Terminal != nil {
		term := ev.Terminal
		f := usage.Fact{
			CLI:             ev.CLI,
			NativeSessionID: ev.NativeSessionID,
			Index:           len(ev.Requests) + 1,
			Origin:          usage.OriginTerminal,
			File:            term.File,
			RawUsage:        usageReportOf(term.Usage),
			OccurredAt:      term.Timestamp,
			Model:           ev.Model,
			Provider:        ev.Provider,
			StopReason:      term.StopReason,
			IsError:         term.IsError,
		}
		if f.StopReason == "" {
			f.StopReason = term.Subtype
		}
		// A failed request is real usage evidence too: it ran, but its
		// usage may never have been reported (Intake's claude result-row
		// semantics). The recorded is_error flag stands; an error subtype
		// without a flag marks the failure the same way.
		if (f.IsError == nil || !*f.IsError) && strings.HasPrefix(term.Subtype, "error") {
			isErr := true
			f.IsError = &isErr
		}
		if f.IsError != nil && *f.IsError && f.ErrorKind == "" {
			f.ErrorKind = term.Subtype
		}
		f.InputTokens, f.OutputTokens, f.CacheReadTokens, f.CacheWriteTokens = usageTokensOf(term.Usage)
		f.Cost = usageCostOf(term.Usage)
		if f.Cost == nil {
			f.Cost = usageTerminalCostOf(term.TotalCostUSD)
		}
		applySwitch(&f)
		facts = append(facts, f)
	}
	return facts
}

// usageInt reads one JSON number field. A missing field, a null or a
// non-integer number stays unknown — never zero-filled, never rounded.
func usageInt(m map[string]json.RawMessage, key string) *int64 {
	raw, ok := m[key]
	if !ok {
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(raw, &n); err != nil {
		return nil
	}
	v, err := n.Int64()
	if err != nil {
		return nil
	}
	return &v
}

// usageTokensOf projects a provider usage object into the four contract
// token items. Candidate key names follow each provider's own semantics —
// Anthropic-style *_tokens, OpenAI-style prompt/completion tokens (with the
// nested cached-tokens detail) and Pi's short camelCase names — and each
// item keeps its reported value verbatim, including a reported zero. Cache
// read and write stay separate items: they are never folded into input
// here, so an aggregate can explain any口径 difference.
func usageTokensOf(raw json.RawMessage) (in, out, cacheRead, cacheWrite *int64) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil, nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, nil, nil
	}
	in = usageInt(m, "input_tokens")
	if in == nil {
		in = usageInt(m, "prompt_tokens")
	}
	if in == nil {
		in = usageInt(m, "input")
	}
	out = usageInt(m, "output_tokens")
	if out == nil {
		out = usageInt(m, "completion_tokens")
	}
	if out == nil {
		out = usageInt(m, "output")
	}
	cacheRead = usageInt(m, "cache_read_input_tokens")
	if cacheRead == nil {
		cacheRead = usageInt(m, "cached_input_tokens")
	}
	if cacheRead == nil {
		cacheRead = usageInt(m, "cacheRead")
	}
	if cacheRead == nil {
		cacheRead = usageInt(m, "cached_tokens")
	}
	cacheWrite = usageInt(m, "cache_creation_input_tokens")
	if cacheWrite == nil {
		cacheWrite = usageInt(m, "cacheWrite")
	}
	return in, out, cacheRead, cacheWrite
}

// usageCostOf reads a cost object embedded in a usage record (Pi reports
// {"cost":{"total":...}}). The CLI computes it from its own price data, so
// the basis is estimated with the CLI named as the source and the pricing
// version unknown — never presented as a provider bill.
func usageCostOf(raw json.RawMessage) *usage.Cost {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	var cm map[string]json.RawMessage
	if c, ok := m["cost"]; !ok || json.Unmarshal(c, &cm) != nil {
		return nil
	}
	amount := usageFloat(cm, "total")
	if amount == nil {
		return nil
	}
	// The embedded cost object does not name a currency; it stays
	// unreported rather than guessed.
	return &usage.Cost{Amount: amount, Basis: usage.CostEstimated, Source: "cli-usage-cost"}
}

// usageTerminalCostOf reads a terminal session-level total cost (Claude's
// total_cost_usd). It is the CLI's own estimate for the whole launch and
// is only ever attached to a terminal-origin fact, never summed per
// request.
func usageTerminalCostOf(raw json.RawMessage) *usage.Cost {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	// total_cost_usd names its currency in the field itself.
	return &usage.Cost{Amount: &v, Currency: "USD", Basis: usage.CostEstimated, Source: "cli-terminal-total-cost"}
}

// usageFloat reads one JSON number field of m named key; both nil or an
// empty key reads the whole raw value as a number.
func usageFloat(m map[string]json.RawMessage, key string) *float64 {
	if m == nil || key == "" {
		return nil
	}
	raw, ok := m[key]
	if !ok {
		return nil
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	return &v
}
