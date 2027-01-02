package protocol

// Required Go test-case contracts (#1190): the request spec participates in
// identity, the receipt carries per-case facts, and the acceptance verdict
// keeps failure dominance — missing, skipped or zero-matched required cases
// never promote a passing exit status to a pass.

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func caseFact(pkg, test, outcome, cause string) PlatformVerifyGoCaseResult {
	return PlatformVerifyGoCaseResult{Package: pkg, Test: test, Outcome: outcome, Cause: cause}
}

// casesRequestFixture extends the shared request fixture with two required
// Go cases on its second command.
func casesRequestFixture(t *testing.T) PlatformVerifyRequest {
	t.Helper()
	req := verifyTestRequestFixture(t)
	req.Commands[1].Required = []PlatformVerifyGoCase{
		{Package: "example.com/app/internal/core", Test: "TestSandbox"},
		{Package: "example.com/app/internal/core", Test: "TestSandbox/sub_case"},
	}
	return req
}

func casesReceiptFixture(t *testing.T, req PlatformVerifyRequest) PlatformVerifyReceipt {
	t.Helper()
	receipt := verifyTestReceipt(t, req)
	for i := range receipt.Commands {
		receipt.Commands[i].GoCases = make([]PlatformVerifyGoCaseResult, 0, len(req.Commands[i].Required))
		for _, want := range req.Commands[i].Required {
			receipt.Commands[i].GoCases = append(receipt.Commands[i].GoCases,
				caseFact(want.Package, want.Test, PlatformVerifyPassed, ""))
		}
	}
	return receipt
}

func ptrReceipt(r PlatformVerifyReceipt) *PlatformVerifyReceipt { return &r }

