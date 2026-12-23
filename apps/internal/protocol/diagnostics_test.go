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
