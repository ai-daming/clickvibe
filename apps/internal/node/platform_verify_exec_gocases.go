package node

// Required Go test-case evidence on the platform-verify command entry
// (#1190). A request that names required Go cases for a bare `go test`
// command runs that command with `-json` streaming on stdout and derives one
// bounded fact per required case from the real test2json events. The
// command's own execution outcome and exit code stay exactly what they were
// — a zero exit stays a passed command even when a required case failed —
// and the Server derives the effective acceptance from the case facts plus
// the per-command incomplete-evidence note.
//
// A case fact reads as passed only when the evidence is complete for that
// exact case: a run event and a terminal pass event for the full test name
// inside its package, that package's own terminal event, and a stream
// without corruption, a dangling fragment or an exceeded bound. Anything
// less keeps the proven pieces (a failure stays failed, a skip stays its
// reason) and reports untested with the strongest known reason — an
// apparent all-pass over an incomplete stream never reads as passed, and
// the command result carries the bounded incomplete-evidence note so the
// acceptance stays at best untested.
//
// Parsing stays bounded: raw event lines are never persisted, only the
// worst observed terminal outcome per tracked test name and the per-package
// terminal state, under a hard cap on parsed bytes. Only required cases,
// their ancestor names (for skip attribution) and packages are tracked.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// goCaseParseByteCap bounds the stdout bytes the collector parses. A
	// pathological stream is still drained (so the command ends normally)
	// but stops being interpreted; required cases without accepted facts
	// then report the bounded incomplete-evidence cause, never a pass.
	goCaseParseByteCap = 16 << 20

	// goCaseMaxDiagLines and goCaseMaxDiagLineRunes bound the stdout build
	// and test-failure diagnostics the collector keeps for the command
	// cause and the incomplete-evidence note. Each line is redacted and
	// collapsed by the shared diagnostic renderer first.
	goCaseMaxDiagLines      = 6
	goCaseMaxDiagLineRunes  = 160
	goCaseMaxDiagTotalRunes = 600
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
	required    []p.PlatformVerifyGoCase
	requiredSet map[goCaseKey]bool
	ancestors   map[string]map[string]bool // pkg -> ancestor names worth tracking

	worst   map[goCaseKey]int    // worst observed terminal outcome per tracked test
	ran     map[goCaseKey]bool   // tests with an observed run event
	skipped map[goCaseKey]string // tracked tests whose terminal event was a skip
	pkgDone map[string]int       // worst package-level terminal outcome per package

	corrupt int
	parsed  int
	overCap bool

	diag     []string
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
	c := &verifyGoCaseCollector{
		required:    append([]p.PlatformVerifyGoCase(nil), cmd.Required...),
		requiredSet: make(map[goCaseKey]bool, len(cmd.Required)),
		ancestors:   make(map[string]map[string]bool),
		worst:       make(map[goCaseKey]int),
		ran:         make(map[goCaseKey]bool),
		skipped:     make(map[goCaseKey]string),
		pkgDone:     make(map[string]int),
	}
	for _, want := range cmd.Required {
		key := goCaseKey{want.Package, want.Test}
		c.requiredSet[key] = true
		segments := strings.Split(want.Test, "/")
		for i := 1; i < len(segments); i++ {
			ancestor := strings.Join(segments[:i], "/")
			if c.ancestors[want.Package] == nil {
				c.ancestors[want.Package] = make(map[string]bool)
			}
			c.ancestors[want.Package][ancestor] = true
		}
	}
	return c
}

// isGoTestArgv reports whether argv is a bare `go test` invocation: argv[0]
// names the go tool and argv[1] is the test subcommand.
func isGoTestArgv(argv []string) bool {
	return goTestSubcommandIndex(argv) >= 0
}