func TestPlatformVerifyGoCaseValidation(t *testing.T) {
	good := []PlatformVerifyGoCase{
		{Package: "example.com/app/internal/core", Test: "TestSandbox"},
		{Package: "example.com/app", Test: "TestSandbox/sub_case"},
		{Package: "std", Test: "TestÜnïcode_name"},
	}
	if err := validatePlatformVerifyGoCaseList(good); err != nil {
		t.Fatalf("valid cases rejected: %v", err)
	}
	bad := PlatformVerifyGoCase{Package: "/leading", Test: "TestX"}
	if err := bad.Validate(); err == nil {
		t.Fatal("leading-slash package must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: "a//b", Test: "TestX"}
	if err := bad.Validate(); err == nil {
		t.Fatal("empty path segment must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: "example.com/app", Test: ""}
	if err := bad.Validate(); err == nil {
		t.Fatal("empty test name must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: "example.com/app", Test: "Test X"}
	if err := bad.Validate(); err == nil {
		t.Fatal("space in test name must be rejected (frameworks report underscores)")
	}
	bad = PlatformVerifyGoCase{Package: "example.com/app", Test: "TestX/"}
	if err := bad.Validate(); err == nil {
		t.Fatal("empty subtest segment must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: "has space", Test: "TestX"}
	if err := bad.Validate(); err == nil {
		t.Fatal("space in package path must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: string(make([]byte, PlatformVerifyMaxGoPkgBytes+1)), Test: "TestX"}
	if err := bad.Validate(); err == nil {
		t.Fatal("oversized package path must be rejected")
	}
	bad = PlatformVerifyGoCase{Package: "example.com/app", Test: "TestX/" + string(make([]byte, PlatformVerifyMaxGoTestBytes))}
	if err := bad.Validate(); err == nil {
		t.Fatal("oversized test name must be rejected")
	}
	if err := validatePlatformVerifyGoCaseList([]PlatformVerifyGoCase{good[0], good[0]}); err == nil {
		t.Fatal("duplicate required case must be rejected")
	}
	many := make([]PlatformVerifyGoCase, PlatformVerifyMaxGoCases+1)
	for i := range many {
		many[i] = PlatformVerifyGoCase{Package: "p", Test: "TestX"}
	}
	if err := validatePlatformVerifyGoCaseList(many); err == nil {
		t.Fatal("unbounded case list must be rejected")
	}
	if err := validatePlatformVerifyGoCaseList(nil); err != nil {
		t.Fatalf("no required cases must validate: %v", err)
	}
}

func TestPlatformVerifyGoCaseFactValidation(t *testing.T) {
	fact := caseFact("example.com/app", "TestSandbox", PlatformVerifyPassed, "")
	if err := fact.Validate(); err != nil {
		t.Fatalf("valid passed fact rejected: %v", err)
	}
	fact = caseFact("example.com/app", "TestSandbox", PlatformVerifyPassed, "note")
	if err := fact.Validate(); err != nil {
		t.Fatalf("passed fact with a bounded note rejected: %v", err)
	}
	fact = caseFact("example.com/app", "TestSandbox", PlatformVerifyFailed, "")
	if err := fact.Validate(); err == nil {
		t.Fatal("failed fact without cause must be rejected")
	}
	fact = caseFact("example.com/app", "TestSandbox", PlatformVerifyUntested, "")
	if err := fact.Validate(); err == nil {
		t.Fatal("untested fact without cause must be rejected")
	}
	fact = caseFact("example.com/app", "TestSandbox", PlatformVerifyUntested,
		PlatformVerifyCaseEvidenceIncomplete+"evidence stream ended before the case")
	if err := fact.Validate(); err != nil {
		t.Fatalf("incomplete-evidence cause rejected: %v", err)
	}
	fact = caseFact("example.com/app", "TestSandbox", "skipped", "t.Skip")
	if err := fact.Validate(); err == nil {
		t.Fatal("unknown outcome spelling must be rejected")
	}
}

func TestPlatformVerifyRequiredCasesAreRequestIdentity(t *testing.T) {
	req := casesRequestFixture(t)
	if err := req.Validate(); err != nil {
		t.Fatalf("request with required cases rejected: %v", err)
	}
	replay := cloneVerifyRequest(req)
	if !req.Equal(replay) {
		t.Fatal("identical required cases must dedupe as an exact replay")
	}
	changed := cloneVerifyRequest(req)
	changed.Commands[1].Required = req.Commands[1].Required[:1]
	if req.Equal(changed) {
		t.Fatal("dropping a required case must break the RequestID replay equality")
	}
	changed = cloneVerifyRequest(req)
	changed.Commands[1].Required[0].Test = "TestSandbox/other_case"
	if req.Equal(changed) {
		t.Fatal("a changed subtest name must break the RequestID replay equality")
	}
	noCases := cloneVerifyRequest(req)
	noCases.Commands[1].Required = nil
	if req.Equal(noCases) {
		t.Fatal("a request without required cases must not equal the case-bearing request")
	}
	// The receipt fixture for the plain request stays byte-equal in shape to
	// the shared fixture: an absent required list changes nothing for old
	// requests and receipts.
	plain := verifyTestRequestFixture(t)
	if !plain.Equal(cloneVerifyRequest(plain)) {
		t.Fatal("plain request replay must stay equal")
	}
}

func TestPlatformVerifyReceiptCaseFactsValidate(t *testing.T) {
	req := casesRequestFixture(t)
	receipt := casesReceiptFixture(t, req)
	if err := receipt.ValidateFor(req, 1); err != nil {
		t.Fatalf("full-pass receipt with case facts rejected: %v", err)
	}
	// A fact for a case the request never required is a conflict.
	extra := casesReceiptFixture(t, req)
	extra.Commands[0].GoCases = []PlatformVerifyGoCaseResult{
		caseFact("example.com/app/other", "TestUnrelated", PlatformVerifyPassed, "")}
	if err := extra.ValidateFor(req, 1); err == nil {
		t.Fatal("case fact outside the required list must be rejected")
	}
	// Duplicate facts are a conflict even when both claim pass.
	dup := casesReceiptFixture(t, req)
	first := req.Commands[1].Required[0]
	dup.Commands[1].GoCases = append(dup.Commands[1].GoCases,
		caseFact(first.Package, first.Test, PlatformVerifyPassed, ""))
	if err := dup.Validate(); err == nil {
		t.Fatal("duplicate case facts must be rejected")
	}
	// A failed fact must name its cause.
	noCause := casesReceiptFixture(t, req)
	noCause.Commands[1].GoCases[0].Outcome = PlatformVerifyFailed
	noCause.Commands[1].GoCases[0].Cause = ""
	if err := noCause.Validate(); err == nil {
		t.Fatal("failed case fact without cause must be rejected")
	}
	// Absent case evidence keeps old receipts byte-compatible.
	old := verifyTestReceipt(t, verifyTestRequestFixture(t))
	if err := old.Validate(); err != nil {
		t.Fatalf("receipt without case facts rejected: %v", err)
	}
}

func TestPlatformVerifyEffectiveOutcomeFailureDominance(t *testing.T) {
	req := casesRequestFixture(t)

	// Every required case actually ran and passed: effective pass.
	receipt := casesReceiptFixture(t, req)
	if got := PlatformVerifyEffectiveOutcome(req, receipt.Commands); got != PlatformVerifyPassed {
		t.Fatalf("all-evidence pass derived %q", got)
	}

	// A required case failed while the command exited zero: failure dominates.
	caseFailed := casesReceiptFixture(t, req)
	caseFailed.Commands[1].GoCases[0] = caseFact(
		req.Commands[1].Required[0].Package, req.Commands[1].Required[0].Test,
		PlatformVerifyFailed, "sandbox assertion mismatch")
	if got := PlatformVerifyEffectiveOutcome(req, caseFailed.Commands); got != PlatformVerifyFailed {
		t.Fatalf("failing required case derived %q", got)
	}

	// A required case skipped or zero-matched is untested with its reason.
	skipped := casesReceiptFixture(t, req)
	skipped.Commands[1].GoCases[0] = caseFact(
		req.Commands[1].Required[0].Package, req.Commands[1].Required[0].Test,
		PlatformVerifyUntested, "skipped: isolation unavailable")
	if got := PlatformVerifyEffectiveOutcome(req, skipped.Commands); got != PlatformVerifyUntested {
		t.Fatalf("skipped required case derived %q", got)
	}

	// An older Runner reports no case facts at all: at best untested.
	old := verifyTestReceipt(t, req)
	if got := PlatformVerifyEffectiveOutcome(req, old.Commands); got != PlatformVerifyUntested {
		t.Fatalf("receipt without case facts derived %q", got)
	}

	// A failed command still dominates when its cases passed.
	knownFailure := casesReceiptFixture(t, req)
	knownFailure.Commands[0].Outcome = PlatformVerifyFailed
	knownFailure.Commands[0].ExitCode = verifyIntPtr(2)
	knownFailure.Commands[0].Cause = "build failed"
	knownFailure.Outcome = PlatformVerifyFailed
	if got := PlatformVerifyEffectiveOutcome(req, knownFailure.Commands); got != PlatformVerifyFailed {
		t.Fatalf("failed command derived %q", got)
	}

	// Requests without required cases derive exactly the execution outcome.
	plain := verifyTestRequestFixture(t)
	plainReceipt := verifyTestReceipt(t, plain)
	if got := PlatformVerifyEffectiveOutcome(plain, plainReceipt.Commands); got != PlatformVerifyPassed {
		t.Fatalf("plain request derived %q", got)
	}
	// Results that do not account for every command fail closed.
	if got := PlatformVerifyEffectiveOutcome(req, receipt.Commands[:1]); got != "" {
		t.Fatalf("truncated results derived %q, want empty", got)
	}
}

func TestPlatformVerifyNormalizeResultsKeepsKnownFacts(t *testing.T) {
	req := casesRequestFixture(t)

	// An old receipt with no case facts normalizes to complete, untested
	// per-case facts without touching the known execution facts.
	old := verifyTestReceipt(t, req)
	normalized := PlatformVerifyNormalizeResults(req, old.Commands)
	if normalized == nil {
		t.Fatal("normalization of a length-matching receipt returned nil")
	}
	if got := PlatformVerifyEffectiveOutcome(req, normalized); got != PlatformVerifyUntested {
		t.Fatalf("normalized old receipt derived %q", got)
	}
	for i := range normalized {
		if normalized[i].Outcome != old.Commands[i].Outcome ||
			normalized[i].ExitCode != nil && old.Commands[i].ExitCode != nil &&
				*normalized[i].ExitCode != *old.Commands[i].ExitCode {
			t.Fatalf("normalization altered command %d execution facts", i)
		}
		if len(normalized[i].GoCases) != len(req.Commands[i].Required) {
			t.Fatalf("command %d normalized to %d facts, want %d",
				i, len(normalized[i].GoCases), len(req.Commands[i].Required))
		}
		for j, fact := range normalized[i].GoCases {
			want := req.Commands[i].Required[j]
			if fact.Package != want.Package || fact.Test != want.Test ||
				fact.Outcome != PlatformVerifyUntested ||
				fact.Cause != PlatformVerifyCaseNoFactCause {
				t.Fatalf("command %d fact %d = %+v, want filled untested fact", i, j, fact)
			}
		}
	}

	// Partial facts are kept as-is; only the missing ones are filled.
	partial := casesReceiptFixture(t, req)
	partial.Commands[1].GoCases = partial.Commands[1].GoCases[:1]
	partial.Commands[1].GoCases[0].Outcome = PlatformVerifyFailed
	partial.Commands[1].GoCases[0].Cause = "assertion mismatch"
	normalized = PlatformVerifyNormalizeResults(req, partial.Commands)
	if len(normalized[1].GoCases) != 2 {
		t.Fatalf("partial receipt normalized to %d facts, want 2", len(normalized[1].GoCases))
	}
	if normalized[1].GoCases[0] != partial.Commands[1].GoCases[0] {
		t.Fatal("normalization must keep a reported fact exactly as reported")
	}
	if normalized[1].GoCases[1].Outcome != PlatformVerifyUntested ||
		normalized[1].GoCases[1].Cause != PlatformVerifyCaseNoFactCause {
		t.Fatalf("missing fact = %+v, want filled untested fact", normalized[1].GoCases[1])
	}
	// Known facts elsewhere stay untouched.
	if normalized[0].Outcome != partial.Commands[0].Outcome {
		t.Fatal("normalization must not alter a fully reported command")
	}

	// Normalization is deterministic, so an exact replay normalizes equally.
	again := PlatformVerifyNormalizeResults(req, normalized)
	for i := range again {
		if !again[i].Equal(normalized[i]) {
			t.Fatalf("double normalization differs at command %d", i)
		}
	}

	// Length mismatch fails closed.
	if got := PlatformVerifyNormalizeResults(req, old.Commands[:1]); got != nil {
		t.Fatal("normalization with truncated results must return nil")
	}
}

func TestPlatformVerifyStatusWithRequiredCases(t *testing.T) {
	req := casesRequestFixture(t)

	// A pass requires every required case to have actually run and passed.
	passed := PlatformVerifyStatus{
		Request: req, State: PlatformVerifyPassed,
		Deadline: req.Deadline(verifyTestTime()),
		Receipt:  ptrReceipt(casesReceiptFixture(t, req)), Attempt: 1,
		Applicable: true, UpdatedAt: verifyTestTime(),
	}
	if err := passed.Validate(); err != nil {
		t.Fatalf("full-evidence passed status rejected: %v", err)
	}

	// A passing exit status with a failed required case cannot be a passed
	// status: the state must be failed, mirroring the receipt the Runner
	// reports for the command.
	failedCase := casesReceiptFixture(t, req)
	failedCase.Outcome = PlatformVerifyFailed
	failedCase.Cause = "required case failed"
	failedCase.Commands[1].GoCases[0] = caseFact(
		req.Commands[1].Required[0].Package, req.Commands[1].Required[0].Test,
		PlatformVerifyFailed, "sandbox assertion mismatch")
	failedCase.Commands[1].Outcome = PlatformVerifyFailed
	failedCase.Commands[1].Cause = "required case failed"
	claimedPass := passed
	claimedPass.Receipt = ptrReceipt(failedCase)
	if err := claimedPass.Validate(); err == nil {
		t.Fatal("a passed status over a failed required case must be rejected")
	}
	stateFailed := claimedPass
	stateFailed.State = PlatformVerifyFailed
	if err := stateFailed.Validate(); err != nil {
		t.Fatalf("failed status over a failed required case rejected: %v", err)
	}

	// An old receipt without case facts stays readable as a terminal
	// non-pass: known results kept, nothing promoted to passed.
	old := verifyTestReceipt(t, req)
	oldStatus := PlatformVerifyStatus{
		Request: req, State: PlatformVerifyUntested,
		Deadline: req.Deadline(verifyTestTime()),
		Receipt:  ptrReceipt(old), Attempt: 1,
		Reason:     "receipt carried no case evidence",
		Applicable: true, UpdatedAt: verifyTestTime(),
	}
	if err := oldStatus.Validate(); err != nil {
		t.Fatalf("old receipt as terminal non-pass rejected: %v", err)
	}
	oldStatus.State = PlatformVerifyPassed
	if err := oldStatus.Validate(); err == nil {
		t.Fatal("an old receipt without case facts must not support a passed status")
	}
}

func TestPlatformVerifyNormalizeThenStatusRoundTrip(t *testing.T) {
	// The Server path for an old receipt: normalize the known facts, then
	// persist the terminal non-pass with complete per-case visibility.
	req := casesRequestFixture(t)
	old := verifyTestReceipt(t, req)
	normalized := old
	normalized.Commands = PlatformVerifyNormalizeResults(req, old.Commands)
	status := PlatformVerifyStatus{
		Request: req, State: PlatformVerifyUntested,
		Deadline: req.Deadline(verifyTestTime()),
		Receipt:  &normalized, Attempt: 1,
		Applicable: true, UpdatedAt: verifyTestTime(),
	}
	if err := status.Validate(); err != nil {
		t.Fatalf("normalized old receipt status rejected: %v", err)
	}
	for _, fact := range status.Receipt.Commands[1].GoCases {
		if fact.Outcome != PlatformVerifyUntested || fact.Cause == "" {
			t.Fatalf("review sees incomplete case fact %+v, want untested with reason", fact)
		}
	}
}

// The GoCasesIncomplete note (#1190): a command whose case evidence stream
// was known to be incomplete stays at best untested even when every named
// case reports pass, proven failures still dominate, the note is bounded
// text, and an exact replay of the receipt normalizes to an equal record.
func TestPlatformVerifyGoCasesIncompleteNote(t *testing.T) {
	req := casesRequestFixture(t)

	// A passed command with accepted case facts plus the note: at best
	// untested — the apparent all-pass is not accepted.
	marked := casesReceiptFixture(t, req)
	marked.Commands[1].GoCasesIncomplete = "case evidence stream incomplete: 2 unparseable lines"
	if err := marked.Validate(); err != nil {
		t.Fatalf("valid incomplete note rejected: %v", err)
	}
	if got := PlatformVerifyEffectiveOutcome(req, marked.Commands); got != PlatformVerifyUntested {
		t.Fatalf("marked all-pass derived %q, want untested", got)
	}
	// The receipt outcome itself still derives from the command results
	// alone; the note shapes acceptance, not the execution outcome.
	if got := PlatformVerifyOutcome(marked.Commands); got != PlatformVerifyPassed {
		t.Fatalf("marked command outcome derived %q, want passed", got)
	}

	// A proven failed case still dominates the note.
	failed := casesReceiptFixture(t, req)
	failed.Commands[1].GoCases[0] = caseFact(
		req.Commands[1].Required[0].Package, req.Commands[1].Required[0].Test,
		PlatformVerifyFailed, "sandbox assertion mismatch")
	failed.Commands[1].GoCasesIncomplete = "case evidence stream incomplete: the stream ended mid-line"
	if got := PlatformVerifyEffectiveOutcome(req, failed.Commands); got != PlatformVerifyFailed {
		t.Fatalf("marked failed case derived %q, want failed", got)
	}

	// The note is bounded single-line text.
	tooLong := casesReceiptFixture(t, req)
	tooLong.Commands[1].GoCasesIncomplete = strings.Repeat("x", PlatformVerifyMaxCauseRunes+1)
	if err := tooLong.Validate(); err == nil {
		t.Fatal("overbound incomplete note must be rejected")
	}
	control := casesReceiptFixture(t, req)
	control.Commands[1].GoCasesIncomplete = "incomplete\nevidence"
	if err := control.Validate(); err == nil {
		t.Fatal("multi-line incomplete note must be rejected")
	}
	absent := casesReceiptFixture(t, req)
	absent.Commands[1].GoCasesIncomplete = ""
	if err := absent.Validate(); err != nil {
		t.Fatalf("receipt without the note rejected: %v", err)
	}

	// Replay equality: an exact replay carrying the note is Equal, and
	// normalization preserves the note deterministically.
	if !marked.Commands[1].Equal(marked.Commands[1]) {
		t.Fatal("a result is not equal to itself")
	}
	normalized := PlatformVerifyNormalizeResults(req, marked.Commands)
	if normalized == nil {
		t.Fatal("normalization of a length-matching receipt returned nil")
	}
	if !slices.EqualFunc(normalized, marked.Commands, func(a, b PlatformVerifyCommandResult) bool { return a.Equal(b) }) {
		t.Fatal("normalization dropped or changed the incomplete note")
	}
	again := PlatformVerifyNormalizeResults(req, normalized)
	if !slices.EqualFunc(again, normalized, func(a, b PlatformVerifyCommandResult) bool { return a.Equal(b) }) {
		t.Fatal("normalization is not deterministic for the incomplete note")
	}
	if got := PlatformVerifyEffectiveOutcome(req, normalized); got != PlatformVerifyUntested {
		t.Fatalf("normalized marked receipt derived %q, want untested", got)
	}

	// The wire field keeps old receipts byte-compatible.
	wire, err := json.Marshal(absent.Commands[1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), "go_cases_incomplete") {
		t.Fatalf("absent note leaked to the wire: %s", wire)
	}
	var round PlatformVerifyCommandResult
	if err := json.Unmarshal([]byte(`{"name":"n","outcome":"passed","go_cases_incomplete":"case evidence stream incomplete: x"}`), &round); err != nil {
		t.Fatal(err)
	}
	if round.GoCasesIncomplete != "case evidence stream incomplete: x" {
		t.Fatalf("wire field did not round-trip: %+v", round)
	}
}
