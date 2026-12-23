package usage

// Provider-usage projections (#645). These decode the usage object a
// provider actually reported into the contract's typed items, keeping
// each reported value verbatim — including an explicit zero — and leaving
// an absent field absent. The Team writer applies the same projection
// when it writes a launch's usage.json; this shared copy is the
// authoritative key-name list, so a new provider alias lands here first.

import (
	"bytes"
	"encoding/json"
)

// ParseReportedUsage keeps the raw usage record verbatim whenever it is
// a JSON object — including the empty "{}" the API-error lines carry, so
// the original report stays drillable. An empty object reports nothing
// verifiable about tokens: Fact.State classifies it as a missing report,
// never a real zero (#645). Only a raw value that is not a usable object
// (unparseable bytes, a non-object literal) is dropped to nil — there is
// no original report in it to keep. Every producer — Team's writer,
// Intake's extraction and the legacy-evidence recovery — applies this
// before storing RawUsage, so the raw report and the classification
// (unknown vs true zero) stay independent.
func ParseReportedUsage(raw json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(raw), &m); err != nil || m == nil {
		return nil
	}
	return raw
}

// ParseTokens projects a provider usage object into the four contract
// token items. Candidate key names follow each provider's own semantics —
// Anthropic-style *_tokens, OpenAI-style prompt/completion tokens (with
// the nested cached-tokens detail) and Pi's short camelCase names. Cache
// read and write stay separate items: they are never folded into input.
func ParseTokens(raw json.RawMessage) (in, out, cacheRead, cacheWrite *int64) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil, nil, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, nil, nil, nil
	}
	in = parseInt(m, "input_tokens")
	if in == nil {
		in = parseInt(m, "prompt_tokens")
	}
	if in == nil {
		in = parseInt(m, "input")
	}
	out = parseInt(m, "output_tokens")
	if out == nil {
		out = parseInt(m, "completion_tokens")
	}
	if out == nil {
		out = parseInt(m, "output")
	}
	cacheRead = parseInt(m, "cache_read_input_tokens")
	if cacheRead == nil {
		cacheRead = parseInt(m, "cached_input_tokens")
	}
	if cacheRead == nil {
		cacheRead = parseInt(m, "cacheRead")
	}
	if cacheRead == nil {
		cacheRead = parseInt(m, "cached_tokens")
	}
	cacheWrite = parseInt(m, "cache_creation_input_tokens")
	if cacheWrite == nil {
		cacheWrite = parseInt(m, "cacheWrite")
	}
	return in, out, cacheRead, cacheWrite
}

// ParseCost reads a cost object embedded in a usage record (Pi reports
// {"cost":{"total":...}}). The CLI computes it from its own price data,
// so the basis is estimated with the CLI named as the source and the
// pricing version unknown — never presented as a provider bill.
func ParseCost(raw json.RawMessage) *Cost {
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
	amount := parseFloat(cm, "total")
	if amount == nil {
		return nil
	}
	// The embedded cost object does not name a currency; it stays
	// unreported rather than guessed.
	return &Cost{Amount: amount, Basis: CostEstimated, Source: "cli-usage-cost"}
}

// ParseTerminalCost reads a terminal session-level total cost (Claude's
// total_cost_usd). It is the CLI's own estimate for the whole launch and
// is only ever attached to a terminal-origin fact, never summed per
// request.
func ParseTerminalCost(raw json.RawMessage) *Cost {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var v float64
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil
	}
	// total_cost_usd names its currency in the field itself.
	return &Cost{Amount: &v, Currency: "USD", Basis: CostEstimated, Source: "cli-terminal-total-cost"}
}

// parseInt reads one JSON number field of m named key. A missing field, a
// null or a non-integer number stays unknown — never zero-filled, never
// rounded.
func parseInt(m map[string]json.RawMessage, key string) *int64 {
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

// parseFloat reads one JSON number field of m named key; a nil map or an
// empty key reads the whole raw value as a number.
func parseFloat(m map[string]json.RawMessage, key string) *float64 {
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
