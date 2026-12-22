package team

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
)

const (
	// maxClaudeStreamLine caps a single NDJSON line buffered while parsing
	// claude stream-json output so a giant tool_result cannot exhaust memory.
	maxClaudeStreamLine = 4 << 20
	// maxClaudeTextFallback bounds accumulated assistant text if the stream
	// ends before a final result event.
	maxClaudeTextFallback = 1 << 20
	// maxClaudeRawFallback bounds non-JSON fallback output if a wrapper named
	// claude ignores --output-format stream-json and prints plain text.
	maxClaudeRawFallback = 64 << 10
)

// claudeStreamArgv enables realtime NDJSON streaming on `claude -p` / `--print`
// invocations unless the caller already specified `--output-format`. Streaming
// lets the member watchdog observe progress during built-in tool loops (Read,
// Grep, Glob, Bash, Edit, Write) without requiring runner.json edits.
func claudeStreamArgv(argv []string) ([]string, bool) {
	if len(argv) == 0 || filepath.Base(argv[0]) != "claude" {
		return argv, false
	}
	var printMode, hasOutputFormat, hasVerbose bool
	for _, a := range argv[1:] {
		if a == "--" {
			break
		}
		switch {
		case a == "-p" || a == "--print":
			printMode = true
		case a == "--output-format" || strings.HasPrefix(a, "--output-format="):
			hasOutputFormat = true
		case a == "--verbose":
			hasVerbose = true
		}
	}
	if !printMode || hasOutputFormat {
		return argv, false
	}
	out := make([]string, 0, len(argv)+3)
	out = append(out, argv[0], "--output-format", "stream-json")
	if !hasVerbose {
		out = append(out, "--verbose")
	}
	out = append(out, argv[1:]...)
	return out, true
}

type claudeStreamEvent struct {
	Type    string          `json:"type"`
	IsError bool            `json:"is_error"`
	Result  string          `json:"result"`
	Error   json.RawMessage `json:"error"`
	Message json.RawMessage `json:"message"`
}

type claudeAssistantMessage struct {
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// claudeStreamExtractor parses `claude -p --output-format stream-json --verbose`
// NDJSON lines on the fly and extracts only the final text output, discarding
// intermediate tool_result payloads so raw JSON never leaks into model logs or
// member history.
type claudeStreamExtractor struct {
	lineBuf        []byte
	oversizedLine  bool
	sawStreamEvent bool
	hasResult      bool
	resultText     string
	assistantTexts []string
	assistantBytes int
	rawFallback    bytes.Buffer
	// failure keeps only the CLI's own structured error text (a result with
	// is_error:true or a top-level error event), bounded to the same tail
	// window as command diagnostics. Ordinary assistant prose and tool_result
	// payloads are never placed here.
	failure boundedTail
	// failureHead keeps the FIRST textBound bytes of the same redacted error
	// evidence: the tail window alone would drop a provider marker (429,
	// reset wording, permanent refusal) that sits before a long benign
	// suffix, so classification loses the very fact it must classify.
	// Keeping an equal-sized head bound keeps memory bounded while the
	// combined evidence stays complete enough for classification.
	failureHead []byte
}

func newClaudeStreamExtractor() *claudeStreamExtractor {
	return &claudeStreamExtractor{failure: boundedTail{max: textBound}}
}

// maxFailureEvidence bounds one side (head or tail) of the retained
// classification evidence, so the combined failure text stays bounded.
const maxFailureEvidence = textBound

func (e *claudeStreamExtractor) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if nl < 0 {
			e.appendLineChunk(p)
			break
		}
		e.appendLineChunk(p[:nl])
		e.flushLine()
		p = p[nl+1:]
	}
	return total, nil
}

func (e *claudeStreamExtractor) appendLineChunk(chunk []byte) {
	if e.oversizedLine {
		return
	}
	if len(e.lineBuf)+len(chunk) > maxClaudeStreamLine {
		e.lineBuf = e.lineBuf[:0]
		e.oversizedLine = true
		return
	}
	e.lineBuf = append(e.lineBuf, chunk...)
}

