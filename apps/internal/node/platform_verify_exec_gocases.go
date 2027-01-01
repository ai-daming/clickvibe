package node

// Required Go test-case evidence on the platform-verify command entry
// (#1190). A request that names required Go cases for a bare `go test`
// command runs that command with `-json` streaming on stdout and derives one
// bounded fact per required case from the real test2json events. The
// command's own execution outcome and exit code stay exactly what they were
// — a zero exit stays a passed command even when a required case failed —
// and the Server derives the effective acceptance from the case facts.
//
// Parsing stays bounded: raw event lines are never persisted, only the
// worst observed terminal outcome per tracked test name and the per-package
// terminal state, under hard caps on tracked names and parsed bytes.

import (
	"encoding/json"
	"fmt"
	"strings"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// goCaseParseByteCap bounds the stdout bytes the collector parses. A
	// pathological stream is still drained (so the command ends normally)
	// but stops being interpreted; required cases without observed facts
	// then report the bounded incomplete-evidence cause, never a pass.
	goCaseParseByteCap = 16 << 20

	// goCaseMaxTracked bounds the distinct test names tracked. Required
	// cases stay tracked regardless; beyond the cap new irrelevant names
	// are dropped and the zero-match wording can no longer be proven, so
	// missing facts fall back to the incomplete-evidence cause.
	goCaseMaxTracked = 4096
)

// Worst-outcome ordering for repeated events on one test name: failures
// dominate, a skip never reads as a pass.
const (
	goCaseWorstPassed = iota
	goCaseWorstSkipped
	goCaseWorstFailed
)

// goCaseKey identifies one test name inside one package exactly.
type goCaseKey struct{ pkg, test string }

// verifyGoCaseCollector consumes the stdout stream of one `go test -json`
// command and, at the end of the stream, renders one bounded fact per
// required case. It never stores raw event text.
type verifyGoCaseCollector struct {
	required []p.PlatformVerifyGoCase

	worst   map[goCaseKey]int    // worst observed terminal outcome per test
	skipped map[goCaseKey]string // tests whose terminal event was a skip
	pkgDone map[string]int       // worst package-level terminal outcome per package

	tracked int
	corrupt int
	parsed  int
	overCap bool

	lineTail []byte
}

// newVerifyGoCaseCollector returns a collector for a command that names
// required Go cases and is itself a bare `go test` invocation; nil
// otherwise. A wrapper command or a non-go argv never gets flag injection
// or case facts: the protocol then reports every required case as
// incomplete evidence, never as passed.
func newVerifyGoCaseCollector(cmd p.PlatformVerifyCommand) *verifyGoCaseCollector {
	if len(cmd.Required) == 0 || !isGoTestArgv(cmd.Argv) {
		return nil
	}
	return &verifyGoCaseCollector{
		required: append([]p.PlatformVerifyGoCase(nil), cmd.Required...),
		worst:    make(map[goCaseKey]int),
		skipped:  make(map[goCaseKey]string),
		pkgDone:  make(map[string]int),
	}
}

// isGoTestArgv reports whether argv is a bare `go test` invocation: argv[0]
// names the go tool and argv[1] is the test subcommand.
func isGoTestArgv(argv []string) bool {
	if len(argv) < 2 {
		return false
	}
	name := argv[0]
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	return name == "go" && argv[1] == "test"
}

// applyJSON rewrites one already prepared launch argv so the same test run
// streams test2json events on stdout: `-json` and `-count=1` go right after
// the `test` subcommand, before any package pattern, so they stay go-test
// flags. `-count=1` disables the Go test result cache so every reported
// fact is an actual run. An argv that already streams JSON or already pins
// a count keeps its own flags.
func (c *verifyGoCaseCollector) applyJSON(argv []string) []string {
	if !isGoTestArgv(argv) {
		return argv
	}
	hasJSON, hasCount := false, false
	for _, a := range argv[2:] {
		if !strings.HasPrefix(a, "-") {
			break // package patterns (and test-binary flags) begin
		}
		if a == "-json" || a == "--json" {
			hasJSON = true
		}
		if strings.HasPrefix(a, "-count=") || strings.HasPrefix(a, "--count=") {
			hasCount = a != "-count=0" && a != "--count=0"
		}
		if a == "-count" || a == "--count" {
			// A following value keeps whatever it says; the conservative
			// reading is that a count is already pinned.
			hasCount = true
		}
	}
	out := make([]string, 0, len(argv)+2)
	out = append(out, argv[0], argv[1])
	if !hasJSON {
		out = append(out, "-json")
	}
	if !hasCount {
		out = append(out, "-count=1")
	}
	return append(out, argv[2:]...)
}

type goTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

// Write parses one stdout chunk line by line. Unparseable lines are counted
// and dropped: the stream keeps flowing and the facts that did parse stay
// proven. The collector is handed to exec.Stdout and written sequentially by
// the exec copy goroutine while Run blocks, so no extra locking is needed.
func (c *verifyGoCaseCollector) Write(data []byte) (int, error) {
	if c.overCap {
		return len(data), nil
	}
	n := len(data)
	buf := append(c.lineTail, data...)
	for len(buf) > 0 {
		idx := -1
		for i, b := range buf {
			if b == '\n' {
				idx = i
				break
			}
		}
		if idx < 0 {
			// An unterminated tail counts against the cap but nothing
			// parses without a line end.
			c.parsed += len(buf)
			break
		}
		line := buf[:idx]
		buf = buf[idx+1:]
		c.parsed += len(line) + 1
		c.consumeLine(line)
		if c.parsed > goCaseParseByteCap {
			c.overCap = true
			break
		}
	}
	if c.overCap {
		c.lineTail = nil
	} else {
		c.lineTail = append(c.lineTail[:0], buf...)
	}
	return n, nil
}

