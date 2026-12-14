package runner

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxClaudeRetryWindow bounds how far ahead a provider reset stays
// representable as an ordinary hint. A later explicit reset is still
// carried as-is so the lifecycle Worker can reject it outside its own
// budget; it must never collapse into an earlier retry.
const maxClaudeRetryWindow = 7 * 24 * time.Hour

// claudeRejectedEnvelope is the native Claude result tail for a provider
// rejection: the HTTP status and the provider business code occupy fixed,
// anchored fields before the opaque diagnostic message. Only the two
// structured fields are read; the message is never inspected or reported.
var claudeRejectedEnvelope = regexp.MustCompile(`^Request rejected \(([0-9]{3})\) · \[([0-9]{1,6})\](?:\[[^\[\]\r\n]{0,512}\])?$`)

// claudeModelLimitError is the trusted, transient Claude model-limit
// terminal cause. It is the only Claude driver error that implements the
// lifecycle Worker's structural reviewer retry interface.
type claudeModelLimitError struct {
	notBefore time.Time
}

func (e *claudeModelLimitError) Error() string {
	return "Claude model provider rate limit (HTTP 429, code 1302)"
}

// ReviewerRetryNotBefore carries only explicit provider timing. A zero time
// means the provider gave no usable hint and the Worker applies its own
// bounded policy; it is never derived from an arbitrary 429.
func (e *claudeModelLimitError) ReviewerRetryNotBefore() time.Time {
	return e.notBefore
}

// claudeProviderFields are the only provider-controlled fields this parser
// trusts. Status and business code must be scalar strings or integers.
type claudeProviderFields struct {
	Status            json.RawMessage `json:"status"`
	StatusCode        json.RawMessage `json:"status_code"`
	Code              json.RawMessage `json:"code"`
	Type              json.RawMessage `json:"error_type"`
	RetryAfter        json.RawMessage `json:"retry_after"`
	RetryAfterSeconds json.RawMessage `json:"retry_after_seconds"`
	RetryAfterMillis  json.RawMessage `json:"retry_after_ms"`
	RetryAt           json.RawMessage `json:"retry_at"`
	ResetsAt          json.RawMessage `json:"resets_at"`
	ResetAt           json.RawMessage `json:"reset_at"`
	Reset             json.RawMessage `json:"reset"`
}

type claudeResultEvidence struct {
	Type    string          `json:"type"`
	IsError bool            `json:"is_error"`
	Result  string          `json:"result"`
	Errors  []string        `json:"errors"`
	Error   json.RawMessage `json:"error"`
	claudeProviderFields
}

// claudeLimitEvidence accumulates one terminal result's provider fields.
// The typed signal requires corroboration: HTTP 429 and business code 1302
// together, either as structured fields or inside the anchored native
// envelope. Enumerated types never contribute positive evidence; they only
// veto contradictions.
type claudeLimitEvidence struct {
	sawStatus    bool
	sawCode      bool
	statusOK     bool // starts true; any observed non-429 status clears it
	codeOK       bool // starts true; any observed non-1302 code clears it
	contradicted bool
	brokenHint   bool
	delays       []time.Duration
	resets       []time.Time
}

func newClaudeLimitEvidence() claudeLimitEvidence {
	return claudeLimitEvidence{statusOK: true, codeOK: true}
}

// claudeResultModelLimitError recognizes a transient model limit only from a
// native Claude terminal result whose is_error flag is set and whose frame
// corroborates 429 and 1302. Successful results, assistant text, tool
// output, stderr and unknown exits never reach this parser. A present but
// unrepresentable timing hint falls back to the existing human path instead
// of any retry.
func claudeResultModelLimitError(raw json.RawMessage, now time.Time) *claudeModelLimitError {
	var frame claudeResultEvidence
	if json.Unmarshal(raw, &frame) != nil || frame.Type != "result" || !frame.IsError {
		return nil
	}
	evidence := newClaudeLimitEvidence()
	evidence.addFrame(frame, now)
	// An empty result may carry the native terminal diagnostic in errors.
	if strings.TrimSpace(frame.Result) != "" {
		evidence.addEnvelope(frame.Result)
	}
	for _, entry := range frame.Errors {
		evidence.addEnvelope(entry)
	}
	if !evidence.sawStatus || !evidence.sawCode || !evidence.statusOK || !evidence.codeOK || evidence.contradicted {
		return nil
	}
	if evidence.brokenHint {
		// Timing was offered but cannot be trusted for any schedule.
		return nil
	}
	return &claudeModelLimitError{notBefore: evidence.latestRetry(now)}
}

func (e *claudeLimitEvidence) addFrame(frame claudeResultEvidence, now time.Time) {
	e.addFields(frame.claudeProviderFields, now)
	if len(frame.Error) == 0 {
		return
	}
	var nested claudeProviderFields
	if json.Unmarshal(frame.Error, &nested) == nil {
		e.addFields(nested, now)
	}
}

