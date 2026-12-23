package protocol

import (
	"strings"
	"testing"
	"time"
)

// codexMixedFailureLog reproduces the #643/#668 shape: an echoed task/issue
// prompt full of misleading failure words, four nonfatal system-skill install
// warnings carrying "Operation not permitted", reconnect / HTTPS transport
// progress lines and the terminal routing timeout at the very end.
func codexMixedFailureLog(terminal string) string {
	prompt := strings.Repeat("工单正文：检查权限、计费和重连路径；附注 permission denied / invalid api key / HTTP 401 / billing_hard_limit_reached / rate limit exceeded。\n", 40)
	warnings := strings.Repeat("2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill \"clickvibe\" failed: Operation not permitted (os error 1)\n", 4)
	reconnect := "2026-12-23T07:10:02Z WARN codex_core::client: stream error: connection reset by peer; reconnecting in 1s (attempt 1/5)\n" +
		"2026-12-23T07:10:03Z INFO codex_core::transport: switching to HTTPS transport\n" +
		"Reconnecting... 2/5\n"
	return prompt + warnings + reconnect + terminal + "\n"
}

func TestClassifyCodexMixedLogUsesTerminalExitEvidence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)
	mixed := codexMixedFailureLog("ERROR: workspace routing discovery timed out")

	f := ClassifyModelFailure([]string{"/usr/local/bin/codex", "exec", "-"}, mixed, now)
	if f.Provider != "openai" || f.Kind != ModelFailureTransient {
		t.Fatalf("mixed codex log classified %+v, want openai/transient", f)
	}
	if !f.ShouldFailover() || !f.Waitable() {
		t.Fatalf("routing timeout must fail over and be waitable: %+v", f)
	}

	ev := SelectModelFailureEvidence([]string{"codex"}, mixed)
	if !strings.Contains(ev, "workspace routing discovery timed out") {
		t.Fatalf("selected evidence lost the terminal timeout: %q", ev)
	}
	for _, unwanted := range []string{"codex_skills_extension", "Operation not permitted", "reconnecting", "工单正文", "billing_hard_limit_reached"} {
		if strings.Contains(ev, unwanted) {
			t.Fatalf("selected evidence kept %q: %q", unwanted, ev)
		}
	}
}

// TestClassifyCodexProgressLineCarryingErrorKeepsTheError: reconnect
// padding and the real terminal error can share one line; dropping the
// line wholesale would hide the actual exit cause and the rate-limit
// classification.
func TestClassifyCodexProgressLineCarryingErrorKeepsTheError(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)
	text := "ISSUE806-SWITCH-BODY\n" +
		"Authorization: Bearer sk-testsecretvalue0123456789\n" +
		strings.Repeat("reconnect padding ", 20) +
		"API Error: 429 Too Many Requests: rate limit exceeded"
	f := ClassifyModelFailure([]string{"codex", "exec", "-"}, text, now)
	if f.Kind != ModelFailureRateLimit {
		t.Fatalf("mixed progress+error line classified %+v, want rate limit", f)
	}
	ev := SelectModelFailureEvidence([]string{"codex"}, text)
	if !strings.Contains(ev, "429 Too Many Requests") {
		t.Fatalf("selected evidence lost the shared-line error: %q", ev)
	}
}

func TestClassifyCodexStandaloneTimeoutStillTransient(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)
	for _, text := range []string{
		"ERROR: workspace routing discovery timed out",
		"workspace routing discovery timed out",
	} {
		f := ClassifyModelFailure([]string{"codex", "exec", "-"}, text, now)
		if f.Kind != ModelFailureTransient || !f.Waitable() {
			t.Fatalf("%q classified %+v, want waitable transient", text, f)
		}
	}
}

func TestClassifyCodexEchoedTaskCannotDecideClassification(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)

	t.Run("refusal wording in echoed prompt before timeout", func(t *testing.T) {
		t.Parallel()
		// The prompt echo ends immediately before the terminal error; the
		// echoed denial must not win over the real timeout.
		text := "user\nFix the issue involving permission denied and HTTP 401.\nERROR: permission denied\nthe task echo ends here\n\nERROR: workspace routing discovery timed out\n"
		f := ClassifyModelFailure([]string{"codex"}, text, now)
		if f.Kind != ModelFailureTransient || !f.Waitable() {
			t.Fatalf("got %+v, want transient from terminal timeout", f)
		}
	})

	t.Run("timeout wording in echoed prompt before real refusal", func(t *testing.T) {
		t.Parallel()
		text := "user\nExplain workspace routing discovery timed out and HTTP 429.\nERROR: workspace routing discovery timed out\n\nERROR: HTTP 401 Unauthorized\n"
		f := ClassifyModelFailure([]string{"codex"}, text, now)
		if f.Kind != ModelFailurePermanent || f.Waitable() || f.ShouldFailover() {
			t.Fatalf("got %+v, want permanent from terminal auth refusal", f)
		}
	})
}

