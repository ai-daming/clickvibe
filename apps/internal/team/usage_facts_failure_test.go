package team

// Regression tests for the #645 blocker: failed claude requests on the
// Team side must keep the same shape semantics as Intake. An empty usage
// object reports nothing verifiable (missing, never a real zero), a
// failure result with no usage object is a missing report that still
// produces a fact, and explicit zeros or real usage on a failed request
// keep their reported values. The terminal record of the same request is
// never emitted as a second fact.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func spoolClaudeStdout(t *testing.T, stdout string) ([]usage.Fact, usageCounts) {
	t.Helper()
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, t.TempDir()), []byte(stdout)); err != nil && !strings.Contains(err.Error(), "expected-missing") {
		t.Fatal(err)
	}
	facts, counts, _ := requireFact(t, spool)
	return facts, counts
}

// An API-error result line carrying an empty usage object reports nothing
// verifiable: the fact stays a missing report, never a real zero.
func TestUsageFactsClaudeFailureEmptyUsageObjectIsMissing(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: 500","session_id":"sess-empty","usage":{},"total_cost_usd":0}`,
	}, "\n") + "\n"
	facts, counts := spoolClaudeStdout(t, stdout)
	if len(facts) != 1 || counts.Requests != 1 || counts.Missing != 1 || counts.TrueZero != 0 || counts.Reported != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.State() != usage.StateMissing || string(f.RawUsage) != "{}" || f.InputTokens != nil {
		t.Fatalf("empty usage object must stay missing with its raw report kept: %+v state=%s raw=%s", f, f.State(), f.RawUsage)
	}
	if f.IsError == nil || !*f.IsError || f.ErrorKind != "error_during_execution" {
		t.Fatalf("failure facts lost: %+v", f)
	}
	if f.Origin != usage.OriginTerminal {
		t.Fatalf("origin = %+v", f)
	}
}

// A failure result with no usage object at all still proves the request
// ran: it produces a missing-report fact, not silence.
func TestUsageFactsClaudeFailureWithoutUsageIsMissingReport(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"API Error: overloaded","session_id":"sess-nousage"}`,
	}, "\n") + "\n"
	facts, counts := spoolClaudeStdout(t, stdout)
	if len(facts) != 1 || counts.Requests != 1 || counts.Missing != 1 {
		t.Fatalf("no-usage failure must be a missing report: facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.State() != usage.StateMissing || len(f.RawUsage) != 0 {
		t.Fatalf("fact = %+v state=%s", f, f.State())
	}
	if f.IsError == nil || !*f.IsError || f.ErrorKind != "error_during_execution" {
		t.Fatalf("failure facts lost: %+v", f)
	}
	if n := usage.MissingReports(facts); n != 1 {
		t.Fatalf("MissingReports = %d", n)
	}
}

// Explicit zeros on a failed request are a real zero: the provider
// reported zero usage, which is never reinterpreted as missing.
func TestUsageFactsClaudeFailureExplicitZeroStaysTrueZero(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"429","session_id":"sess-zero","usage":{"input_tokens":0,"output_tokens":0}}`,
	}, "\n") + "\n"
	facts, counts := spoolClaudeStdout(t, stdout)
	if len(facts) != 1 || counts.TrueZero != 1 || counts.Missing != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.State() != usage.StateTrueZero || len(f.RawUsage) == 0 {
		t.Fatalf("explicit zero must stay true-zero: %+v state=%s", f, f.State())
	}
	if f.InputTokens == nil || *f.InputTokens != 0 || f.OutputTokens == nil || *f.OutputTokens != 0 {
		t.Fatalf("zero items = %+v", f)
	}
}

// Real usage on a failed request is reported usage: the failure does not
// erase the tokens the provider billed.
func TestUsageFactsClaudeFailureWithUsageStaysReported(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		`{"type":"result","subtype":"error_max_output_tokens","is_error":true,"result":"truncated","session_id":"sess-billed","usage":{"input_tokens":55,"output_tokens":6}}`,
	}, "\n") + "\n"
	facts, counts := spoolClaudeStdout(t, stdout)
	if len(facts) != 1 || counts.Reported != 1 || counts.Missing != 0 || counts.TrueZero != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	f := facts[0]
	if f.State() != usage.StateReported || f.InputTokens == nil || *f.InputTokens != 55 || f.OutputTokens == nil || *f.OutputTokens != 6 {
		t.Fatalf("fact = %+v", f)
	}
	if f.IsError == nil || !*f.IsError {
		t.Fatalf("failure flag lost: %+v", f)
	}
}

// The same request's per-request record stays authoritative: with
// transcript requests observed, the terminal result line produces no
// second fact even when it carries a bare empty usage object.
func TestUsageFactsClaudeTerminalNotDuplicatedOverRequests(t *testing.T) {
	t.Parallel()
	stdout := strings.Join([]string{
		`{"type":"assistant","message":{"id":"msg_d","role":"assistant","model":"glm-test","usage":{"input_tokens":9,"output_tokens":1}},"sessionId":"sess-dup","timestamp":"2026-12-22T00:00:01Z"}`,
		`{"type":"result","subtype":"success","is_error":false,"session_id":"sess-dup","usage":{}}`,
	}, "\n") + "\n"
	facts, counts := spoolClaudeStdout(t, stdout)
	if len(facts) != 1 || counts.Requests != 1 || counts.Reported != 1 {
		t.Fatalf("terminal summary must not double count: facts = %+v counts = %+v", facts, counts)
	}
	if facts[0].Origin != usage.OriginStream || facts[0].InputTokens == nil || *facts[0].InputTokens != 9 {
		t.Fatalf("per-request record lost: %+v", facts[0])
	}
}

// The empty-usage normalization applies to per-request assistant rows
// too: an assistant line with "usage":{} is a missing report, not zero.
func TestUsageFactsClaudeAssistantEmptyUsageObjectIsMissing(t *testing.T) {
	t.Parallel()
	fixture := strings.Join([]string{
		`{"type":"assistant","message":{"id":"msg_e","role":"assistant","model":"glm-test","usage":{}},"sessionId":"sess-aempty","timestamp":"2026-12-22T00:00:01Z"}`,
	}, "\n") + "\n"
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "projects", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "projects", "a", "sess.jsonl"), []byte(fixture), 0o600); err != nil {
		t.Fatal(err)
	}
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"claude", "-p"}, state), nil); err != nil {
		t.Fatal(err)
	}
	facts, counts, _ := requireFact(t, spool)
	if len(facts) != 1 || counts.Requests != 1 || counts.Missing != 1 || counts.TrueZero != 0 {
		t.Fatalf("facts = %+v counts = %+v", facts, counts)
	}
	if facts[0].State() != usage.StateMissing || string(facts[0].RawUsage) != "{}" {
		t.Fatalf("assistant empty usage must stay missing with its raw report kept: %+v raw=%s", facts[0], facts[0].RawUsage)
	}
}
