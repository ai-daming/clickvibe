package team

// #1190 team-side tests for the cv_platform_verify required Go case
// declarations: the tool accepts go_cases bound to a command index, the
// exact spec joins the request identity while the legacy no-case identity
// is byte-identical, every required case is shown with its own fact in the
// tool result, the durable journal record and the Reviewer handoff, and
// missing evidence names how a Lead requests recovery — never inferred
// from the command's exit code.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// pvLegacyRequestID is the pre-#1190 identity derivation, kept verbatim so
// the test proves the no-case identity is preserved byte for byte.
func pvLegacyRequestID(req protocol.PlatformVerifyRequest) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s\x00", req.Binding.Project, req.Binding.Issue,
		req.Binding.Head, req.Binding.Base, req.Binding.ProgressVersion)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", req.Target.HostOS, req.Target.HostArch, req.Scope)
	for _, c := range req.Commands {
		fmt.Fprintf(h, "%s\x00%s\x00", c.Name, strings.Join(c.Argv, "\x00"))
	}
	return "pv-" + hex.EncodeToString(h.Sum(nil)[:8])
}

// pvGoArgs builds tool arguments with optional go_cases entries.
func pvGoArgs(t *testing.T, commands string, cases ...string) json.RawMessage {
	t.Helper()
	parts := make([]string, 0, len(cases))
	for _, c := range cases {
		// c is "index|package|test".
		seg := strings.SplitN(c, "|", 3)
		if len(seg) != 3 {
			t.Fatalf("bad go_cases fixture %q", c)
		}
		parts = append(parts, fmt.Sprintf(`{"command":%s,"package":%q,"test":%q}`, seg[0], seg[1], seg[2]))
	}
	casesJSON := "[]"
	if len(parts) > 0 {
		casesJSON = "[" + strings.Join(parts, ",") + "]"
	}
	return json.RawMessage(fmt.Sprintf(`{"goos":"darwin","commands":%s,"scope":"macOS acceptance","go_cases":%s}`, commands, casesJSON))
}

// pvCaseFact builds one case fact.
func pvCaseFact(pkg, test, outcome, cause string) protocol.PlatformVerifyGoCaseResult {
	return protocol.PlatformVerifyGoCaseResult{Package: pkg, Test: test, Outcome: outcome, Cause: cause}
}

// The Lead's tool schema declares the additive go_cases field; the commands
// argv vector shape is unchanged.
func TestPlatformVerifyToolSchemaGoCases(t *testing.T) {
	for _, d := range toolsFor("lead", false, false) {
		if d.Name != "cv_platform_verify" {
			continue
		}
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(d.Schema, &schema); err != nil {
			t.Fatalf("schema: %v", err)
		}
		if _, ok := schema.Properties["go_cases"]; !ok {
			t.Fatalf("the lead schema must declare the optional go_cases field: %s", d.Schema)
		}
		for _, r := range schema.Required {
			if r == "go_cases" {
				t.Fatalf("go_cases must stay optional: %s", d.Schema)
			}
		}
		var commands struct {
			Items json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(schema.Properties["commands"], &commands); err != nil {
			t.Fatalf("commands schema: %v", err)
		}
		if !strings.Contains(string(commands.Items), `"type":"string"`) && !strings.Contains(string(commands.Items), "string") {
			t.Fatalf("commands items must stay argv vectors of strings: %s", commands.Items)
		}
		return
	}
	t.Fatalf("cv_platform_verify is not declared for the lead role")
}

// pvGoTerminal builds a protocol-valid terminal status whose receipt carries
// per-command outcomes and required-case facts.
func pvGoTerminal(t *testing.T, req protocol.PlatformVerifyRequest, state string, build func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult) protocol.PlatformVerifyStatus {
	t.Helper()
	results := make([]protocol.PlatformVerifyCommandResult, len(req.Commands))
	for i, c := range req.Commands {
		results[i] = protocol.PlatformVerifyCommandResult{Name: c.Name, Argv: c.Argv}
	}
	results = build(results)
	rec := protocol.PlatformVerifyReceipt{RequestID: req.RequestID, Binding: req.Binding, Attempt: 1,
		Actual: protocol.PlatformTarget{HostOS: "darwin", HostArch: "arm64"}, Entry: protocol.PlatformVerifyEntry,
		Scope: req.Scope, Outcome: protocol.PlatformVerifyOutcome(results), Commands: results}
	if rec.Outcome != protocol.PlatformVerifyUntested {
		rec.StartedAt, rec.EndedAt = time.Now().Add(-time.Minute), time.Now()
	}
	if rec.Outcome != protocol.PlatformVerifyPassed {
		rec.Cause = "bounded cause: " + rec.Outcome
	}
	var untested []string
	for _, c := range results {
		if c.Outcome == protocol.PlatformVerifyUntested {
			untested = append(untested, c.Name)
		}
	}
	st := protocol.PlatformVerifyStatus{Request: req, State: state, Attempt: 1, Receipt: &rec,
		Untested: untested, Deadline: time.Now().Add(req.WaitDuration()), Applicable: true}
	if err := st.Validate(); err != nil {
		t.Fatalf("pvGoTerminal: %v", err)
	}
	return st
}

func pvGoPassAll(t *testing.T, required [][]protocol.PlatformVerifyGoCase) func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
	t.Helper()
	return func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvGoTerminal(t, req, protocol.PlatformVerifyPassed, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
			zero := 0
			start, end := time.Now().Add(-time.Minute), time.Now()
			for i := range results {
				results[i].Outcome, results[i].ExitCode, results[i].StartedAt, results[i].EndedAt = protocol.PlatformVerifyPassed, &zero, start, end
				for _, want := range required[i] {
					results[i].GoCases = append(results[i].GoCases, pvCaseFact(want.Package, want.Test, protocol.PlatformVerifyPassed, ""))
				}
			}
			return results
		})
	}
}

