package team

import (
	"encoding/json"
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

// claudeHideEncodedSegments conservatively hides any whitespace-delimited
// token that still carries a backslash escape. Untrusted encoded content can
// hide a credential separator behind escapes; rather than restoring a
// decoder, hide that token outright. Ordinary provider wording stays visible.
func claudeHideEncodedSegments(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	isSpace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\r'
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		j := i
		for j < len(s) && !isSpace(s[j]) {
			j++
		}
		if j > i {
			seg := s[i:j]
			if strings.ContainsRune(seg, '\\') {
				b.WriteString("[redacted]")
			} else {
				b.WriteString(seg)
			}
		}
		for j < len(s) && isSpace(s[j]) {
			b.WriteByte(s[j])
			j++
		}
		i = j
	}
	return b.String()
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
	s = redactSecrets(s)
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

// classifyClaudeStreamFailure joins a one-shot run's process failure with the
// recorded stdout evidence and classifies the combined raw cause through the
// single existing path.
func classifyClaudeStreamFailure(argv []string, processErr error, ev claudeFailureEvidence) error {
	return classifyCommandFailureWithEvidence(argv, argv, processErr, nil, ev, true)
}
