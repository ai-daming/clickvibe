package node

// Required Go test-case evidence on the real platform-verify Go command
// entry (#1190): a `go test` command named by a request with required cases
// streams test2json on stdout inside the same isolation workflow, every
// required case gets a bounded per-case fact, and the command's own outcome
// and exit code stay independent facts. The real-run tests execute actual
// Go test binaries on this Linux host through runVerifyCommand.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// writeGoCaseModule lays down a minimal candidate module with one test file.
func writeGoCaseModule(t *testing.T, work, testFile string) string {
	t.Helper()
	mod := "module caseprobe\n\ngo 1.22\n"
	if err := os.WriteFile(filepath.Join(work, "go.mod"), []byte(mod), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "caseprobe_test.go"), []byte(testFile), 0o600); err != nil {
		t.Fatal(err)
	}
	return "caseprobe"
}

// One process-scoped attempt scratch is shared by this file's live runs.
// The production entry composes one attempt scratch per attempt (fresh HOME,
// TMPDIR and Go build cache), and every live run in this file pays the same
// trivial-module toolchain compile from that cold cache. Under the CI race
// run the per-test cold compiles alone pushed the whole package past the
// fixed `go test -timeout 240s` budget (Issue #1190 hosted CI), so the
// fixture composes one shared scratch instead: every run still goes through
// the real verifyAttemptEnv composition and the real sandbox with the
// scratch as its only writable grant, the cache warms once per test process,
// and no assertion or identity binding changes. -run selections that pick a
// single live test still work: the shared scratch just starts cold.
var (
	sharedGocasesScratchOnce sync.Once
	sharedGocasesScratchDir  string
	sharedGocasesScratchErr  error
)

func sharedGocasesScratch(t testing.TB) string {
	t.Helper()
	sharedGocasesScratchOnce.Do(func() {
		sharedGocasesScratchDir, sharedGocasesScratchErr = os.MkdirTemp("", "cv-verify-gocases-")
	})
	if sharedGocasesScratchErr != nil {
		t.Fatalf("shared attempt scratch: %v", sharedGocasesScratchErr)
	}
	return sharedGocasesScratchDir
}

// cleanupSharedGocasesScratch removes the shared scratch after the package's
// tests have run; TestMain calls it so no temp root outlives the process.
func cleanupSharedGocasesScratch() {
	if sharedGocasesScratchDir != "" {
		os.RemoveAll(sharedGocasesScratchDir)
	}
}

// verifySharedAttemptTestEnv composes the attempt-scoped managed environment
// against the shared scratch, the same way verifyTestEnv composes it against
// a per-test scratch.
func verifySharedAttemptTestEnv(t testing.TB, work string) (string, []string, []string) {
	t.Helper()
	scratch := sharedGocasesScratch(t)
	env, toolPath, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	return scratch, env, toolPath
}

// runGoTestRequired runs one real `go test ./...` command for the module in
// work with the given required cases, through the full production entry.
func runGoTestRequired(t testing.TB, work string, required []p.PlatformVerifyGoCase, bound time.Duration) p.PlatformVerifyCommandResult {
	t.Helper()
	scratch, env, toolPath := verifySharedAttemptTestEnv(t, work)
	return runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name:     "go-test",
		Argv:     []string{"go", "test", "./..."},
		Required: required,
	}, nil, bound)
}

func goCase(pkg, test string) p.PlatformVerifyGoCase {
	return p.PlatformVerifyGoCase{Package: pkg, Test: test}
}

func goFact(pkg, test, outcome string) p.PlatformVerifyGoCaseResult {
	return p.PlatformVerifyGoCaseResult{Package: pkg, Test: test, Outcome: outcome}
}

