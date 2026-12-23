package server

// Legacy Team usage recovery (#645) ---------------------------------------
//
// Launches archived before the per-request usage pass wrote usage.json
// cite only their normalized evidence.json among the journal summary's
// Files entries. The old evidence is still a real record: it names every
// model request the launch actually made, and each request either carries
// a verifiable usage object or does not. This file projects exactly that
// — a reported request keeps its original usage verbatim and its typed
// projections, a request without usage evidence stays a missing report,
// and nothing is estimated or zero-filled.
//
// The token and cost projections mirror the Team writer's
// (internal/team/usage_facts.go) so a legacy launch and a current launch
// of the same evidence aggregate identically; both decode the same
// provider key names. If a future source adds a key alias, it must land
// in both or the difference must be reconciled.

import (
	"encoding/json"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// legacyEvidenceName is the spool-relative normalized evidence file every
// CLI launch archived before the usage pass existed.
const legacyEvidenceName = "evidence.json"

// legacyEvidence is the subset of the archived evidence.json body the
// recovery reads. Unknown fields are ignored: an older or newer evidence
// shape still yields exactly what it can prove.
type legacyEvidence struct {
	CLI             string          `json:"cli,omitempty"`
	NativeSessionID string          `json:"native_session_id,omitempty"`
	Requests        []legacyRequest `json:"requests,omitempty"`
	Terminal        *legacyTerminal `json:"terminal,omitempty"`
}

type legacyRequest struct {
	Index      int             `json:"index"`
	Timestamp  string          `json:"timestamp,omitempty"`
	RequestID  string          `json:"request_id,omitempty"`
	MessageID  string          `json:"message_id,omitempty"`
	Model      string          `json:"model,omitempty"`
	Provider   string          `json:"provider,omitempty"`
	API        string          `json:"api,omitempty"`
	StopReason string          `json:"stop_reason,omitempty"`
	Usage      json.RawMessage `json:"usage,omitempty"`
	IsError    *bool           `json:"is_error,omitempty"`
	ErrorKind  string          `json:"error_kind,omitempty"`
	Source     string          `json:"source,omitempty"`
	File       string          `json:"file,omitempty"`
}

type legacyTerminal struct {
	Usage        json.RawMessage `json:"usage,omitempty"`
	TotalCostUSD json.RawMessage `json:"total_cost_usd,omitempty"`
	Timestamp    string          `json:"timestamp,omitempty"`
	StopReason   string          `json:"stop_reason,omitempty"`
	Subtype      string          `json:"subtype,omitempty"`
	IsError      *bool           `json:"is_error,omitempty"`
	File         string          `json:"file,omitempty"`
}

// legacyJournalUsage projects one archived legacy evidence body into the
// same per-request facts the usage pass writes. Every observed request
// becomes a fact: with a verifiable usage record it carries the original
// JSON and its projections; without one it stays a missing-report fact
// under its real request identity, never a fabricated zero. A launch that
// observed no request at all but recorded terminal usage contributes the
// terminal-origin fact, as the writer does.
func legacyJournalUsage(body []byte) (p.JournalUsage, error) {
	var ev legacyEvidence
	if err := json.Unmarshal(body, &ev); err != nil {
		return p.JournalUsage{}, err
	}
	var ju p.JournalUsage
	for _, r := range ev.Requests {
		f := usage.Fact{
			CLI:             ev.CLI,
			NativeSessionID: ev.NativeSessionID,
			RequestID:       r.RequestID,
			MessageID:       r.MessageID,
			Index:           r.Index,
			Origin:          legacyOrigin(r.Source),
			File:            r.File,
			RawUsage:        usage.ParseReportedUsage(r.Usage),
			OccurredAt:      r.Timestamp,
			Model:           r.Model,
			Provider:        r.Provider,
			API:             r.API,
			StopReason:      r.StopReason,
			IsError:         r.IsError,
			ErrorKind:       r.ErrorKind,
		}
		f.InputTokens, f.OutputTokens, f.CacheReadTokens, f.CacheWriteTokens = usage.ParseTokens(r.Usage)
		f.Cost = usage.ParseCost(r.Usage)
		ju.Facts = append(ju.Facts, f)
	}
	if len(ev.Requests) == 0 && ev.Terminal != nil {
		term := ev.Terminal
		f := usage.Fact{
			CLI:             ev.CLI,
			NativeSessionID: ev.NativeSessionID,
			Index:           1,
			Origin:          usage.OriginTerminal,
			File:            term.File,
			RawUsage:        usage.ParseReportedUsage(term.Usage),
			OccurredAt:      term.Timestamp,
			StopReason:      term.StopReason,
			IsError:         term.IsError,
			ErrorKind:       term.Subtype,
		}
		if f.StopReason == "" {
			f.StopReason = term.Subtype
		}
		// A failed request is real usage evidence too: it ran, but its
		// usage may never have been reported — the same shape semantics as
		// the Team writer and Intake's claude result rows (#645).
		if (f.IsError == nil || !*f.IsError) && strings.HasPrefix(term.Subtype, "error") {
			isErr := true
			f.IsError = &isErr
		}
		f.InputTokens, f.OutputTokens, f.CacheReadTokens, f.CacheWriteTokens = usage.ParseTokens(term.Usage)
		f.Cost = usage.ParseCost(term.Usage)
		if f.Cost == nil {
			f.Cost = usage.ParseTerminalCost(term.TotalCostUSD)
		}
		ju.Facts = append(ju.Facts, f)
	}
	return ju, nil
}

// legacyOrigin maps the evidence's per-record source label to the
// contract's origin ranking, the same mapping the Team writer applies.
func legacyOrigin(source string) string {
	if source == "stdout" {
		return usage.OriginStream
	}
	return usage.OriginNative
}