// goTestSubcommandIndex returns the argv index of the test subcommand in a
// bare go invocation: argv[0] names the go tool and the subcommand follows
// the conventional global `-C dir` change-directory prefix (either as two
// tokens or as `-C=dir`), which the Go CLI accepts before any subcommand.
// It returns -1 for anything else, including unknown global flags, so a
// wrapper or another subcommand never reaches the collector.
func goTestSubcommandIndex(argv []string) int {
	if len(argv) < 2 {
		return -1
	}
	name := argv[0]
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	if name != "go" {
		return -1
	}
	i := 1
	for i < len(argv) {
		a := argv[i]
		if a == "-C" || a == "--C" {
			// The directory value sits in the next token; a trailing -C
			// without one leaves the range and fails below.
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-C=") || strings.HasPrefix(a, "--C=") {
			i++
			continue
		}
		break
	}
	if i < len(argv) && argv[i] == "test" {
		return i
	}
	return -1
}

// applyJSON rewrites one already prepared launch argv so the same test run
// streams test2json events on stdout: `-json` and `-count=1` go right after
// the `test` subcommand (which may sit behind a global `-C dir` prefix),
// before any package pattern, so they stay go-test flags. `-count=1` disables the Go test result cache so every reported
// fact is an actual run. An argv that already streams JSON or already pins
// a count — before or after the package patterns, wherever the Go CLI
// accepts its own test flags — keeps its own flags and gets only the
// missing one injected. A `-count` that does not actually run tests (0)
// does not pin the count either way: whatever wins, no evidence without
// runs is accepted.
func (c *verifyGoCaseCollector) applyJSON(argv []string) []string {
	idx := goTestSubcommandIndex(argv)
	if idx < 0 {
		return argv
	}
	hasJSON, hasCount := false, false
	flags := argv[idx+1:]
	// The Go CLI accepts its own test flags before and after the package
	// patterns (it passes unknown flags to the test binary), so exact
	// -json/-count tokens are scanned across the whole argv; everything
	// after a bare -args belongs to the test binary verbatim and stops the
	// scan. A package path can never collide with these tokens.
	for i := 0; i < len(flags); i++ {
		a := flags[i]
		if a == "-args" || a == "--args" {
			break
		}
		if a == "-json" || a == "--json" {
			hasJSON = true
		}
		if a == "-count" || a == "--count" {
			if i+1 < len(flags) && flags[i+1] != "0" {
				hasCount = true
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-count=") || strings.HasPrefix(a, "--count=") {
			hasCount = a != "-count=0" && a != "--count=0"
		}
	}
	out := make([]string, 0, len(argv)+2)
	out = append(out, argv[:idx+1]...)
	if !hasJSON {
		out = append(out, "-json")
	}
	if !hasCount {
		out = append(out, "-count=1")
	}
	return append(out, argv[idx+1:]...)
}

type goTestEvent struct {
	Action  string `json:"Action"`
	Package string `json:"Package"`
	Test    string `json:"Test"`
}

// Write parses one stdout chunk line by line. Each byte is counted against
// the bound exactly once — when its line completes — and the pending
// fragment is itself bounded, so an unterminated oversized line cannot grow
// the buffer without limit. Unparseable lines are counted, redacted into
// the bounded build-output diagnostic and dropped: the stream keeps
// flowing and the facts that did parse stay proven. The collector is handed
// to exec.Stdout and written sequentially by the exec copy goroutine while
// Run blocks, so no extra locking is needed.
func (c *verifyGoCaseCollector) Write(data []byte) (int, error) {
	if c.overCap {
		return len(data), nil
	}
	n := len(data)
	buf := append(c.lineTail, data...)
	for {
		idx := bytes.IndexByte(buf, '\n')
		if idx < 0 {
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
		return n, nil
	}
	// The fragment pending its line end is not double counted: its bytes
	// hit the bound once, here, and are re-tracked only through the buffer
	// itself, never through c.parsed again.
	if c.parsed+len(buf) > goCaseParseByteCap {
		c.overCap = true
		c.lineTail = nil
		return n, nil
	}
	c.lineTail = append(c.lineTail[:0], buf...)
	return n, nil
}

// consumeLine interprets one complete test2json line. Blank lines are
// ignored; a line that is not a JSON object, carries no action or no
// package counts as corrupt and feeds the bounded stdout diagnostic.
func (c *verifyGoCaseCollector) consumeLine(line []byte) {
	trimmed := strings.TrimSpace(string(line))
	if trimmed == "" {
		return
	}
	var ev goTestEvent
	if err := json.Unmarshal([]byte(trimmed), &ev); err != nil || ev.Action == "" || ev.Package == "" {
		c.corrupt++
		c.noteDiag(line)
		return
	}
	switch ev.Action {
	case "run":
		if ev.Test != "" && c.isTracked(ev.Package, ev.Test) {
			c.ran[goCaseKey{ev.Package, ev.Test}] = true
		}
	case "pass", "fail", "skip":
		if ev.Test == "" {
			c.notePkg(ev.Package, ev.Action)
			return
		}
		if c.isTracked(ev.Package, ev.Test) {
			c.noteTest(goCaseKey{ev.Package, ev.Test}, ev.Action)
		}
	}
}

// isTracked reports whether a test name participates in the required-case
// evidence: it is a required case itself or an ancestor of one (whose skip
// explains a child that never ran). Everything else is ignored, so the
// collector's memory stays bounded by the requested case list.
func (c *verifyGoCaseCollector) isTracked(pkg, test string) bool {
	if c.requiredSet[goCaseKey{pkg, test}] {
		return true
	}
	return c.ancestors[pkg][test]
}

func (c *verifyGoCaseCollector) notePkg(pkg, action string) {
	c.pkgDone[pkg] = max(c.pkgDone[pkg], goCaseWorstFromAction(action))
}

func (c *verifyGoCaseCollector) noteTest(k goCaseKey, action string) {
	c.worst[k] = max(c.worst[k], goCaseWorstFromAction(action))
	if action == "skip" {
		c.skipped[k] = action
	}
}

// noteDiag keeps one redacted bounded line of stdout build/test-failure
// output. `go test -json` prints compilation and package-level failures as
// plain text before the JSON stream, and that text used to reach the
// command cause through stdout; it is preserved here, redacted and bounded,
// so a failed build stays attributable without raw event text in a receipt.
func (c *verifyGoCaseCollector) noteDiag(line []byte) {
	if len(c.diag) >= goCaseMaxDiagLines {
		return
	}
	text := p.DiagnosticLine(string(line))
	if text == "" {
		return
	}
	if r := []rune(text); len(r) > goCaseMaxDiagLineRunes {
		text = string(r[:goCaseMaxDiagLineRunes])
	}
	c.diag = append(c.diag, text)
}

// stdoutDiagnostic renders the bounded redacted build/test-failure text
// captured from stdout, for the command's failure cause and the
// incomplete-evidence note. Empty when stdout was all parseable events.
func (c *verifyGoCaseCollector) stdoutDiagnostic() string {
	if len(c.diag) == 0 {
		return ""
	}
	text := strings.Join(c.diag, "; ")
	if r := []rune(text); len(r) > goCaseMaxDiagTotalRunes {
		text = string(r[:goCaseMaxDiagTotalRunes])
	}
	return text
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
	segments := strings.Split(test, "/")
	for i := len(segments) - 1; i >= 1; i-- {
		ancestor := strings.Join(segments[:i], "/")
		if _, ok := c.skipped[goCaseKey{pkg, ancestor}]; ok {
			return ancestor, true
		}
	}
	return "", false
}

// incompleteReasons names the stream-level defects that keep observed
// terminal passes from reading as accepted evidence. All are bounded,
// redacted and carry no raw event text.
func (c *verifyGoCaseCollector) incompleteReasons() []string {
	var reasons []string
	if c.corrupt > 0 {
		reasons = append(reasons, fmt.Sprintf("%d unparseable lines", c.corrupt))
	}
	if c.overCap {
		reasons = append(reasons, "the parse bound was exceeded")
	}
	if len(c.lineTail) > 0 {
		reasons = append(reasons, "the stream ended mid-line")
	}
	return reasons
}

// missingPackages lists the required packages whose own terminal event the
// stream never reported.
func (c *verifyGoCaseCollector) missingPackages() []string {
	var missing []string
	seen := make(map[string]bool)
	for _, want := range c.required {
		if _, done := c.pkgDone[want.Package]; !done && !seen[want.Package] {
			seen[want.Package] = true
			missing = append(missing, want.Package)
		}
	}
	return missing
}

// finalize renders one bounded fact per required case once the command
// ended. Proven failures keep failing and observed skips keep their reason
// with failure dominance over repeated events; a terminal pass is accepted
// only with its correlated run event, its package's terminal event and a
// clean untruncated stream — everything else reports untested with the
// preserved reason, so an apparent all-pass over incomplete evidence never
// reads as passed. The command-level GoCasesIncomplete note summarizes the
// stream-level defects for the receipt.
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
			// A terminal pass: accepted only with full evidence.
			reasons := c.incompleteReasons()
			if _, done := c.pkgDone[k.pkg]; !done {
				reasons = append(reasons, "the package result never arrived")
			}
			switch {
			case !c.ran[k]:
				fact.Outcome = p.PlatformVerifyUntested
				fact.Cause = p.PlatformVerifyCaseEvidenceIncomplete +
					"the case reported a terminal pass without a matching run event"
			case len(reasons) > 0:
				fact.Outcome = p.PlatformVerifyUntested
				fact.Cause = p.PlatformVerifyCaseEvidenceIncomplete +
					"the case ran and passed but " + strings.Join(reasons, "; ")
			default:
				fact.Outcome = p.PlatformVerifyPassed
			}
		default:
			fact.Outcome = p.PlatformVerifyUntested
			fact.Cause = c.missingCause(k)
		}
		facts = append(facts, fact)
	}
	return facts
}