// consumeLine interprets one complete test2json line. Blank lines are
// ignored; a line that is not a JSON object or carries no action counts as
// corrupt.
func (c *verifyGoCaseCollector) consumeLine(line []byte) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return
	}
	var ev goTestEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || ev.Action == "" {
		c.corrupt++
		return
	}
	if ev.Package == "" {
		return
	}
	switch ev.Action {
	case "pass", "fail", "skip":
		if ev.Test == "" {
			c.notePkg(ev.Package, ev.Action)
			return
		}
		c.noteTest(goCaseKey{ev.Package, ev.Test}, ev.Action)
	}
}

func (c *verifyGoCaseCollector) notePkg(pkg, action string) {
	c.pkgDone[pkg] = max(c.pkgDone[pkg], goCaseWorstFromAction(action))
}

func (c *verifyGoCaseCollector) noteTest(k goCaseKey, action string) {
	if _, tracked := c.worst[k]; !tracked {
		if c.tracked >= goCaseMaxTracked && !c.isRequiredCase(k) {
			return // bounded bookkeeping: irrelevant overflow is dropped
		}
		c.tracked++
	}
	c.worst[k] = max(c.worst[k], goCaseWorstFromAction(action))
	if action == "skip" {
		c.skipped[k] = action
	}
}

func (c *verifyGoCaseCollector) isRequiredCase(k goCaseKey) bool {
	for _, want := range c.required {
		if want.Package == k.pkg && want.Test == k.test {
			return true
		}
	}
	return false
}

func goCaseWorstFromAction(action string) int {
	switch action {
	case "fail":
		return goCaseWorstFailed
	case "skip":
		return goCaseWorstSkipped
	default:
		return goCaseWorstPassed
	}
}

// skippedAncestor returns the longest ancestor of a test name whose terminal
// event was a skip, if any. A skipped parent never runs its children, so an
// unobserved child under a skipped ancestor keeps that proven reason instead
// of a bare absence.
func (c *verifyGoCaseCollector) skippedAncestor(pkg, test string) (string, bool) {
	segs := strings.Split(test, "/")
	for i := len(segs) - 1; i >= 1; i-- {
		ancestor := strings.Join(segs[:i], "/")
		if _, ok := c.skipped[goCaseKey{pkg, ancestor}]; ok {
			return ancestor, true
		}
	}
	return "", false
}

// finalize renders one bounded fact per required case once the command
// ended. Proven results are kept as observed with failure dominance over
// repeated events; every case without a proven terminal event is untested
// with its preserved reason — a skip, a skipped ancestor, a zero match in a
// completed package, or the bounded incomplete-evidence cause from the
// protocol when the stream simply ended before the case.
func (c *verifyGoCaseCollector) finalize() []p.PlatformVerifyGoCaseResult {
	if c == nil {
		return nil
	}
	facts := make([]p.PlatformVerifyGoCaseResult, 0, len(c.required))
	for _, want := range c.required {
		k := goCaseKey{want.Package, want.Test}
		fact := p.PlatformVerifyGoCaseResult{Package: want.Package, Test: want.Test}
		worst, observed := c.worst[k]
		switch {
		case observed && worst == goCaseWorstFailed:
			fact.Outcome = p.PlatformVerifyFailed
			fact.Cause = "the case reported failure in the evidence stream"
		case observed && worst == goCaseWorstSkipped:
			fact.Outcome = p.PlatformVerifyUntested
			fact.Cause = "the case skipped itself in the evidence stream"
		case observed:
			fact.Outcome = p.PlatformVerifyPassed
		default:
			fact.Outcome = p.PlatformVerifyUntested
			fact.Cause = c.missingCause(k)
		}
		facts = append(facts, fact)
	}
	return facts
}

// missingCause preserves the strongest known reason one required case has no
// observed result. Every produced cause keeps the case from ever reading as
// a pass.
func (c *verifyGoCaseCollector) missingCause(k goCaseKey) string {
	if ancestor, ok := c.skippedAncestor(k.pkg, k.test); ok {
		return fmt.Sprintf("the case never ran: ancestor test skipped: %s", ancestor)
	}
	if _, ran := c.pkgDone[k.pkg]; ran {
		return fmt.Sprintf("zero match: no test with this full name ran in package %s", k.pkg)
	}
	if c.overCap {
		return p.PlatformVerifyCaseEvidenceIncomplete + "the evidence stream exceeded the parse bound"
	}
	if c.tracked >= goCaseMaxTracked {
		return p.PlatformVerifyCaseEvidenceIncomplete + "the evidence stream exceeded the tracked-test bound"
	}
	return p.PlatformVerifyCaseEvidenceIncomplete + "the evidence stream ended before the case result"
}
