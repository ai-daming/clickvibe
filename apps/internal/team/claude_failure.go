package team

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Shared Claude structured-failure recognition (#695): both the one-shot
// stream extractor (claude_stream.go) and the duplex parser
// (claude_duplex.go) recognise the same explicit CLI error events through
// claudeFailureFromLine. Ordinary results, assistant text and tool_result
// payloads are never evidence and are never scanned for rate-limit keywords.

// claudeFailureSource identifies which structured stdout event produced the
// evidence, for diagnosability only; classification precedence is unchanged
// (explicit stderr refusals such as 401/403/404 still win because the evidence
// joins the same cause text the classifier already reads).
type claudeFailureSource string

const (
	// claudeFailureResult is a result event carrying is_error:true.
	claudeFailureResult claudeFailureSource = "result"
	// claudeFailureErrorEvent is a top-level type:"error" event.
	claudeFailureErrorEvent claudeFailureSource = "error"
)

// claudeFailureEvidence is one structured failure fact reported by the Claude
// CLI on stdout. Text is kept before any display truncation so classification
// still sees codes and reset times at arbitrary offsets; redaction and
// bounding happen once on the diagnostic path.
type claudeFailureEvidence struct {
	Source claudeFailureSource
	Text   string
}

type claudeFailureEvent struct {
	Type    string          `json:"type"`
	IsError bool            `json:"is_error"`
	Errors  json.RawMessage `json:"errors"`
	Result  string          `json:"result"`
	Error   json.RawMessage `json:"error"`
}

func claudeFailureErrors(raw json.RawMessage) string {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) == nil {
		var parts []string
		for _, item := range list {
			var s string
			if json.Unmarshal(item, &s) == nil && strings.TrimSpace(s) != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "; ")
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return s
	}
	return ""
}

func claudeErrorMessage(raw json.RawMessage) string {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil && strings.TrimSpace(obj.Message) != "" {
		return obj.Message
	}
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return s
	}
	return ""
}

// claudeFailureFromLine recognises one explicit structured error event on a
// stdout NDJSON line. Everything else — a successful result, assistant text,
// a tool_result, or a non-JSON line — yields ok=false.
func claudeFailureFromLine(line []byte) (claudeFailureEvidence, bool) {
	var ev claudeFailureEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		return claudeFailureEvidence{}, false
	}
	switch ev.Type {
	case "result":
		if !ev.IsError {
			return claudeFailureEvidence{}, false
		}
		text := claudeFailureErrors(ev.Errors)
		if strings.TrimSpace(ev.Result) != "" {
			if text == "" {
				text = ev.Result
			} else {
				text += "; " + ev.Result
			}
		}
		if strings.TrimSpace(text) == "" {
			text = "result reported failure"
		}
		return claudeFailureEvidence{Source: claudeFailureResult, Text: text}, true
	case "error":
		text := claudeErrorMessage(ev.Error)
		if text == "" {
			return claudeFailureEvidence{}, false
		}
		return claudeFailureEvidence{Source: claudeFailureErrorEvent, Text: text}, true
	}
	return claudeFailureEvidence{}, false
}

// claudeFailureProvider is implemented by the stream extractor and forwarded
// through stdout taps so the command entry can join the structured evidence
// with the process failure without buffering the raw stream.
type claudeFailureProvider interface {
	failureEvidence() (claudeFailureEvidence, bool)
}

func claudeFailureFromWriter(w interface{}) (claudeFailureEvidence, bool) {
	if p, ok := w.(claudeFailureProvider); ok {
		return p.failureEvidence()
	}
	return claudeFailureEvidence{}, false
}

// claudeSecretPattern is the Claude-only extension of exec.go's shared
// secretPattern: structured Claude error text is machine-serialized, so a
// credential keyword may be followed by a quote, a tab or a newline before
// the value, and "api key" may carry a space. Codex/Pi stderr keeps the
// narrower shared pattern; only this path pays for the wider match.
var claudeSecretPattern = regexp.MustCompile(`(?i)\b(bearer|token|password|passwd|secret|api[ _-]?key)\b["':=\s]*[A-Za-z0-9._~+/=-]{4,}`)

