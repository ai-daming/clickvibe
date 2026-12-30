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

// A valid 64-hex shared token matches the 48-hex claim run inside it. The
// explicit secret must be redacted BEFORE the claim-shaped pattern runs,
// or the first 48 characters become [claim] and the final 16 characters
// leak into history, logs and wait diagnostics (#1110). Both bounded
// renderers share the one sanitization line.
func TestExecutionDiagnosticRedactsHexTokenBeforeClaimShape(t *testing.T) {
	token := strings.Repeat("0123456789abcdef", 4) // 64 lowercase hex, a valid shared token
	prefix, suffix := token[:48], token[48:]
	claim := strings.Repeat("cd", 24) // an unrecognized 48-hex claim key
	unlabeled := "read failed with " + token + ": context deadline exceeded"
	withClaim := "claim " + claim + " path /runtime/" + strings.Repeat("ab", 24) + "/wt"
	text := unlabeled + "\n" + withClaim + " " + strings.Repeat("padding ", 60) + "root cause"

	summary := ExecutionDiagnosticSummary(text, 380, token)
	// ExecutionDiagnosticText keeps 400 runes of the tail; keep the token
	// inside that window so the assertion covers the text renderer too.
	short := ExecutionDiagnosticText(unlabeled, token)
	for name, got := range map[string]string{"summary": summary, "text": short} {
		if strings.Contains(got, token) || strings.Contains(got, prefix) || strings.Contains(got, suffix) {
			t.Fatalf("%s leaked the hex token or a fragment: %q", name, got)
		}
		if !strings.Contains(got, "[redacted]") || !strings.Contains(got, "context deadline exceeded") {
			t.Fatalf("%s must redact the token in place and keep the cause: %q", name, got)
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
	// Claim-shaped paths and keys that are not a configured secret keep
	// their own [claim] masking; the claim path never survives.
	if got := ExecutionDiagnosticSummary(withClaim, 380, token); !strings.Contains(got, "[claim]") ||
		strings.Contains(got, claim) || strings.Contains(got, strings.Repeat("ab", 24)) {
		t.Fatalf("unrecognized claim shapes must still become [claim]: %q", got)
	}
	// The labeled credential pattern still redacts a labeled 64-hex token,
	// and the token inside an Authorization header cannot leave a fragment.
	if got := ExecutionDiagnosticText("Authorization: Bearer "+token+" tail", token); strings.Contains(got, suffix) ||
		!strings.Contains(got, "[redacted]") || !strings.HasSuffix(got, "tail") {
		t.Fatalf("labeled hex token must redact completely: %q", got)
	}
}