// gocasesPassModuleSource is the one passing candidate module the file's
// exit-0 live runs share. Every scenario below pins its own required-case
// subset against the same real run, so each test previously laid down its
// own module text and paid the identical toolchain compile despite the
// shared attempt scratch — the build cache is content-addressed, and three
// slightly different sources are three cold compiles. Under the hosted
// race budget (Issue #1190) those redundant compiles pushed the package
// toward its fixed timeout. The scenarios keep their own work directory,
// required subset and full assertion set; the shared source only makes the
// fixture bytes identical, so exactly one compile warms the cache and the
// later runs reuse it. -count=1 stays pinned by the entry, so cached test
// results can never stand in for a real run (the marker proves that).
const gocasesPassModuleSource = `package caseprobe

import (
	"os"
	"testing"
)

func TestMarker(t *testing.T) {
	f, err := os.OpenFile("runs.marker", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("ran\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOtherPass(t *testing.T) {}

func TestUnrelated(t *testing.T) {}

func TestReal(t *testing.T) {}

func TestSandbox(t *testing.T) {
	t.Skip("isolated start unavailable")
	t.Run("child", func(t *testing.T) { t.Fatal("must never run") })
}

func TestOptional(t *testing.T) { t.Skip("optional on this host") }

func TestCDir(t *testing.T) {}

func TestCDirSkip(t *testing.T) { t.Skip("not here") }
`

// TestPlatformVerifyGoCasesAllPassRealRun proves the pass path with proof of
// an actual run: the required test appends to a marker file inside the
// candidate checkout, and two attempts on the same checkout append twice —
// cached results could not produce the second marker, because the entry
// pins -count=1 and the facts come from the streamed events.
func TestPlatformVerifyGoCasesAllPassRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, gocasesPassModuleSource)
	required := []p.PlatformVerifyGoCase{goCase(pkg, "TestMarker"), goCase(pkg, "TestOtherPass")}
	for run := 1; run <= 2; run++ {
		res := runGoTestRequired(t, work, required, 3*time.Minute)
		if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
			t.Fatalf("run %d: %+v", run, res)
		}
		if len(res.GoCases) != 2 {
			t.Fatalf("run %d: case facts %+v", run, res.GoCases)
		}
		for i, want := range required {
			got := res.GoCases[i]
			if got.Package != want.Package || got.Test != want.Test || got.Outcome != p.PlatformVerifyPassed || got.Cause != "" {
				t.Fatalf("run %d fact %d: %+v, want passed %v", run, i, got, want)
			}
		}
		// A clean complete stream carries no incomplete-evidence note.
		if res.GoCasesIncomplete != "" {
			t.Fatalf("run %d: incomplete note %q", run, res.GoCasesIncomplete)
		}
		// The receipt records the requested argv: flag injection stays an
		// execution detail, not a change to what was asked for.
		if strings.Join(res.Argv, " ") != "go test ./..." {
			t.Fatalf("run %d: receipt argv %v", run, res.Argv)
		}
	}
	marker, err := os.ReadFile(filepath.Join(work, "runs.marker"))
	if err != nil || string(marker) != "ran\nran\n" {
		t.Fatalf("the required case did not actually run twice: %v %q", err, marker)
	}
}

// TestPlatformVerifyGoCasesFailSkipZeroMixRealRun covers failure dominance,
// a skipped required case, and a zero match in one real run: the command
// exits non-zero, the failed fact dominates, the skipped and zero-matched
// cases are untested with their own reasons, and no pass can mask the
// failure.
func TestPlatformVerifyGoCasesFailSkipZeroMixRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, `package caseprobe

import "testing"

func TestPassing(t *testing.T) {}

func TestFailing(t *testing.T) { t.Fatal("boom") }

func TestSkipping(t *testing.T) { t.Skip("not for this platform") }
`)
	required := []p.PlatformVerifyGoCase{
		goCase(pkg, "TestPassing"),
		goCase(pkg, "TestFailing"),
		goCase(pkg, "TestSkipping"),
		goCase(pkg, "TestNeverWritten"),
	}
	res := runGoTestRequired(t, work, required, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyFailed || res.ExitCode == nil || *res.ExitCode == 0 {
		t.Fatalf("command result: %+v", res)
	}
	if len(res.GoCases) != 4 {
		t.Fatalf("case facts: %+v", res.GoCases)
	}
	want := []p.PlatformVerifyGoCaseResult{
		goFact(pkg, "TestPassing", p.PlatformVerifyPassed),
		goFact(pkg, "TestFailing", p.PlatformVerifyFailed),
		goFact(pkg, "TestSkipping", p.PlatformVerifyUntested),
		goFact(pkg, "TestNeverWritten", p.PlatformVerifyUntested),
	}
	for i, w := range want {
		got := res.GoCases[i]
		if got.Package != w.Package || got.Test != w.Test || got.Outcome != w.Outcome {
			t.Fatalf("fact %d: %+v, want %+v", i, got, w)
		}
		if got.Outcome == p.PlatformVerifyUntested && got.Cause == "" {
			t.Fatalf("fact %d: untested without a cause: %+v", i, got)
		}
	}
	if !strings.Contains(res.GoCases[2].Cause, "skipped") {
		t.Fatalf("skip fact cause: %q", res.GoCases[2].Cause)
	}
	if !strings.Contains(res.GoCases[3].Cause, "zero match") {
		t.Fatalf("zero-match fact cause: %q", res.GoCases[3].Cause)
	}
	// Failure dominance: the effective acceptance can never be passed here.
	req := p.PlatformVerifyRequest{Commands: []p.PlatformVerifyCommand{{Argv: res.Argv, Required: required}}}
	if eff := p.PlatformVerifyEffectiveOutcome(req, []p.PlatformVerifyCommandResult{res}); eff != p.PlatformVerifyFailed {
		t.Fatalf("effective outcome %q, want failed", eff)
	}
}