// missingCause preserves the strongest known reason one required case has
// no accepted result. Every produced cause keeps the case from ever reading
// as a pass, and corruption or a bound is always considered before a zero
// match is claimed.
func (c *verifyGoCaseCollector) missingCause(k goCaseKey) string {
	if ancestor, ok := c.skippedAncestor(k.pkg, k.test); ok {
		return fmt.Sprintf("the case never ran: ancestor test skipped: %s", ancestor)
	}
	if c.ran[k] {
		return p.PlatformVerifyCaseEvidenceIncomplete + "the case started but its terminal result never arrived"
	}
	if reasons := c.incompleteReasons(); len(reasons) > 0 {
		return p.PlatformVerifyCaseEvidenceIncomplete + strings.Join(reasons, "; ")
	}
	if _, done := c.pkgDone[k.pkg]; done {
		return fmt.Sprintf("zero match: no test with this full name ran in package %s", k.pkg)
	}
	return p.PlatformVerifyCaseEvidenceIncomplete + "the evidence stream ended before the package completed"
}

// incompleteNote renders the command-level marker for the receipt: non-empty
// exactly when the case evidence stream is known to be incomplete (corrupt
// lines, a dangling fragment, an exceeded bound, a package whose terminal
// event never arrived or stdout build/failure output instead of events).
// Empty when every required case has an accepted fact from a clean, complete
// stream — a zero match on a completed package is a complete observation,
// not incomplete evidence. The text is bounded, single-line and redacted.
func (c *verifyGoCaseCollector) incompleteNote() string {
	if c == nil {
		return ""
	}
	var parts []string
	if missing := c.missingPackages(); len(missing) > 0 {
		parts = append(parts, "no package result for "+strings.Join(missing, ", "))
	}
	parts = append(parts, c.incompleteReasons()...)
	if len(parts) == 0 {
		return ""
	}
	note := "case evidence stream incomplete: " + strings.Join(parts, "; ")
	if diag := c.stdoutDiagnostic(); diag != "" {
		note += "; stdout output: " + diag
	}
	if !utf8.ValidString(note) {
		note = strings.ToValidUTF8(note, string(utf8.RuneError))
	}
	return p.DiagnosticTail(note)
}