func (e *claudeStreamExtractor) flushLine() {
	if e.oversizedLine {
		e.oversizedLine = false
		e.lineBuf = e.lineBuf[:0]
		return
	}
	line := bytes.TrimSpace(e.lineBuf)
	e.lineBuf = e.lineBuf[:0]
	if len(line) == 0 {
		return
	}
	var ev claudeStreamEvent
	if err := json.Unmarshal(line, &ev); err == nil && ev.Type != "" {
		e.sawStreamEvent = true
		switch ev.Type {
		case "result":
			e.hasResult = true
			e.resultText = ev.Result
			if ev.IsError {
				e.recordFailure(claudeStructuredErrorText(ev))
			}
		case "error":
			e.recordFailure(claudeStructuredErrorText(ev))
		case "assistant":
			var msg claudeAssistantMessage
			if len(ev.Message) > 0 && json.Unmarshal(ev.Message, &msg) == nil {
				for _, block := range msg.Content {
					if block.Type != "text" || strings.TrimSpace(block.Text) == "" {
						continue
					}
					if e.assistantBytes+len(block.Text) > maxClaudeTextFallback {
						continue
					}
					e.assistantTexts = append(e.assistantTexts, block.Text)
					e.assistantBytes += len(block.Text)
				}
			}
		}
		return
	}
	// Non-JSON or malformed line: retain a bounded fallback in case the CLI did
	// not emit stream-json at all; never panic. The buffer stays RAW: it feeds
	// Text() (normal model output for a plain wrapper), which must not have
	// its content rewritten; failure classification never reads it.
	if e.rawFallback.Len() < maxClaudeRawFallback {
		if e.rawFallback.Len() > 0 {
			e.rawFallback.WriteByte('\n')
		}
		rem := maxClaudeRawFallback - e.rawFallback.Len()
		if len(line) > rem {
			e.rawFallback.Write(line[:rem])
		} else {
			e.rawFallback.Write(line)
		}
	}
}

// Text flushes any trailing partial line and returns the extracted final text.
func (e *claudeStreamExtractor) Text() string {
	e.flushLine()
	if e.hasResult {
		if e.resultText != "" {
			return e.resultText
		}
		if len(e.assistantTexts) > 0 {
			return strings.Join(e.assistantTexts, "\n")
		}
		return ""
	}
	if len(e.assistantTexts) > 0 {
		return strings.Join(e.assistantTexts, "\n")
	}
	if e.sawStreamEvent {
		return ""
	}
	// Non-JSON fallback text comes straight from an external process: it
	// must be valid UTF-8 before it reaches a prompt or a member history.
	return sanitizeUTF8(e.rawFallback.String())
}

// claudeStructuredErrorText renders only the CLI's structured error fields:
// the result text of an is_error result event, or the error/message/result
// fields of a top-level error event. A normal result or assistant/tool_result
// event never reaches this function.
func claudeStructuredErrorText(ev claudeStreamEvent) string {
	var parts []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	if ev.Type == "result" {
		add(ev.Result)
		add(claudeRawJSONText(ev.Error))
		add(claudeRawJSONText(ev.Message))
	} else {
		add(claudeRawJSONText(ev.Error))
		add(claudeRawJSONText(ev.Message))
		add(ev.Result)
	}
	return strings.Join(parts, " ")
}

var errClaudeJSONShape = errors.New("claude structured error: invalid JSON shape")

// claudeUnresolvedEncoding replaces ambiguous encoded fragments in structured
// error text. Fail-closed: such fragments may hide the separator of an encoded
// credential (backslash-escaped quotes around \"api_key\":\"…\") or have
// swallowed a later valid encoded token with their quote pairing, so their raw
// bytes are never shown to the user or fed to the classifier.
const claudeUnresolvedEncoding = "[unresolved-encoded-text]"

