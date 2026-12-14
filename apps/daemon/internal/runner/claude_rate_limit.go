package runner

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxClaudeRetryWindow bounds provider-supplied retry/reset evidence. A
// longer value is not trusted as timing for a reviewer retry; the typed
// cause still reaches the lifecycle Worker, which applies its own policy.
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
	status    int
	code      string
	notBefore time.Time
}

func (e *claudeModelLimitError) Error() string {
	cause := "Claude model provider rate limit"
	if e.status == 429 {
		cause += " (HTTP 429"
		if e.code != "" {
			cause += ", code " + e.code
		}
		return cause + ")"
	}
	if e.code != "" {
		return cause + " (code " + e.code + ")"
	}
	return cause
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
	Type              json.RawMessage `json:"type"`
	ErrorType         json.RawMessage `json:"error_type"`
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

type claudeLimitEvidence struct {
	statuses []string
	codes    []string
	types    []string
	times    []time.Time
}

// claudeResultModelLimitError recognizes a transient model limit only from a
// native Claude terminal result whose is_error flag is set. The evidence is
// either the provider's structured status/business-code fields or the exact
// anchored rejection envelope. Successful results, assistant text, tool
// output, stderr and unknown exits never reach this parser.
func claudeResultModelLimitError(raw json.RawMessage, now time.Time) *claudeModelLimitError {
	return claudeResultModelLimitErrorWithFailure(raw, "", now)
}

// claudeResultModelLimitErrorWithFailure also accepts the native Claude
// assistant error enum captured from the same turn. It is only consulted
// beside an is_error terminal result, never as sole evidence.
func claudeResultModelLimitErrorWithFailure(raw json.RawMessage, assistantFailure string, now time.Time) *claudeModelLimitError {
	var frame claudeResultEvidence
	if json.Unmarshal(raw, &frame) != nil || frame.Type != "result" || !frame.IsError {
		return nil
	}
	var evidence claudeLimitEvidence
	evidence.addFrame(frame, now)
	if value := strings.ToLower(strings.TrimSpace(assistantFailure)); value != "" {
		evidence.types = append(evidence.types, value)
	}
	// An empty result may carry the native terminal diagnostic in errors.
	if strings.TrimSpace(frame.Result) != "" {
		evidence.addEnvelope(frame.Result)
	}
	for _, entry := range frame.Errors {
		evidence.addEnvelope(entry)
	}
	status, code, ok := evidence.rateLimit()
	if !ok {
		return nil
	}
	return &claudeModelLimitError{status: status, code: code, notBefore: evidence.latestRetry(now)}
}

func (e *claudeLimitEvidence) addFrame(frame claudeResultEvidence, now time.Time) {
	e.addFields(frame.claudeProviderFields, now)
	if len(frame.Error) == 0 {
		return
	}
	var nested claudeProviderFields
	if json.Unmarshal(frame.Error, &nested) == nil {
		e.addFields(nested, now)
		return
	}
	if value, ok := claudeScalar(frame.Error); ok {
		e.types = append(e.types, strings.ToLower(value))
	}
}

func (e *claudeLimitEvidence) addFields(fields claudeProviderFields, now time.Time) {
	for _, raw := range []json.RawMessage{fields.Status, fields.StatusCode} {
		if value, ok := claudeScalar(raw); ok {
			e.statuses = append(e.statuses, value)
		}
	}
	if value, ok := claudeScalar(fields.Code); ok {
		e.codes = append(e.codes, value)
	}
	for _, raw := range []json.RawMessage{fields.Type, fields.ErrorType} {
		if value, ok := claudeScalar(raw); ok {
			e.types = append(e.types, strings.ToLower(value))
		}
	}
	for _, raw := range []json.RawMessage{fields.RetryAfter} {
		if delay, ok := claudeSeconds(raw, time.Second); ok {
			e.times = append(e.times, now.Add(delay))
		}
	}
	for _, raw := range []json.RawMessage{fields.RetryAfterSeconds} {
		if delay, ok := claudeSeconds(raw, time.Second); ok {
			e.times = append(e.times, now.Add(delay))
		}
	}
	for _, raw := range []json.RawMessage{fields.RetryAfterMillis} {
		if delay, ok := claudeSeconds(raw, time.Millisecond); ok {
			e.times = append(e.times, now.Add(delay))
		}
	}
	for _, raw := range []json.RawMessage{fields.RetryAt, fields.ResetsAt, fields.ResetAt, fields.Reset} {
		if at, ok := claudeAbsoluteTime(raw, now); ok {
			e.times = append(e.times, at)
		}
	}
}

func (e *claudeLimitEvidence) addEnvelope(detail string) {
	match := claudeRejectedEnvelope.FindStringSubmatch(strings.TrimSpace(detail))
	if match == nil {
		return
	}
	e.statuses = append(e.statuses, match[1])
	e.codes = append(e.codes, match[2])
}

// rateLimit accepts only evidence that is unambiguously a transient limit.
// A quota/billing code, an authentication/parameter type, or a conflicting
// status makes the result a different terminal failure. A plain 429 with no
// business code remains eligible but carries no timing hint.
func (e *claudeLimitEvidence) rateLimit() (int, string, bool) {
	status, code, positive := 0, "", false
	for _, value := range e.statuses {
		if value != "429" {
			return 0, "", false
		}
		status, positive = 429, true
	}
	for _, value := range e.codes {
		if value != "1302" {
			return 0, "", false
		}
		code, positive = value, true
	}
	for _, value := range e.types {
		switch value {
		case "rate_limit", "rate_limit_error", "rate_limit_exceeded", "too_many_requests", "too_many_requests_error":
			positive = true
		case "", "error":
		case "insufficient_quota", "quota_exceeded", "billing_error", "billing_hard_limit_reached", "billing_not_active",
			"authentication_error", "authentication_failed", "permission_denied", "invalid_request", "invalid_request_error",
			"invalid_parameter", "model_not_found", "context_length_exceeded":
			return 0, "", false
		}
	}
	if !positive {
		return 0, "", false
	}
	return status, code, true
}

// latestRetry chooses the latest usable explicit candidate. A shorter value
// beside a later reset cannot cause a premature retry; malformed, past or
// over-window values are ignored, and no candidate means no hint.
func (e *claudeLimitEvidence) latestRetry(now time.Time) time.Time {
	var latest time.Time
	limit := now.Add(maxClaudeRetryWindow)
	for _, candidate := range e.times {
		if candidate.After(now) && !candidate.After(limit) && candidate.After(latest) {
			latest = candidate
		}
	}
	return latest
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

func claudeSeconds(raw json.RawMessage, unit time.Duration) (time.Duration, bool) {
	value, ok := claudeScalar(raw)
	if !ok {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return 0, false
	}
	if seconds > maxClaudeRetryWindow.Seconds()/unit.Seconds() {
		return 0, false
	}
	delay := time.Duration(seconds * float64(unit))
	if delay <= 0 || delay > maxClaudeRetryWindow {
		return 0, false
	}
	return delay, true
}

func claudeAbsoluteTime(raw json.RawMessage, now time.Time) (time.Time, bool) {
	value, ok := claudeScalar(raw)
	if !ok {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return claudeBoundedTime(parsed, now)
	}
	integer, err := strconv.ParseInt(value, 10, 64)
	if err != nil || integer <= 0 {
		return time.Time{}, false
	}
	var candidate time.Time
	switch {
	case integer >= 1_000_000_000_000:
		candidate = time.UnixMilli(integer)
	case integer >= 1_000_000_000:
		candidate = time.Unix(integer, 0)
	default:
		return time.Time{}, false
	}
	return claudeBoundedTime(candidate, now)
}

func claudeBoundedTime(candidate, now time.Time) (time.Time, bool) {
	if !candidate.After(now) || candidate.After(now.Add(maxClaudeRetryWindow)) {
		return time.Time{}, false
	}
	return candidate, true
}