// The required-case spec joins the request identity exactly, and a request
// without required cases derives the identical identity it always did.
func TestPlatformVerifyGoCasesIdentity(t *testing.T) {
	_, sess, fake := pvFixture(t)
	fake.requestFn = pvClaimed
	fake.queryScript = []func(protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus{pvClaimed}

	// Legacy shape: no go_cases at all.
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`)); err != nil {
		t.Fatalf("legacy invoke: %v", err)
	}
	fake.mu.Lock()
	legacy := fake.requests[0]
	fake.mu.Unlock()
	if want := pvLegacyRequestID(legacy); legacy.RequestID != want {
		t.Fatalf("legacy identity changed: got %s, want %s", legacy.RequestID, want)
	}
	if len(legacy.Commands[0].Required) != 0 {
		t.Fatalf("a legacy request must carry no required cases: %+v", legacy.Commands[0].Required)
	}

	// With cases: the spec lands on the bound command and changes the identity.
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`, `2|example.com/m/pkg|TestSub/Case`))
	if err == nil {
		t.Fatalf("binding to a second command that does not exist must be refused, got %q", out)
	}
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`, `cmd1|example.com/m/pkg|TestSandboxSkip`)); err == nil {
		t.Fatalf("a duplicate required case must be refused")
	}
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|Example/Pkg!|TestX`)); err == nil {
		t.Fatalf("an invalid package path must be refused")
	}
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestX/`)); err == nil {
		t.Fatalf("an invalid test name must be refused")
	}
	fake.mu.Lock()
	if len(fake.requests) != 1 {
		t.Fatalf("refused calls must not post requests: %d posted", len(fake.requests)-1)
	}
	fake.mu.Unlock()

	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`)); err != nil {
		t.Fatalf("invoke with case: %v", err)
	}
	fake.mu.Lock()
	withCase := fake.requests[len(fake.requests)-1]
	fake.mu.Unlock()
	if withCase.RequestID == legacy.RequestID {
		t.Fatalf("a required-case spec must change the request identity")
	}
	if len(withCase.Commands[0].Required) != 1 ||
		withCase.Commands[0].Required[0] != (protocol.PlatformVerifyGoCase{Package: "example.com/m/pkg", Test: "TestSandboxSkip"}) {
		t.Fatalf("required case not bound to the command: %+v", withCase.Commands[0].Required)
	}
	if len(withCase.Commands[0].Argv) != 3 || strings.Join(withCase.Commands[0].Argv, " ") != "go test ./..." {
		t.Fatalf("argv vector changed: %v", withCase.Commands[0].Argv)
	}
	// Identical arguments replay the identical request.
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`)); err != nil {
		t.Fatalf("replay: %v", err)
	}
	fake.mu.Lock()
	replay := fake.requests[len(fake.requests)-1]
	fake.mu.Unlock()
	if !withCase.Equal(replay) {
		t.Fatalf("an identical go_cases invocation is not an idempotent replay")
	}
	// A changed spec names a fresh request.
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`, `1|example.com/m/pkg|TestOther`)); err != nil {
		t.Fatalf("extended spec: %v", err)
	}
	fake.mu.Lock()
	extended := fake.requests[len(fake.requests)-1]
	fake.mu.Unlock()
	if extended.RequestID == withCase.RequestID {
		t.Fatalf("a changed required-case spec must name a new request")
	}
}