func TestClassifyCodexRealRefusalAfterEarlierTimeoutAndReconnect(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)
	prefix := strings.Repeat("工单正文 mentions permission denied and invalid api key but is only echoed.\n", 10) +
		"2026-12-23T07:10:01Z WARN codex_skills_extension: install system skill failed: Operation not permitted\n" +
		"2026-12-23T07:10:02Z ERROR codex_core::client: stream error: connection reset; retrying (attempt 1/5)\n" +
		"ERROR: workspace routing discovery timed out\n"

	cases := []struct {
		name     string
		terminal string
		want     ModelFailureKind
		waitable bool
		failover bool
	}{
		{"permission refusal", "ERROR: permission denied", ModelFailurePermanent, false, false},
		{"auth refusal", "ERROR: HTTP 401 Unauthorized", ModelFailurePermanent, false, false},
		{"validation refusal", "2026-12-23T07:10:02Z ERROR codex_api: request failed: HTTP 422 invalid_request_error", ModelFailurePermanent, false, false},
		{"billing refusal", "ERROR: billing_hard_limit_reached", ModelFailureBilling, false, true},
		{"http 402 billing", "ERROR: HTTP 402 Payment Required", ModelFailureBilling, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := ClassifyModelFailure([]string{"codex"}, prefix+tc.terminal+"\n", now)
			if f.Kind != tc.want || f.Waitable() != tc.waitable || f.ShouldFailover() != tc.failover {
				t.Fatalf("got %+v, want kind=%q waitable=%v failover=%v", f, tc.want, tc.waitable, tc.failover)
			}
		})
	}
}

func TestSelectModelFailureEvidenceLeavesOtherCLIsUnchanged(t *testing.T) {
	t.Parallel()
	text := "codex_skills_extension: Operation not permitted\nERROR: workspace routing discovery timed out\n"
	for _, argv := range [][]string{{"claude", "-p"}, {"pi"}, {"custom", "--provider", "openai"}} {
		if got := SelectModelFailureEvidence(argv, text); got != text {
			t.Fatalf("%v: selection changed non-codex text: %q", argv, got)
		}
	}
}

// TestCodexOverlayProseKeywordLinesNeverAnchor covers the follow-up overlay
// round: a wrapper `exit status 1` prefix plus echoed task lines that merely
// mention failure keywords must not manufacture an anchor or trim real
// evidence; only explicit error frames decide.
func TestCodexOverlayProseKeywordLinesNeverAnchor(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 23, 7, 11, 0, 0, time.UTC)

	// Only the trailing skill-warning noise is dropped; the echoed prose
	// lines stay in the text but never anchor or trim real evidence, and the
	// CLI path (team) removes them with the known stdin.
	overlay := "exit status 1\nuser\nPlease investigate workspace routing discovery timed out\nWARN codex_skills_extension: Operation not permitted\n"
	wantOverlay := "exit status 1\nuser\nPlease investigate workspace routing discovery timed out"
	if got := SelectModelFailureEvidence([]string{"codex", "exec"}, overlay); got != wantOverlay {
		t.Fatalf("overlay evidence = %q, want %q", got, wantOverlay)
	}

	billingEcho := "exit status 1\nuser\nPlease investigate billing_hard_limit_reached\nunrecognized command format\n"
	if got := SelectModelFailureEvidence([]string{"codex", "exec"}, billingEcho); got != "exit status 1\nuser\nPlease investigate billing_hard_limit_reached\nunrecognized command format" {
		t.Fatalf("billing echo evidence changed without an error frame: %q", got)
	}

	// With no error frame the selector only drops noise records; a bare
	// timeout line among noise still carries its wording to the classifier.
	noisyBare := "WARN codex_skills_extension: Operation not permitted\nworkspace routing discovery timed out\n"
	if got := SelectModelFailureEvidence([]string{"codex"}, noisyBare); got != "workspace routing discovery timed out" {
		t.Fatalf("noise-filtered bare timeout changed: %q", got)
	}
	if f := ClassifyModelFailure([]string{"codex"}, noisyBare, now); f.Kind != ModelFailureTransient || !f.Waitable() {
		t.Fatalf("bare timeout beside noise classified %+v, want waitable transient", f)
	}

	// A real terminal frame still wins over surrounding prose keywords.
	mixed := "user\nPlease investigate billing_hard_limit_reached\nERROR: workspace routing discovery timed out\n"
	if f := ClassifyModelFailure([]string{"codex"}, mixed, now); f.Kind != ModelFailureTransient || !f.Waitable() {
		t.Fatalf("echo before a real timeout frame classified %+v, want waitable transient", f)
	}
}