// TestPlatformVerifyGoCasesZeroMatchExitZeroRealRun proves the exit-0
// misreport the issue warns about cannot come back: the command passes on
// its own terms (exit 0, passing unrelated tests) but a zero-matched
// required case keeps the whole acceptance untested.
func TestPlatformVerifyGoCasesZeroMatchExitZeroRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, gocasesPassModuleSource)
	required := []p.PlatformVerifyGoCase{goCase(pkg, "TestAbsent")}
	res := runGoTestRequired(t, work, required, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("command result: %+v — exit 0 stays the command's own outcome", res)
	}
	if len(res.GoCases) != 1 || res.GoCases[0].Outcome != p.PlatformVerifyUntested ||
		!strings.Contains(res.GoCases[0].Cause, "zero match") {
		t.Fatalf("case facts: %+v", res.GoCases)
	}
	req := p.PlatformVerifyRequest{Commands: []p.PlatformVerifyCommand{{Argv: res.Argv, Required: required}}}
	if eff := p.PlatformVerifyEffectiveOutcome(req, []p.PlatformVerifyCommandResult{res}); eff != p.PlatformVerifyUntested {
		t.Fatalf("effective outcome %q, want untested: a zero-exit command never promotes absent evidence", eff)
	}
}

// TestPlatformVerifyGoCasesSkippedParentRealRun reproduces the #1131 shape
// on this Linux host — a required case whose parent calls t.Skip, so the
// child never runs — and proves the parent skip and the unrun child each
// keep their own reason while an unrelated optional skip stays irrelevant.
func TestPlatformVerifyGoCasesSkippedParentRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, gocasesPassModuleSource)
	required := []p.PlatformVerifyGoCase{
		goCase(pkg, "TestSandbox"),
		goCase(pkg, "TestSandbox/child"),
		goCase(pkg, "TestReal"),
	}
	res := runGoTestRequired(t, work, required, 3*time.Minute)
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("the skips keep the go exit at 0: %+v", res)
	}
	if len(res.GoCases) != 3 {
		t.Fatalf("case facts: %+v", res.GoCases)
	}
	parent, child, real := res.GoCases[0], res.GoCases[1], res.GoCases[2]
	if parent.Outcome != p.PlatformVerifyUntested || !strings.Contains(parent.Cause, "skipped") {
		t.Fatalf("skipped parent fact: %+v", parent)
	}
	if child.Outcome != p.PlatformVerifyUntested || !strings.Contains(child.Cause, "ancestor test skipped") {
		t.Fatalf("unrun child fact: %+v", child)
	}
	if real.Outcome != p.PlatformVerifyPassed || real.Cause != "" {
		t.Fatalf("passed required fact: %+v", real)
	}
	// The optional skip produced no fact at all — only required cases do.
	req := p.PlatformVerifyRequest{Commands: []p.PlatformVerifyCommand{{Argv: res.Argv, Required: required}}}
	if eff := p.PlatformVerifyEffectiveOutcome(req, []p.PlatformVerifyCommandResult{res}); eff != p.PlatformVerifyUntested {
		t.Fatalf("effective outcome %q, want untested", eff)
	}
}