// Every required case with a real passed fact is shown per case in the tool
// result, the durable journal record and the Reviewer handoff — and the
// command's exit stays a separate fact.
func TestPlatformVerifyGoCasesPassedEvidence(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	fake.requestFn = pvGoPassAll(t, [][]protocol.PlatformVerifyGoCase{
		{{Package: "example.com/m/pkg", Test: "TestSandboxSkip"}}})
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","-run","TestSandboxSkip","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{
		"passed",
		"required case example.com/m/pkg/TestSandboxSkip on cmd1: passed",
		"exit 0",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	// Durable journal record.
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || len(recs[0].Commands) != 1 || len(recs[0].Commands[0].Cases) != 1 {
		t.Fatalf("journal record must carry the per-case facts: %+v", recs)
	}
	cc := recs[0].Commands[0].Cases[0]
	if cc.Package != "example.com/m/pkg" || cc.Test != "TestSandboxSkip" || cc.Outcome != protocol.PlatformVerifyPassed {
		t.Fatalf("journal case fact wrong: %+v", cc)
	}
	if recs[0].Commands[0].Outcome != protocol.PlatformVerifyPassed || recs[0].Commands[0].ExitCode == nil || *recs[0].Commands[0].ExitCode != 0 {
		t.Fatalf("journal command outcome wrong: %+v", recs[0].Commands[0])
	}
	// Reviewer handoff.
	notes := platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(pvWindow(tm)))
	if !strings.Contains(notes, "required_cases=[cmd1:example.com/m/pkg/TestSandboxSkip=passed]") {
		t.Fatalf("handoff missing the required-case fact:\n%s", notes)
	}
}

// An incomplete case stream keeps a zero-exit command whose every observed
// required case fact passed nonpassing: the bounded redacted incompleteness
// note is shown in the tool result, kept in the durable journal record and
// the Reviewer handoff, the effective state stays untested, and the
// recovery guidance covers the request even though no case is missing.
func TestPlatformVerifyGoCasesIncompleteAllFactsPass(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	const note = "case evidence stream incomplete: the stream ended mid-line"
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvGoTerminal(t, req, protocol.PlatformVerifyUntested, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
			zero := 0
			start, end := time.Now().Add(-time.Minute), time.Now()
			results[0].Outcome, results[0].ExitCode, results[0].StartedAt, results[0].EndedAt = protocol.PlatformVerifyPassed, &zero, start, end
			results[0].GoCases = []protocol.PlatformVerifyGoCaseResult{
				pvCaseFact("example.com/m/pkg", "TestSandboxSkip", protocol.PlatformVerifyPassed, ""),
			}
			results[0].GoCasesIncomplete = note
			return results
		})
	}
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","-run","TestSandboxSkip","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{
		"Platform verify untested",
		"required case example.com/m/pkg/TestSandboxSkip on cmd1: passed",
		"(exit 0)",
		"case evidence: " + note,
		"Case evidence stream incomplete on 1 command(s)",
		"keep the identical case set under a new scope",
		"nothing reruns automatically",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "verify passed") || strings.Contains(out, "Required case evidence incomplete (") {
		t.Fatalf("an incomplete stream must stay untested without a missing-case count:\n%s", out)
	}
	// The effective state derives untested from the passed facts plus the
	// incomplete marker, whatever the command exit says.
	fake.mu.Lock()
	req := fake.requests[len(fake.requests)-1]
	fake.mu.Unlock()
	results := []protocol.PlatformVerifyCommandResult{{
		Name: req.Commands[0].Name, Argv: req.Commands[0].Argv,
		Outcome: protocol.PlatformVerifyPassed, ExitCode: func() *int { z := 0; return &z }(),
		GoCases:           []protocol.PlatformVerifyGoCaseResult{pvCaseFact("example.com/m/pkg", "TestSandboxSkip", protocol.PlatformVerifyPassed, "")},
		GoCasesIncomplete: note,
	}}
	if got := protocol.PlatformVerifyEffectiveOutcome(req, results); got != protocol.PlatformVerifyUntested {
		t.Fatalf("effective outcome with passed facts over an incomplete stream must stay untested, got %q", got)
	}
	// The durable journal record keeps the note next to the outcome.
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || len(recs[0].Commands) != 1 || recs[0].Commands[0].Incomplete != note {
		t.Fatalf("journal record must carry the incompleteness note: %+v", recs)
	}
	// The Reviewer handoff shows the note next to the command outcome.
	notes := platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(pvWindow(tm)))
	if !strings.Contains(notes, "cmd1:passed (exit 0) (case evidence incomplete: "+note+")") {
		t.Fatalf("handoff missing the incompleteness note:\n%s", notes)
	}
}