// claudeBearerPattern protects a bare "Bearer <value>" before the wider
// keyword pattern runs: without it, an adjacent credential label (e.g.
// "Access token: Bearer x") matches first with "Bearer" consumed as the
// other keyword's value, leaving the real credential in plain text.
var claudeBearerPattern = regexp.MustCompile(`(?i)\bbearer\b["':=\s]*[A-Za-z0-9._~+/=-]{4,}`)

// claudeBearerSentinel holds a protected "Bearer <value>" redaction while
// the wider keyword pattern runs, so the preserved label cannot itself be
// consumed as another keyword's value.
const claudeBearerSentinel = "\x00bearer-redacted\x00"

// claudeRedactSecrets is the Claude-path redaction: the Bearer protection,
// the extended structured-text pattern, and the same configured CV_*/
// CLICKVIBE_* pass the shared redactSecrets runs, so both entry points stay
// one behavior.
func claudeRedactSecrets(s string) string {
	s = claudeBearerPattern.ReplaceAllString(s, claudeBearerSentinel)
	s = claudeSecretPattern.ReplaceAllString(s, "$1 [redacted]")
	s = strings.ReplaceAll(s, claudeBearerSentinel, "Bearer [redacted]")
	return redactConfiguredEnvValues(s)
}

// claudeHideEncodedSegments conservatively hides the ambiguous tail of a
// diagnostic once the text still carries a backslash escape. Untrusted
// encoded content can hide a credential separator and its
// value behind escapes in ways no single decoder round-trip covers, so from
// the first escape on, the label before it stays visible and
// everything after it — the escaped remainder plus any plain value joined to
// it — is hidden outright. Ordinary provider wording, codes and reset times
// live before the credential and stay intact; rather than restoring a
// decoder, the ambiguous tail is dropped.
func claudeHideEncodedSegments(s string) string {
	i := strings.IndexByte(s, '\\')
	if i < 0 {
		return s
	}
	prefix := strings.TrimRight(s[:i], " \t")
	if prefix == "" {
		return "[redacted]"
	}
	return prefix + " [redacted]"
}

func claudeFlatten(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, s)
}

// claudeDisplayText is the single redaction normalisation shared by both
// Claude stdout failure paths, applied before any truncation.
func claudeDisplayText(s string) string {
	s = claudeRedactSecrets(s)
	s = claudeHideEncodedSegments(s)
	s = sanitizeUTF8(claudeFlatten(s))
	return s
}

func claudeBoundBoth(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = sanitizeUTF8(s)
	if len(s) <= max {
		return s
	}
	half := max / 2
	return headCut(s, half) + " …[truncated] " + tailCut(s, half)
}

func claudeBoundTail(s string, max int) string {
	if max < 0 {
		max = 0
	}
	s = sanitizeUTF8(s)
	if len(s) <= max {
		return s
	}
	return "…[truncated]" + tailCut(s, max)
}

// claudeFailureDiagnostic renders the bounded single-line diagnostic for a
// command failure that has structured stdout evidence: the trailing exit
// context plus both ends of the evidence, so a provider cause before a long
// benign suffix remains visible while the total stays bounded. Redaction runs
// before every cut.
func claudeFailureDiagnostic(exitSource string, ev claudeFailureEvidence) string {
	const markerCost = 32
	exitBudget := textBound / 4
	evBudget := textBound - exitBudget - markerCost
	if evBudget < 64 {
		evBudget = 64
	}
	evPart := claudeBoundBoth(claudeDisplayText(ev.Text), evBudget)
	label := "claude stdout " + string(ev.Source) + ": " + evPart
	exitClean := claudeDisplayText(exitSource)
	if exitClean == "" {
		return label
	}
	exitPart := claudeBoundTail(exitClean, exitBudget)
	return exitPart + "; " + label
}
