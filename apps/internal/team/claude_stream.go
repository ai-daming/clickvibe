package team

import (
	"bytes"
	"encoding/json"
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

// isClaudeCLI reports whether argv launches the Claude Code CLI. It
// shares the single command recognition with every other consumer:
// protocol.CommandName also accepts the Windows .exe/.cmd entry forms and
// is case-insensitive there, while other platforms keep exact matching.
func isClaudeCLI(argv []string) bool {
	return nativeCLIFor(argv) == nativeCLIClaude
}

// claudeStreamArgv enables realtime NDJSON streaming on `claude -p` / `--print`
// invocations unless the caller already specified a different
// `--output-format`. Streaming lets the member watchdog observe progress
// during built-in tool loops (Read, Grep, Glob, Bash, Edit, Write) without
// requiring runner.json edits. A caller that already asked for
// `stream-json` explicitly keeps its argv untouched but still gets the
// extractor attached, so structured failure extraction (#695) covers the
// explicit form too.
func claudeStreamArgv(argv []string) ([]string, bool) {
	if !isClaudeCLI(argv) {
		return argv, false
	}
	printMode, hasFormat, hasVerbose, format := claudeStreamOptions(argv)
	if !printMode {
		return argv, false
	}
	if hasFormat {
		return argv, strings.EqualFold(format, "stream-json")
	}
	out := make([]string, 0, len(argv)+3)
	out = append(out, argv[0], "--output-format", "stream-json")
	if !hasVerbose {
		out = append(out, "--verbose")
	}
	out = append(out, argv[1:]...)
	return out, true
}

// claudeStreamOptions parses the print/output-format/verbose flags before a
// `--` separator. The original argv is never modified.
func claudeStreamOptions(argv []string) (printMode, hasFormat, hasVerbose bool, format string) {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		switch {
		case a == "-p" || a == "--print":
			printMode = true
		case a == "--output-format":
			hasFormat = true
			if i+1 < len(argv) {
				i++
				format = argv[i]
			}
		case strings.HasPrefix(a, "--output-format="):
			hasFormat = true
			format = strings.TrimPrefix(a, "--output-format=")
		case a == "--verbose":
			hasVerbose = true
		}
	}
	return printMode, hasFormat, hasVerbose, format
}

// claudeExplicitFormat reports whether argv already asks for stream-json
// output. Such an invocation keeps its argv untouched and stays one-shot,
// while still attaching the failure observer.
func claudeExplicitFormat(argv []string) bool {
	if !isClaudeCLI(argv) {
		return false
	}
	printMode, hasFormat, _, format := claudeStreamOptions(argv)
	return printMode && hasFormat && strings.EqualFold(format, "stream-json")
}

type claudeStreamEvent struct {
	Type    string `json:"type"`
	Result  string `json:"result"`
	Message *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	} `json:"message"`
}

// claudeStreamExtractor parses `claude -p --output-format stream-json --verbose`
// NDJSON lines on the fly and extracts only the final text output, discarding
// intermediate tool_result payloads so raw JSON never leaks into model logs or
// member history. Explicit structured error events (#695) are recorded as
// failure evidence for the classification path; ordinary output mentioning
// 429 or quota wording is never evidence.
type claudeStreamExtractor struct {
	lineBuf        []byte
	oversizedLine  bool
	sawStreamEvent bool
	hasResult      bool
	resultText     string
	assistantTexts []string
	assistantBytes int
	rawFallback    bytes.Buffer
	failureSeen    bool
	failure        claudeFailureEvidence
	context        *memberContext
	// onLine, when set (#739 duplex), sees every non-empty NDJSON line for
	// lightweight side-channel parsing; it must never block stdout.
	onLine func([]byte)
}

func newClaudeStreamExtractor() *claudeStreamExtractor {
	return &claudeStreamExtractor{}
}

func (e *claudeStreamExtractor) setOnLine(fn func([]byte)) {
	e.onLine = fn
}

// claudeStreamTee keeps the caller's explicit stream-json stdout byte-for-byte
// while observing the same lines for structured failure evidence. It exists so
// handling an explicit --output-format stream-json changes neither the argv nor
// the successful output.
type claudeStreamTee struct {
	raw       bytes.Buffer
	extractor *claudeStreamExtractor
}

func newClaudeStreamTee(ex *claudeStreamExtractor) *claudeStreamTee {
	return &claudeStreamTee{extractor: ex}
}

func (t *claudeStreamTee) Write(p []byte) (int, error) {
	t.raw.Write(p)
	return t.extractor.Write(p)
}

func (t *claudeStreamTee) failureEvidence() (claudeFailureEvidence, bool) {
	return t.extractor.failureEvidence()
}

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
	if e.context != nil {
		e.context.observe(nativeCLIClaude, line, true)
	}
	if e.onLine != nil {
		e.onLine(line)
	}
	if ev, ok := claudeFailureFromLine(line); ok && !e.failureSeen {
		// The first structured error wins, matching the duplex path; later
		// events never overwrite it.
		e.failureSeen = true
		e.failure = ev
	}
	var ev claudeStreamEvent
	if err := json.Unmarshal(line, &ev); err == nil && ev.Type != "" {
		e.sawStreamEvent = true
		switch ev.Type {
		case "result":
			e.hasResult = true
			e.resultText = ev.Result
		case "assistant":
			if ev.Message != nil {
				for _, block := range ev.Message.Content {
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
	// not emit stream-json at all; never panic.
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

// failureEvidence flushes any trailing partial line (a final NDJSON line
// without its newline still counts) and returns the first structured
// failure recorded on stdout, if any.
func (e *claudeStreamExtractor) failureEvidence() (claudeFailureEvidence, bool) {
	e.flushLine()
	if !e.failureSeen {
		return claudeFailureEvidence{}, false
	}
	return e.failure, true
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