// A zero-exit command with a failed, a skipped and an unreported required
// case never reads as passed: each item is shown with its own reason, the
// overall verdict follows the bound status, and the recovery note names how
// a Lead requests recovery without erasing prior records.
func TestPlatformVerifyGoCasesMixedZeroExit(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvGoTerminal(t, req, protocol.PlatformVerifyFailed, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
			zero := 0
			start, end := time.Now().Add(-time.Minute), time.Now()
			results[0].Outcome, results[0].ExitCode, results[0].StartedAt, results[0].EndedAt = protocol.PlatformVerifyPassed, &zero, start, end
			results[0].GoCases = []protocol.PlatformVerifyGoCaseResult{
				pvCaseFact("example.com/m/pkg", "TestMustPass", protocol.PlatformVerifyPassed, ""),
				pvCaseFact("example.com/m/pkg", "TestMustFail", protocol.PlatformVerifyFailed, "sandbox assertion: isolation unavailable"),
				pvCaseFact("example.com/m/pkg", "TestSkipped/Sub", protocol.PlatformVerifyUntested, "skipped: macOS sandbox denied"),
				// TestMustFailSecond is absent: no fact reported (old Runner).
			}
			return results
		})
	}
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestMustPass`,
		`1|example.com/m/pkg|TestMustFail`,
		`1|example.com/m/pkg|TestSkipped/Sub`,
		`1|example.com/m/pkg|TestMustFailSecond`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{
		"failed",
		"required case example.com/m/pkg/TestMustPass on cmd1: passed",
		"required case example.com/m/pkg/TestMustFail on cmd1: failed: sandbox assertion: isolation unavailable",
		"required case example.com/m/pkg/TestSkipped/Sub on cmd1: untested: skipped: macOS sandbox denied",
		"required case example.com/m/pkg/TestMustFailSecond on cmd1: no result: " + protocol.PlatformVerifyCaseNoFactCause,
		"(exit 0)",
		"Required case evidence incomplete (3 of 4",
		"list only the still-missing cases in go_cases",
		"restate a new scope",
		"nothing reruns automatically",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	// The durable record keeps all four facts, and the handoff shows them
	// with their causes.
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || len(recs[0].Commands[0].Cases) != 4 {
		t.Fatalf("journal record must keep every required case: %+v", recs)
	}
	notes := platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(pvWindow(tm)))
	for _, want := range []string{
		"cmd1:example.com/m/pkg/TestMustFail=failed(sandbox assertion: isolation unavailable)",
		"cmd1:example.com/m/pkg/TestSkipped/Sub=untested(skipped: macOS sandbox denied)",
		"cmd1:example.com/m/pkg/TestMustFailSecond=no result(" + protocol.PlatformVerifyCaseNoFactCause + ")",
	} {
		if !strings.Contains(notes, want) {
			t.Fatalf("handoff missing %q:\n%s", want, notes)
		}
	}
}

// An old Runner's receipt has no case facts at all: every required case is
// shown as no result with the bounded incomplete-evidence cause, the known
// execution facts stay, and the verdict is not promoted to passed.
func TestPlatformVerifyGoCasesOldReceiptNoFacts(t *testing.T) {
	_, sess, fake := pvFixture(t)
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		return pvGoTerminal(t, req, protocol.PlatformVerifyUntested, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
			results[0].Outcome, results[0].Cause = protocol.PlatformVerifyUntested, "receipt carried no case evidence"
			return results
		})
	}
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestSandboxSkip`))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	for _, want := range []string{
		"untested",
		"required case example.com/m/pkg/TestSandboxSkip on cmd1: no result: " + protocol.PlatformVerifyCaseNoFactCause,
		"Required case evidence incomplete (1 of 1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("report missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "verify passed") || strings.Contains(out, "verify failed") {
		t.Fatalf("a required case without any fact must never read as passed:\n%s", out)
	}
}