// TestPlatformVerifyGoCasesInterruptedStreamRealRun kills the command mid
// run: the cases the stream already closed stay proven, the case it never
// reached stays untested with the incomplete-evidence cause, and the kill
// itself remains a command failure.
func TestPlatformVerifyGoCasesInterruptedStreamRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, `package caseprobe

import "testing"

func TestEarlyPass(t *testing.T) {}

func TestLateStall(t *testing.T) { select {} }
`)
	required := []p.PlatformVerifyGoCase{goCase(pkg, "TestEarlyPass"), goCase(pkg, "TestLateStall")}
	// Warm the real Go build inside the same attempt environment first.
	// The kill deadline proves an interrupted execution, not a compile:
	// under shared compile load a cold build can consume the whole bound
	// before the early case ever streams its run event, which would turn
	// the interruption into a pre-evidence kill. The warm-up compiles the
	// exact test binary through this attempt's environment, so the timed
	// run below starts warm and the 8s bound covers only execution. When
	// the whole file runs, the shared attempt scratch above already holds a
	// warm toolchain cache; the warm-up keeps this test self-sufficient
	// under -run and gives the compile a generous outer bound.
	scratch, env, toolPath := verifySharedAttemptTestEnv(t, work)
	warm := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "go-warm-build",
		Argv: []string{"go", "test", "-c", "-o", "caseprobe-warm.test", "./..."},
	}, nil, 2*time.Minute)
	if warm.Outcome != p.PlatformVerifyPassed || warm.ExitCode == nil || *warm.ExitCode != 0 {
		t.Fatalf("build warm-up: %+v", warm)
	}
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name:     "go-test",
		Argv:     []string{"go", "test", "./..."},
		Required: required,
	}, nil, 8*time.Second)
	if res.Outcome != p.PlatformVerifyFailed || !strings.Contains(res.Cause, "killed after the") {
		t.Fatalf("command result: %+v", res)
	}
	if len(res.GoCases) != 2 {
		t.Fatalf("case facts: %+v", res.GoCases)
	}
	early, late := res.GoCases[0], res.GoCases[1]
	// The kill also removed the package's own terminal event, so the early
	// case's observed run+pass stays recorded in the cause but is not
	// accepted as a pass: the stream never completed that package.
	if early.Outcome != p.PlatformVerifyUntested ||
		!strings.HasPrefix(early.Cause, p.PlatformVerifyCaseEvidenceIncomplete) ||
		!strings.Contains(early.Cause, "ran and passed") ||
		!strings.Contains(early.Cause, "package result never arrived") {
		t.Fatalf("early fact after kill: %+v", early)
	}
	if late.Outcome != p.PlatformVerifyUntested ||
		!strings.HasPrefix(late.Cause, p.PlatformVerifyCaseEvidenceIncomplete) {
		t.Fatalf("unreached fact: %+v", late)
	}
	if res.GoCasesIncomplete == "" || !strings.Contains(res.GoCasesIncomplete, "no package result") {
		t.Fatalf("interrupted stream note: %q", res.GoCasesIncomplete)
	}
}

// TestPlatformVerifyGoCasesEntryKeepsNonGoCommandUntouched proves a required
// list on a non-`go test` command never injects flags and never invents
// case facts: the entry runs the command exactly as requested and leaves
// every required case to the protocol's incomplete-evidence handling.
func TestPlatformVerifyGoCasesEntryKeepsNonGoCommandUntouched(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "probe.sh"),
		[]byte("#!/bin/sh\nprintf 'ran\\n' > runs.marker\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	scratch, env, toolPath := verifySharedAttemptTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name:     "sh",
		Argv:     []string{"./probe.sh"},
		Required: []p.PlatformVerifyGoCase{goCase("caseprobe", "TestX")},
	}, nil, time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.GoCases != nil {
		t.Fatalf("non-go command result: %+v", res)
	}
	if _, err := os.ReadFile(filepath.Join(work, "runs.marker")); err != nil {
		t.Fatalf("the requested command did not run: %v", err)
	}
}