func (e *claudeLimitEvidence) addFields(fields claudeProviderFields, now time.Time) {
	for _, raw := range []json.RawMessage{fields.Status, fields.StatusCode} {
		value, ok := claudeScalar(raw)
		if !ok {
			if len(raw) != 0 && string(raw) != "null" {
				e.statusOK = false
			}
			continue
		}
		e.sawStatus = true
		if value != "429" {
			e.statusOK = false
		}
	}
	switch value, ok := claudeScalar(fields.Code); {
	case !ok:
		if len(fields.Code) != 0 && string(fields.Code) != "null" {
			e.codeOK = false
		}
	case value == "1302":
		e.sawCode = true
	default:
		e.sawCode = true
		e.codeOK = false
	}
	switch value, ok := claudeScalar(fields.Type); {
	case ok:
		switch strings.ToLower(value) {
		case "rate_limit", "rate_limit_error", "rate_limit_exceeded", "too_many_requests", "too_many_requests_error":
			// A rate-limit enum alone is ambiguous; it never corroborates.
		default:
			e.contradicted = true
		}
	case len(fields.Type) != 0 && string(fields.Type) != "null":
		e.contradicted = true
	}
	for _, raw := range []json.RawMessage{fields.RetryAfter} {
		e.addDelay(raw, time.Second)
	}
	for _, raw := range []json.RawMessage{fields.RetryAfterSeconds} {
		e.addDelay(raw, time.Second)
	}
	for _, raw := range []json.RawMessage{fields.RetryAfterMillis} {
		e.addDelay(raw, time.Millisecond)
	}
	for _, raw := range []json.RawMessage{fields.RetryAt, fields.ResetsAt, fields.ResetAt, fields.Reset} {
		e.addAbsolute(raw, now)
	}
}

func (e *claudeLimitEvidence) addEnvelope(detail string) {
	match := claudeRejectedEnvelope.FindStringSubmatch(strings.TrimSpace(detail))
	if match == nil {
		return
	}
	e.sawStatus = true
	if match[1] != "429" {
		e.statusOK = false
	}
	e.sawCode = true
	if match[2] != "1302" {
		e.codeOK = false
	}
}

// addDelay records one explicit relative hint. A present but unrepresentable
// value marks the whole result unusable for scheduling (human path), never a
// shorter retry.
func (e *claudeLimitEvidence) addDelay(raw json.RawMessage, unit time.Duration) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	value, ok := claudeScalar(raw)
	if !ok {
		e.brokenHint = true
		return
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		e.brokenHint = true
		return
	}
	delay := time.Duration(seconds * float64(unit))
	if delay <= 0 || seconds > math.MaxInt64/float64(unit) {
		e.brokenHint = true
		return
	}
	e.delays = append(e.delays, delay)
}

func (e *claudeLimitEvidence) addAbsolute(raw json.RawMessage, now time.Time) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	value, ok := claudeScalar(raw)
	if !ok {
		e.brokenHint = true
		return
	}
	var candidate time.Time
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		candidate = parsed
	} else if integer, err := strconv.ParseInt(value, 10, 64); err == nil && integer > 0 {
		switch {
		case integer >= 1_000_000_000_000:
			candidate = time.UnixMilli(integer)
		case integer >= 1_000_000_000:
			candidate = time.Unix(integer, 0)
		default:
			e.brokenHint = true
			return
		}
	} else {
		e.brokenHint = true
		return
	}
	if !candidate.After(now) {
		// An expired reset is exhausted evidence: it leaves no hint rather
		// than deferring the retry.
		return
	}
	e.resets = append(e.resets, candidate)
}

// latestRetry picks the latest explicit candidate. An explicit reset beyond
// maxClaudeRetryWindow is preserved verbatim so the lifecycle Worker can
// reject it against its own budget; it is never shortened.
func (e *claudeLimitEvidence) latestRetry(now time.Time) time.Time {
	var latestReset time.Time
	for _, candidate := range e.resets {
		if candidate.After(latestReset) {
			latestReset = candidate
		}
	}
	if !latestReset.IsZero() {
		// An explicit reset is preserved verbatim, even beyond
		// maxClaudeRetryWindow: the lifecycle Worker rejects it against
		// its own budget instead of this parser shortening it.
		return latestReset
	}
	var latestDelay time.Duration
	for _, delay := range e.delays {
		if delay > latestDelay {
			latestDelay = delay
		}
	}
	if latestDelay == 0 {
		return time.Time{}
	}
	if latestDelay > maxClaudeRetryWindow {
		// A relative hint with no representable schedule is dropped.
		return time.Time{}
	}
	return now.Add(latestDelay)
}

func claudeScalar(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) == nil {
		value = strings.TrimSpace(value)
		return value, value != ""
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		value = number.String()
		return value, value != ""
	}
	return "", false
}
