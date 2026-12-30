package protocol

import (
	"strings"
	"testing"
)

func TestExecutionDiagnosticSummaryRedactsAndKeepsBothEnds(t *testing.T) {
	claim := strings.Repeat("ab", 24)
	runtime := "/var/lib/clickvibe/runtime/" + claim
	server := "https://runner.example:8443"
	token := "tok-diagnostic-merge-secret"
	secret := "sk-diagnostic-tail-secret"
	text := "phase model-call: " + runtime + " " + server + " " + claim + " " + token + "\n" +
		strings.Repeat("padding ", 80) +
		"Authorization: Bearer " + secret + " workspace routing discovery timed out"

	got := ExecutionDiagnosticSummary(text, 389, runtime, server, claim, token)
	if n := len([]rune(got)); n > 389 {
		t.Fatalf("summary must stay within its bound, got %d runes: %q", n, got)
	}
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("summary must stay single-line: %q", got)
	}
	for _, want := range []string{"phase model-call:", "workspace routing discovery timed out"} {
		if !strings.Contains(got, want) {
			t.Fatalf("summary lost %q: %q", want, got)
		}
	}
	for _, forbidden := range []string{runtime, server, claim, token, secret} {
		if strings.Contains(got, forbidden) {
			t.Fatalf("summary leaked %q: %q", forbidden, got)
		}
	}
	if got := ExecutionDiagnosticSummary("short reason", 389, token); got != "short reason" {
		t.Fatalf("short summary changed: %q", got)
	}
}

// The shared helper keeps its generic claim-first masking, so an exact
// configured credential that itself contains a 48-hex run (a valid 64-hex
// shared token) must be redacted by the caller BEFORE the helper sees any
// text — the same order as the node send boundary's cleanFailure (#1110).
// These tests pin that caller contract for both bounded renderers: a
// caller that pre-redacts the hex token never leaks a fragment, while
// generic claim-shaped paths and keys that no caller covered keep their
// own [claim] masking.
func TestExecutionDiagnosticCallerPreRedactsHexTokenBeforeClaimShape(t *testing.T) {
	token := strings.Repeat("0123456789abcdef", 4) // 64 lowercase hex, a valid shared token
	prefix, suffix := token[:48], token[48:]
	claim := strings.Repeat("cd", 24) // an unrecognized 48-hex claim key
	cause := "read failed with " + token + ": context deadline exceeded"
	withClaim := "claim " + claim + " path /runtime/" + strings.Repeat("ab", 24) + "/wt"
	// The caller pre-redacts the exact secret first, like the node send
	// boundary does, then hands the text to the shared helper.
	preRedacted := strings.ReplaceAll(cause, token, "[redacted]")
	text := preRedacted + "\n" + withClaim + " " + strings.Repeat("padding ", 60) + "root cause"

	summary := ExecutionDiagnosticSummary(text, 380, claim)
	// ExecutionDiagnosticText keeps 400 runes of the tail; keep the cause
	// inside that window so the assertion covers the text renderer too.
	short := ExecutionDiagnosticText(preRedacted)
	for name, got := range map[string]string{"summary": summary, "text": short} {
		if strings.Contains(got, token) || strings.Contains(got, prefix) || strings.Contains(got, suffix) {
			t.Fatalf("%s leaked the hex token or a fragment: %q", name, got)
		}
		if !strings.Contains(got, "[redacted]") || !strings.Contains(got, "context deadline exceeded") {
			t.Fatalf("%s must keep the caller's pre-redaction and the cause: %q", name, got)
		}
		if strings.ContainsAny(got, "\r\n") {
			t.Fatalf("%s must stay single-line: %q", name, got)
		}
	}
	if n := len([]rune(summary)); n > 380 {
		t.Fatalf("summary must stay within its bound, got %d runes: %q", n, summary)
	}
	if !strings.HasSuffix(summary, "root cause") {
		t.Fatalf("summary must keep the real cause tail: %q", summary)
	}
	// Claim-shaped paths and keys that the caller did not cover keep their
	// own generic [claim] masking; the claim path never survives.
	if got := ExecutionDiagnosticSummary(text, 380, claim); !strings.Contains(got, "[claim]") ||
		strings.Contains(got, claim) || strings.Contains(got, strings.Repeat("ab", 24)) {
		t.Fatalf("unrecognized claim shapes must still become [claim]: %q", got)
	}
}