// TestGoCaseCollectorParserFailurePaths covers the parser directly: corrupt
// lines are counted and dropped without poisoning proven facts, repeated
// outcomes never hide a failure, a truncated stream fails closed with the
// protocol's incomplete-evidence cause, and the flag injection respects
// flags the request already carries.
func TestGoCaseCollectorParserFailurePaths(t *testing.T) {
	t.Run("corruption demotes an apparent all-pass", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA"), goCase("m", "TestB")},
		})
		stream := "not json at all\n" +
			`{"Action":"run","Package":"m","Test":"TestA"}` + "\n" +
			"--- FAIL: garbage\n" +
			`{"Action":"pass","Package":"m","Test":"TestA"}` + "\n" +
			"\n" +
			`{"Action":"pass","Package":"m"}` + "\n"
		if _, err := c.Write([]byte(stream)); err != nil {
			t.Fatal(err)
		}
		if c.corrupt != 2 {
			t.Fatalf("corrupt count %d, want 2", c.corrupt)
		}
		facts := c.finalize()
		// The run+pass events for TestA stay proven in the cause, but
		// corruption anywhere in the stream keeps the pass unaccepted.
		if facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.HasPrefix(facts[0].Cause, p.PlatformVerifyCaseEvidenceIncomplete) ||
			!strings.Contains(facts[0].Cause, "ran and passed") ||
			!strings.Contains(facts[0].Cause, "2 unparseable lines") {
			t.Fatalf("corrupt-stream pass fact: %+v", facts[0])
		}
		if facts[1].Outcome != p.PlatformVerifyUntested ||
			!strings.HasPrefix(facts[1].Cause, p.PlatformVerifyCaseEvidenceIncomplete) {
			t.Fatalf("corrupt-stream missing fact: %+v", facts[1])
		}
		// The command-level note carries the same bounded reason for the
		// receipt, and the captured garbage lines stay in the diagnostic.
		note := c.incompleteNote()
		if note == "" || !strings.Contains(note, "unparseable lines") || !strings.Contains(note, "not json at all") {
			t.Fatalf("incomplete note: %q", note)
		}
		if strings.Contains(note, "TestA") || strings.Contains(note, "never json") {
			t.Fatalf("note leaks event text: %q", note)
		}
	})
	t.Run("terminal pass without a run event is never accepted", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		stream := `{"Action":"pass","Package":"m","Test":"TestA"}` + "\n" +
			`{"Action":"pass","Package":"m"}` + "\n"
		if _, err := c.Write([]byte(stream)); err != nil {
			t.Fatal(err)
		}
		facts := c.finalize()
		if facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.Contains(facts[0].Cause, "without a matching run event") {
			t.Fatalf("terminal-only fact: %+v", facts[0])
		}
	})
	t.Run("repeated outcomes never hide a failure", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		stream := `{"Action":"pass","Package":"m","Test":"TestA"}` + "\n" +
			`{"Action":"fail","Package":"m","Test":"TestA"}` + "\n" +
			`{"Action":"pass","Package":"m","Test":"TestA"}` + "\n"
		if _, err := c.Write([]byte(stream)); err != nil {
			t.Fatal(err)
		}
		if facts := c.finalize(); facts[0].Outcome != p.PlatformVerifyFailed {
			t.Fatalf("repeated events fact: %+v", facts[0])
		}
	})
	t.Run("truncated stream fails closed", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		if _, err := c.Write([]byte(`{"Action":"run","Package":"m","Test":"TestA"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		facts := c.finalize()
		if facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.HasPrefix(facts[0].Cause, p.PlatformVerifyCaseEvidenceIncomplete) ||
			!strings.Contains(facts[0].Cause, "terminal result never arrived") {
			t.Fatalf("truncated fact: %+v", facts[0])
		}
	})
	t.Run("parse bound stops interpretation but facts already proven stay", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		line := `{"Action":"run","Package":"m","Test":"TestA"}` + "\n" +
			`{"Action":"pass","Package":"m","Test":"TestA"}` + "\n"
		if _, err := c.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Write([]byte(strings.Repeat(line, (goCaseParseByteCap/len(line))+1))); err != nil {
			t.Fatal(err)
		}
		if !c.overCap {
			t.Fatal("parse bound never tripped")
		}
		// The bound keeps the observed pass from being accepted even though
		// the fact that it ran and passed is preserved in the cause.
		facts := c.finalize()
		if facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.Contains(facts[0].Cause, "ran and passed") ||
			!strings.Contains(facts[0].Cause, "parse bound") {
			t.Fatalf("over-bound pass fact: %+v", facts[0])
		}
		if note := c.incompleteNote(); note == "" || !strings.Contains(note, "parse bound") {
			t.Fatalf("over-bound note: %q", note)
		}
	})
	t.Run("unterminated oversized stream is bounded", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		// One huge line with no newline: the pending fragment hits the same
		// bound, buffered storage is dropped, and nothing reads as passed.
		huge := strings.Repeat("{\"Action\":\"output\"", goCaseParseByteCap)
		if _, err := c.Write([]byte(huge)); err != nil {
			t.Fatal(err)
		}
		if !c.overCap || c.lineTail != nil {
			t.Fatalf("over-bound state: overCap=%v tailLen=%d", c.overCap, len(c.lineTail))
		}
		if _, err := c.Write([]byte("more bytes")); err != nil {
			t.Fatal(err)
		}
		if facts := c.finalize(); facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.Contains(facts[0].Cause, "parse bound") {
			t.Fatalf("oversized-stream fact: %+v", facts[0])
		}
	})
	t.Run("chunked delivery counts each byte once", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA"), goCase("m", "TestB")},
		})
		ev := func(action, test string) string {
			if test == "" {
				return fmt.Sprintf(`{"Action":"%s","Package":"m"}`+"\n", action)
			}
			return fmt.Sprintf(`{"Action":"%s","Package":"m","Test":"%s"}`+"\n", action, test)
		}
		stream := ev("run", "TestA") + ev("pass", "TestA") + ev("run", "TestB") + ev("pass", "TestB") + ev("pass", "")
		total := len(stream)
		// Deliver one byte at a time so every chunk boundary lands inside a
		// line; the accounting must still count each byte exactly once.
		for i := 0; i < len(stream); i++ {
			if _, err := c.Write([]byte(stream[i : i+1])); err != nil {
				t.Fatal(err)
			}
		}
		if c.parsed != total {
			t.Fatalf("parsed %d bytes, want %d", c.parsed, total)
		}
		if len(c.lineTail) != 0 {
			t.Fatalf("dangling tail %q", c.lineTail)
		}
		facts := c.finalize()
		for i, want := range []string{p.PlatformVerifyPassed, p.PlatformVerifyPassed} {
			if facts[i].Outcome != want {
				t.Fatalf("fact %d: %+v, want %s", i, facts[i], want)
			}
		}
		if note := c.incompleteNote(); note != "" {
			t.Fatalf("clean stream produced a note: %q", note)
		}
	})
	t.Run("repeated package and test events stay dominant", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		ev := func(action, test string) string {
			return fmt.Sprintf(`{"Action":"%s","Package":"m","Test":"%s"}`+"\n", action, test)
		}
		stream := ev("run", "TestA") + ev("pass", "m") + ev("run", "TestA") + ev("fail", "TestA") + ev("fail", "m") + ev("fail", "m")
		if _, err := c.Write([]byte(stream)); err != nil {
			t.Fatal(err)
		}
		if facts := c.finalize(); facts[0].Outcome != p.PlatformVerifyFailed {
			t.Fatalf("repeated terminal fact: %+v", facts[0])
		}
	})
	t.Run("zero match needs a completed clean package", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		// Package completed but one corrupt line: zero match must not be
		// claimed over the corruption.
		if _, err := c.Write([]byte("garbage\n" + `{"Action":"pass","Package":"m"}` + "\n")); err != nil {
			t.Fatal(err)
		}
		if facts := c.finalize(); facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.Contains(facts[0].Cause, "unparseable") {
			t.Fatalf("corrupt zero-match fact: %+v", facts[0])
		}
	})
	t.Run("a skip under an unparseable line still reads untested", func(t *testing.T) {
		c := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     []string{"go", "test", "./..."},
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		stream := "garbage\n" + `{"Action":"skip","Package":"m","Test":"TestA"}` + "\n"
		if _, err := c.Write([]byte(stream)); err != nil {
			t.Fatal(err)
		}
		if facts := c.finalize(); facts[0].Outcome != p.PlatformVerifyUntested ||
			!strings.Contains(facts[0].Cause, "skipped") {
			t.Fatalf("skip fact: %+v", facts[0])
		}
	})
}

// TestGoCaseArgvInjection covers the argv rewrite: flags go right after the
// test subcommand, existing -json/-count are respected, package patterns
// and test-binary flags stay in place, and non-go argv is untouched.
func TestGoCaseArgvInjection(t *testing.T) {
	col := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
		Argv:     []string{"go", "test", "./...", "-run", "X"},
		Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
	})
	if col == nil {
		t.Fatal("go test command produced no collector")
	}
	got := col.applyJSON([]string{"go", "test", "./...", "-run", "X"})
	want := []string{"go", "test", "-json", "-count=1", "./...", "-run", "X"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("argv %v, want %v", got, want)
	}
	got = col.applyJSON([]string{"go", "test", "-json", "-count=2", "./..."})
	if strings.Join(got, " ") != "go test -json -count=2 ./..." {
		t.Fatalf("existing flags not respected: %v", got)
	}
	if got := col.applyJSON([]string{"sh", "-c", "go test ./..."}); strings.Join(got, " ") != "sh -c go test ./..." {
		t.Fatalf("wrapper argv rewritten: %v", got)
	}
	if newVerifyGoCaseCollector(p.PlatformVerifyCommand{
		Argv:     []string{"sh", "-c", "go test ./..."},
		Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
	}) != nil {
		t.Fatal("wrapper command produced a collector")
	}
	// Flags the real Go CLI accepts after the package patterns are still
	// respected: the injection only fills what is missing, and a duplicate
	// injected flag would lose to the requested one by last-wins parsing.
	got = col.applyJSON([]string{"go", "test", "./...", "-json"})
	if strings.Join(got, " ") != "go test -count=1 ./... -json" {
		t.Fatalf("trailing -json not respected: %v", got)
	}
	got = col.applyJSON([]string{"go", "test", "./...", "-count=2"})
	if strings.Join(got, " ") != "go test -json ./... -count=2" {
		t.Fatalf("trailing -count not respected: %v", got)
	}
	// A count of 0 runs nothing, so it must not be read as pinning a real
	// count; the injection still happens and the requested zero wins by
	// last-wins parsing — no evidence without runs is accepted either way.
	got = col.applyJSON([]string{"go", "test", "-count", "0", "./..."})
	if strings.Join(got, " ") != "go test -json -count=1 -count 0 ./..." {
		t.Fatalf("zero count handling: %v", got)
	}
	got = col.applyJSON([]string{"go", "test", "-count=0", "./..."})
	if strings.Join(got, " ") != "go test -json -count=1 -count=0 ./..." {
		t.Fatalf("zero count handling: %v", got)
	}
}

// TestGoCaseGoGlobalCPrefix covers the conventional global `-C dir`
// change-directory prefix before the test subcommand: the collector and
// flag injection reach the test subcommand behind it, in both the two-token
// and equals forms, while other subcommands and unknown global flags stay
// out. The real managed #1131 entry names `go -C apps test ...`.
func TestGoCaseGoGlobalCPrefix(t *testing.T) {
	cases := []struct {
		argv []string
		want string // empty means no collector / argv untouched
	}{
		{[]string{"go", "-C", "apps", "test", "./..."}, "go -C apps test -json -count=1 ./..."},
		{[]string{"go", "-C=apps", "test", "./..."}, "go -C=apps test -json -count=1 ./..."},
		{[]string{"go", "-C", "apps", "test", "-json", "-count=2", "./..."}, "go -C apps test -json -count=2 ./..."},
		{[]string{"./go", "-C", "apps", "test", "./..."}, "./go -C apps test -json -count=1 ./..."},
		// Unknown global flags and other subcommands stay out.
		{[]string{"go", "-x", "test", "./..."}, ""},
		{[]string{"go", "-C", "apps", "build", "./..."}, ""},
		{[]string{"go", "-C", "apps"}, ""},
		{[]string{"go", "-C", "apps", "test"}, "go -C apps test -json -count=1"},
		{[]string{"go", "test"}, "go test -json -count=1"},
		// A trailing -C without its value never reaches the test subcommand.
		{[]string{"go", "-C"}, ""},
		{[]string{"go"}, ""},
	}
	for _, tc := range cases {
		col := newVerifyGoCaseCollector(p.PlatformVerifyCommand{
			Argv:     tc.argv,
			Required: []p.PlatformVerifyGoCase{goCase("m", "TestA")},
		})
		if tc.want == "" {
			if col != nil {
				t.Fatalf("argv %v produced a collector", tc.argv)
			}
			continue
		}
		if col == nil {
			t.Fatalf("argv %v produced no collector", tc.argv)
			continue
		}
		got := col.applyJSON(tc.argv)
		if strings.Join(got, " ") != tc.want {
			t.Fatalf("argv %v injected to %v, want %v", tc.argv, got, tc.want)
		}
	}
}

// TestPlatformVerifyGoCasesGoCDirRealRun runs the real production entry from
// the module parent with the exact `go -C <dir> test` shape the native
// #1131 verify command uses, so the case collector stays available behind
// the global prefix and the facts come from actual streamed events.
func TestPlatformVerifyGoCasesGoCDirRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	mod := filepath.Join(work, "mod")
	if err := os.MkdirAll(mod, 0o700); err != nil {
		t.Fatal(err)
	}
	pkg := writeGoCaseModule(t, mod, gocasesPassModuleSource)
	required := []p.PlatformVerifyGoCase{goCase(pkg, "TestCDir"), goCase(pkg, "TestCDirSkip")}
	scratch, env, toolPath := verifySharedAttemptTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name:     "go-test",
		Argv:     []string{"go", "-C", "mod", "test", "./..."},
		Required: required,
	}, nil, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyPassed || res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("command: %+v", res)
	}
	if len(res.GoCases) != 2 || res.GoCases[0].Outcome != p.PlatformVerifyPassed || res.GoCases[1].Outcome != p.PlatformVerifyUntested || res.GoCases[1].Cause == "" {
		t.Fatalf("case facts: %+v", res.GoCases)
	}
	if res.GoCasesIncomplete != "" {
		t.Fatalf("incomplete note on clean stream: %q", res.GoCasesIncomplete)
	}
	// The receipt records the requested argv, global prefix included.
	if strings.Join(res.Argv, " ") != "go -C mod test ./..." {
		t.Fatalf("receipt argv %v", res.Argv)
	}
}

// TestGoCaseCollectorStreamAfterCommand covers the split the issue names:
// stderr alone stays failure diagnostics and is never parsed as events, so
// a stderr line naming a case can never invent a fact. Like every other
// live run through runVerifyCommand it requires the real nested sandbox,
// without which the command cannot execute and no events can stream.
func TestGoCaseCollectorStreamAfterCommand(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, `package caseprobe

import (
	"os"
	"testing"
)

func TestStderrWriter(t *testing.T) {
	os.Stderr.WriteString("--- PASS: TestGhost (0.00s)\n")
}
`)
	scratch, env, toolPath := verifySharedAttemptTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name:     "go-test",
		Argv:     []string{"go", "test", "-run", "TestStderrWriter", "./..."},
		Required: []p.PlatformVerifyGoCase{goCase(pkg, "TestGhost")},
	}, nil, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("command result: %+v", res)
	}
	if len(res.GoCases) != 1 || res.GoCases[0].Outcome != p.PlatformVerifyUntested ||
		!strings.Contains(res.GoCases[0].Cause, "zero match") {
		t.Fatalf("a stderr line invented a fact: %+v", res.GoCases)
	}
}

// TestPlatformVerifyGoCasesBuildFailureRealRun covers the stdout diagnostic
// the case streaming took over: `go test -json` prints compilation failures
// as plain text on stdout, so a failed build keeps its real bounded redacted
// diagnostic in the command cause and the incomplete-evidence note, while
// every required case stays untested instead of reading as passed.
func TestPlatformVerifyGoCasesBuildFailureRealRun(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	pkg := writeGoCaseModule(t, work, `package caseprobe

import "testing"

func TestBroken(t *testing.T) { undefinedFunction() }
`)
	res := runGoTestRequired(t, work, []p.PlatformVerifyGoCase{goCase(pkg, "TestBroken")}, 3*time.Minute)
	if res.Outcome != p.PlatformVerifyFailed || res.ExitCode == nil || *res.ExitCode == 0 {
		t.Fatalf("command result: %+v", res)
	}
	if !strings.Contains(res.Cause, "stdout") || !strings.Contains(res.Cause, "undefined: undefinedFunction") {
		t.Fatalf("build diagnostic lost from cause: %q", res.Cause)
	}
	if res.GoCasesIncomplete == "" ||
		!strings.Contains(res.GoCasesIncomplete, "stdout output") ||
		!strings.Contains(res.GoCasesIncomplete, "undefined: undefinedFunction") {
		t.Fatalf("build diagnostic lost from note: %q", res.GoCasesIncomplete)
	}
	if len(res.GoCases) != 1 || res.GoCases[0].Outcome != p.PlatformVerifyUntested ||
		!strings.HasPrefix(res.GoCases[0].Cause, p.PlatformVerifyCaseEvidenceIncomplete) {
		t.Fatalf("broken-build case fact: %+v", res.GoCases)
	}
}