// claudeDecodeJSONStrings decodes JSON string fragments embedded in structured
// error text until a fixpoint. One pass removes one serialization layer, and
// every changing pass strictly reduces the number of backslash escapes inside
// quoted fragments, so arbitrarily deep nesting (not only a fixed number of
// passes) is normalized before the shared redactor runs.
//
// Tokens without any backslash are kept verbatim, quotes included: they are
// not serialized JSON strings, so rewriting them would corrupt provider
// evidence and ordinary prose quoting. Quoted fragments that carry escapes but
// do not parse as JSON strings, and quoted regions whose closing quote never
// arrives, are ambiguous and fail closed: everything from the ambiguity to the
// END of the text is replaced by claudeUnresolvedEncoding. The ambiguity's
// broken quote pairing can end a token early at a raw quote (dropping a
// credential label) and leave its value as plain bytes in the remainder, or
// swallow a later encoded token's separator — so the whole remainder is
// potentially credential-bearing and is never displayed. The prefix before the
// ambiguity holds only plain bytes and fully decoded tokens, so it is safe and
// keeps the provider evidence (429/1308, reset time). Fully decodable text —
// the ordinary 429/1308 provider error — is preserved whole, so classification
// and reset-time extraction keep the same evidence as before.
func claudeDecodeJSONStrings(s string) string {
	for {
		if !strings.Contains(s, "\\") {
			return s
		}
		decoded, changed := claudeDecodeJSONStringsOnce(s)
		if !changed {
			return s
		}
		s = decoded
	}
}

func claudeDecodeJSONStringsOnce(s string) (string, bool) {
	var b strings.Builder
	b.Grow(len(s))
	changed := false
	for i := 0; i < len(s); {
		if s[i] != '"' {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i + 1
		closed := false
		for j < len(s) {
			if s[j] == '\\' {
				j += 2
				continue
			}
			if s[j] == '"' {
				closed = true
				break
			}
			j++
		}
		if !closed {
			// The quoted region runs to the end of the text. With escapes it
			// is an unresolved encoding that may hide a credential separator
			// (and its open quote may have swallowed a later encoded token):
			// fail closed on everything from the opening quote onward. Plain
			// prose quoting without escapes passes through verbatim.
			if strings.Contains(s[i:], "\\") {
				b.WriteString(claudeUnresolvedEncoding)
				changed = true
				break
			}
			b.WriteString(s[i:])
			break
		}
		token := s[i : j+1]
		if !strings.Contains(token, "\\") {
			// No escapes: not a serialized JSON string. Keep the token,
			// quotes included, so provider evidence is not rewritten even when
			// another fragment in the same text decodes.
			b.WriteString(token)
			i = j + 1
			continue
		}
		var out string
		if err := json.Unmarshal([]byte(token), &out); err != nil {
			// Escaped but malformed: ambiguous. An invalid escape (e.g. \q) or
			// a raw quote can end the token before a credential label, leaving
			// the value as untrusted plain bytes in the remainder; the broken
			// pairing may equally have swallowed a later encoded token's
			// separator. Fail closed on everything from here to the end of the
			// text — the safe prefix already carries the provider evidence.
			b.WriteString(claudeUnresolvedEncoding)
			return b.String(), true
		}
		// The decoded text replaces the QUOTED token, so it is written back
		// delimited on both sides. Writing it bare would fuse it with adjacent
		// word characters outside the quotes (e.g. `my"tok\u0065n"=secret`
		// becoming `mytoken=secret`), and a fused boundary that lands on a
		// credential keyword destroys the \b word boundary the shared
		// redaction pattern matches on — redaction would degrade below the
		// original (quoted) representation and the credential would leak.
		// Spaces are safe delimiters: they cannot corrupt quote pairing across
		// fixpoint passes, they never add backslash escapes (so the pass loop
		// still strictly decreases escapes and terminates), and the later
		// one-line flattening maps them back to single spaces for display.
		b.WriteString(" " + out + " ")
		changed = true
		i = j + 1
	}
	return b.String(), changed
}

// claudeRawJSONText turns an arbitrary structured JSON field into decoded
// displayable text without retaining an unbounded raw stream line. Every JSON
// string — including nested object fields and array elements — is decoded, so
// escaped whitespace (e.g. \t, \n, \u0009) reaches the shared sanitizer as
// real whitespace before any bounded capture or diagnostic cut; compacting the
// raw JSON would preserve those escapes and hide credentials from redaction.
func claudeRawJSONText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var b strings.Builder
	if err := claudeWriteDecodedJSON(dec, &b); err == nil {
		return b.String()
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) == nil {
		return buf.String()
	}
	return string(raw)
}