// Follow-up recovery: a subset of the still-missing cases under the same
// binding names a fresh request, and the prior record stays in the window.
func TestPlatformVerifyGoCasesRecoveryFollowUp(t *testing.T) {
	_, sess, fake := pvFixture(t)
	fake.requestFn = func(req protocol.PlatformVerifyRequest) protocol.PlatformVerifyStatus {
		if len(req.Commands[0].Required) == 1 {
			// The follow-up recovery request: its only required case now
			// carries a real passed fact.
			return pvGoTerminal(t, req, protocol.PlatformVerifyPassed, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
				zero := 0
				start, end := time.Now().Add(-time.Minute), time.Now()
				results[0].Outcome, results[0].ExitCode, results[0].StartedAt, results[0].EndedAt = protocol.PlatformVerifyPassed, &zero, start, end
				results[0].GoCases = []protocol.PlatformVerifyGoCaseResult{
					pvCaseFact("example.com/m/pkg", "TestB", protocol.PlatformVerifyPassed, ""),
				}
				return results
			})
		}
		return pvGoTerminal(t, req, protocol.PlatformVerifyUntested, func(results []protocol.PlatformVerifyCommandResult) []protocol.PlatformVerifyCommandResult {
			results[0].Outcome, results[0].Cause = protocol.PlatformVerifyUntested, "partial execution"
			// Only TestA reported (and passed); TestB has no fact.
			results[0].GoCases = []protocol.PlatformVerifyGoCaseResult{
				pvCaseFact("example.com/m/pkg", "TestA", protocol.PlatformVerifyPassed, ""),
			}
			return results
		})
	}
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestA`, `1|example.com/m/pkg|TestB`)); err != nil {
		t.Fatalf("initial invoke: %v", err)
	}
	fake.mu.Lock()
	first := fake.requests[0]
	fake.mu.Unlock()
	// Recovery: only the still-missing case, bound to the same command.
	if _, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`,
		`1|example.com/m/pkg|TestB`)); err != nil {
		t.Fatalf("recovery invoke: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	recovery := fake.requests[len(fake.requests)-1]
	if recovery.RequestID == first.RequestID {
		t.Fatalf("a subset recovery spec must name a fresh request, got %s", recovery.RequestID)
	}
	if len(recovery.Commands[0].Required) != 1 || recovery.Commands[0].Required[0].Test != "TestB" {
		t.Fatalf("recovery request must carry only the missing case: %+v", recovery.Commands[0].Required)
	}
	if !strings.EqualFold(recovery.Binding.Head, first.Binding.Head) || recovery.Binding.Base != first.Binding.Base {
		t.Fatalf("recovery must stay bound to the same candidate: %+v", recovery.Binding)
	}
}

// No silent disappearance: more required cases than the report budget
// renders are counted and stated explicitly, and the handoff names its
// own tail.
func TestPlatformVerifyGoCasesNoSilentClipping(t *testing.T) {
	tm, sess, fake, j := pvEvidenceFixture(t)
	args := make([]string, 0, protocol.PlatformVerifyMaxGoCases)
	for i := 0; i < protocol.PlatformVerifyMaxGoCases; i++ {
		args = append(args, fmt.Sprintf(`1|example.com/m/pkg|TestCase%02d`, i))
	}
	fake.requestFn = pvGoPassAll(t, [][]protocol.PlatformVerifyGoCase{mustRequired(t, args)})
	out, err := sess.invoke("cv_platform_verify", pvGoArgs(t, `[["go","test","./..."]]`, args...))
	if err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if !strings.Contains(out, "Required case lines omitted from this view to stay bounded") {
		t.Fatalf("omitted case lines must be stated, never silent:\n%s", out)
	}
	if !strings.Contains(out, "every required case above still counted") {
		t.Fatalf("the omission note must keep the accounting:\n%s", out)
	}
	// The durable journal record still carries all cases.
	recs := pvToolRecords(t, j)
	if len(recs) != 1 || len(recs[0].Commands[0].Cases) != protocol.PlatformVerifyMaxGoCases {
		t.Fatalf("journal must keep every case: got %d", len(recs[0].Commands[0].Cases))
	}
	notes := platformVerifyHandoffNotes(tm.recheckPlatformVerifyEvidence(pvWindow(tm)))
	if !strings.Contains(notes, fmt.Sprintf("+%d more required case(s) in the journal", protocol.PlatformVerifyMaxGoCases-platformVerifyHandoffCaseKeep)) {
		t.Fatalf("handoff tail must name the omitted count:\n%s", notes)
	}
}

// mustRequired derives the full required list from the same fixtures the
// args use, so the scripted receipt answers exactly what was requested.
func mustRequired(t *testing.T, args []string) []protocol.PlatformVerifyGoCase {
	t.Helper()
	var out []protocol.PlatformVerifyGoCase
	for _, a := range args {
		seg := strings.SplitN(a, "|", 3)
		out = append(out, protocol.PlatformVerifyGoCase{Package: seg[1], Test: seg[2]})
	}
	return out
}