// claudeWriteDecodedJSON reconstructs one JSON value as display text with all
// string contents decoded. Object keys stay quoted and structural punctuation
// compact so provider classification patterns (for example `"code":"1308"`)
// and reset-time extraction still see the same fields.
func claudeWriteDecodedJSON(dec *json.Decoder, b *strings.Builder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch v := tok.(type) {
	case json.Delim:
		switch v {
		case '{':
			b.WriteByte('{')
			first := true
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyTok.(string)
				if !ok {
					return errClaudeJSONShape
				}
				if !first {
					b.WriteByte(',')
				}
				first = false
				b.WriteByte('"')
				b.WriteString(key)
				b.WriteString(`":`)
				if err := claudeWriteDecodedJSON(dec, b); err != nil {
					return err
				}
			}
			end, err := dec.Token()
			if err != nil {
				return err
			}
			if end != json.Delim('}') {
				return errClaudeJSONShape
			}
			b.WriteByte('}')
		case '[':
			b.WriteByte('[')
			first := true
			for dec.More() {
				if !first {
					b.WriteByte(',')
				}
				first = false
				if err := claudeWriteDecodedJSON(dec, b); err != nil {
					return err
				}
			}
			end, err := dec.Token()
			if err != nil {
				return err
			}
			if end != json.Delim(']') {
				return errClaudeJSONShape
			}
			b.WriteByte(']')
		default:
			return errClaudeJSONShape
		}
	case string:
		b.WriteString(v)
	case json.Number:
		b.WriteString(v.String())
	case bool:
		if v {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case nil:
		b.WriteString("null")
	default:
		return errClaudeJSONShape
	}
	return nil
}

func (e *claudeStreamExtractor) recordFailure(text string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	// Normalize first: upstream bodies often embed a JSON object that was
	// itself serialized once (or more) as a JSON string, so even after the
	// stream line is decoded the text still carries backslash-escaped quotes
	// (\"api_key\":\"…\"). Decoding those string fragments lets the shared
	// redactor see the real separator between a credential keyword and its
	// value — no escape-specific redaction pattern is needed. Decoding only
	// shrinks the text and is pass-bounded, so it cannot grow unbounded.
	text = claudeDecodeJSONStrings(text)
	// Redact BEFORE appending: the bounded tail drops its head once full, and
	// a credential straddling that drop point would lose the keyword the
	// redactor matches on, leaking the kept suffix of the value. Each call
	// carries one complete structured error text, so its credentials are
	// whole here and redaction sees every keyword.
	text = redactSecrets(text)
	if len(e.failure.buf) > 0 && len(e.failureHead) > 0 {
		_, _ = e.failure.Write([]byte{'\n'})
		// A separator counts against the head's remaining capacity: once the
		// head is full (or one byte short), appending more newlines would
		// grow it unbounded across many structured events.
		if len(e.failureHead)+1 < maxFailureEvidence {
			e.failureHead = append(e.failureHead, '\n')
		}
	}
	_, _ = e.failure.Write([]byte(text))
	// The redacted text is whole here, so appending a bounded head copy can
	// never split a credential across either buffer's cut point.
	if room := maxFailureEvidence - len(e.failureHead); room > 0 {
		if len(text) > room {
			text = text[:room]
		}
		e.failureHead = append(e.failureHead, text...)
	}
}

// FailureText returns the CLI's own structured failure cause as bounded
// classification evidence: the redacted head and tail of every structured
// error event. It is deliberately NOT flattened or tail-truncated here — the
// caller classifies on the full evidence and applies its own one-line display
// truncation — so a provider marker sitting before a long benign suffix
// still reaches protocol.ClassifyModelFailure. Ordinary assistant text,
// tool_result contents and non-JSON plain output are never returned; a
// plain-text wrapper's stdout belongs to Text() (normal model output), not
// to failure classification.
func (e *claudeStreamExtractor) FailureText() string {
	e.flushLine()
	head := strings.TrimSpace(sanitizeUTF8(string(e.failureHead)))
	tail := strings.TrimSpace(string(e.failure.bytes()))
	switch {
	case head == "":
		return tail
	case tail == "" || tail == head:
		return head
	default:
		return head + "\n" + tail
	}
}
