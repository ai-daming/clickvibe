package audit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// fakeAuditGH installs a fake gh earlier on PATH so audit tests traverse the
// real GitHub CLI adapter without touching the network. Scripts must only
// use shell builtins plus `exec` so the killed child leaves no orphans.
func fakeAuditGH(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func ghCallCount(t *testing.T, counter string) int {
	t.Helper()
	raw, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read gh call counter: %v", err)
	}
	return strings.Count(strings.TrimSpace(string(raw)), "\n") + 1
}

// clippedReplyFixture returns a task reply long enough that a gh stderr
// quoting it verbatim is clipped by the CLI adapter's bound, leaving the
// fragment as the only survivor — the exact shape the reconcile probe
// demonstrated can escape a verbatim-only redactor.
func clippedReplyFixture(task *store.Task) error {
	const fragment = "confidential reply fragment opens the message"
	task.ReplyText = fragment + " " + strings.Repeat("and the sentence continues privately ", 20) + "end"
	return nil
}

// TestReconcileAuditWithholdsClippedCLIDiagnostic walks the real path: a gh
// failure whose stderr quotes a private reply, clipped by the adapter's
// bound, flowing into the reconcile audit POST. The public body must fail
// closed to the safe source/status diagnosis — the verbatim redactor cannot
// prove coverage of a truncated prefix — while the local error keeps its
// bounded shape for daemon-side diagnostics.
func TestReconcileAuditWithholdsClippedCLIDiagnostic(t *testing.T) {
	ctx, db, task := fixture(t, clippedReplyFixture)
	const fragment = "confidential reply fragment"
	repo := testRepoConfig(false)
	fakeAuditGH(t, `printf 'gh: invalid input: %s\n' "$PRIVATE_REPLY" >&2
exit 1
`)
	t.Setenv("PRIVATE_REPLY", task.ReplyText)

	_, cause := github.New(nil).GetPR(ctx, repo, 7)
	if cause == nil || !strings.Contains(cause.Error(), "invalid input") ||
		!strings.Contains(cause.Error(), "...") || strings.Contains(cause.Error(), task.ReplyText) {
		t.Fatal("fixture did not traverse the real GitHub CLI error truncation")
	}

	paused := openReconcileAttention(t, db, ctx, task, "review failed")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, repo, paused, paused.Revision, "review", cause)
	if host.posts() != 1 {
		t.Fatalf("posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, fragment) || strings.Contains(body, "privately") {
		t.Fatalf("public reconcile body leaked a clipped stderr fragment:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1:") || !strings.Contains(body, withholdMarker) {
		t.Fatalf("reconcile body lost the safe clipped diagnosis:\n%s", body)
	}
}

// TestPublicSurfacesWithholdLegacyClippedCLIDiagnostics covers diagnostics
// stored before the fail-closed boundary existed: the stable shape ("GitHub
// CLI exited with status N: <240 runes>..."), including fmt-wrapped and
// log-folded variants, must withhold at both public boundaries — HITL
// prompt substitute and publisher warning.
func TestPublicSurfacesWithholdLegacyClippedCLIDiagnostics(t *testing.T) {
	const reply = "private steering context never published in prompts"
	legacy := "GitHub CLI exited with status 1: gh: invalid input: " +
		strings.Repeat("private steering context ", 12) + "..."
	wrapped := fmt.Errorf("merge delivery failed: %w", errors.New(legacy))
	for name, text := range map[string]string{"stored": legacy, "wrapped": wrapped.Error()} {
		if !clippedCLIDiagnostic(text) {
			t.Fatalf("%s legacy diagnostic not detected as clipped: %q", name, text)
		}
		prompt := SanitizePrompt(text, reply, nil)
		if strings.Contains(prompt, "private steering context") {
			t.Fatalf("%s HITL prompt leaked a clipped fragment: %q", name, prompt)
		}
		if !strings.Contains(prompt, "GitHub CLI exited with status 1:") || !strings.Contains(prompt, withholdMarker) {
			t.Fatalf("%s HITL prompt lost the safe diagnosis: %q", name, prompt)
		}
	}
	got := sanitizeCause(newRedactor(reply, nil), wrapped)
	if strings.Contains(got, "private steering context") {
		t.Fatalf("warning cause leaked a clipped fragment: %q", got)
	}
	if !strings.Contains(got, "GitHub CLI exited with status 1:") || !strings.Contains(got, withholdMarker) {
		t.Fatalf("warning cause lost the safe diagnosis: %q", got)
	}
}

// TestJoinedAndWrappedClippedCLIDiagnosticsFailClosed pins the
// position-independent clip signal: a clipped CLI diagnostic survives
// errors.Join, suffix wrappers, and newline tails, so the stranded prefix —
// new-style explicit indicator or legacy ellipsis — must still be withheld
// wherever the composite lands.
func TestJoinedAndWrappedClippedCLIDiagnosticsFailClosed(t *testing.T) {
	const reply = "private joined context never published anywhere public"
	const fragment = "private joined context"
	modernDetail := "GitHub CLI exited with status 1: gh: invalid input: " +
		strings.Repeat(fragment+" ", 14) + "... " + cliClipIndicator
	legacyDetail := "GitHub CLI exited with status 1: gh: invalid input: " +
		strings.Repeat(fragment+" ", 14) + "..."

	cases := map[string]error{
		"modern joined": errors.Join(errors.New(modernDetail), errors.New("secondary cleanup also failed")),
		"modern suffix-wrapped": fmt.Errorf("merge delivery failed after 2 attempts: %w (stage merge-push)",
			errors.New(modernDetail)),
		"legacy joined":       errors.Join(errors.New(legacyDetail), errors.New("secondary cleanup also failed")),
		"legacy newline tail": fmt.Errorf("%w\n\nconsider replying /resume", errors.New(legacyDetail)),
		// Conservative withhold: the ellipsis belongs to the other segment,
		// but folded attribution is impossible, so the composite fails closed.
		"ellipsis before unclipped shape": errors.Join(
			errors.New("waiting for checks..."),
			errors.New("GitHub CLI exited with status 1: gh: Not Found (HTTP 404)")),
	}
	for name, err := range cases {
		if !clippedCLIDiagnostic(err.Error()) {
			t.Fatalf("%s not detected as clipped: %q", name, err.Error())
		}
		got := sanitizeCause(newRedactor(reply, nil), err)
		if strings.Contains(got, fragment) {
			t.Fatalf("%s warning leaked a clipped fragment: %q", name, got)
		}
		if !strings.Contains(got, "GitHub CLI exited with status 1:") || !strings.Contains(got, withholdMarker) {
			t.Fatalf("%s warning lost the safe diagnosis: %q", name, got)
		}
		prompt := SanitizePrompt(err.Error(), reply, nil)
		if strings.Contains(prompt, fragment) {
			t.Fatalf("%s HITL prompt leaked a clipped fragment: %q", name, prompt)
		}
	}
}

// TestReviewEvidenceWithholdsCopiedClippedDiagnostics routes the clip-safe
// behavior through the outbound quote boundaries: a reviewer verdict that
// copies a clipped CLI diagnostic into its summary or findings must publish
// only the safe diagnosis in the headline and the details fold, while normal
// short CLI diagnostics keep their useful text.
func TestReviewEvidenceWithholdsCopiedClippedDiagnostics(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const fragment = "copied clipped fragment must not publish"
	clipped := "GitHub CLI exited with status 1: gh: invalid input: " +
		strings.Repeat(fragment+" ", 10) + "... " + cliClipIndicator
	normal := "normal short diagnostic: GitHub CLI exited with status 1: gh: Not Found (HTTP 404)"
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}

	p.Review(ctx, testRepoConfig(false), task, 1, 913,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{
			Decision: review.Wait,
			Summary:  "tool echo: " + clipped, // headline + details fold path
			Findings: []string{"log quote: " + clipped, normal},
		})
	if host.posts() != 1 {
		t.Fatalf("posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, fragment) {
		t.Fatalf("public review body leaked a copied clipped fragment:\n%s", body)
	}
	for _, want := range []string{
		"tool echo: GitHub CLI exited with status 1: " + withholdMarker,
		"log quote: GitHub CLI exited with status 1: " + withholdMarker,
		normal,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
}

// TestClipDetectionKeepsUsefulNonClippedReasons pins the conservative
// boundary's other side: CLI reasons that were never clipped keep their
// actionable text, and natural ellipses in non-CLI text are not withheld.
func TestClipDetectionKeepsUsefulNonClippedReasons(t *testing.T) {
	const reply = "unrelated private reply text here"
	intact := map[string]string{
		"non-clipped cli":  "GitHub CLI exited with status 1: gh: Not Found (HTTP 404)",
		"intact timeout":   "GitHub CLI interrupted: context deadline exceeded: gh: slow response from comment API",
		"natural ellipsis": "retry budget exhausted...",
	}
	for name, text := range intact {
		if clippedCLIDiagnostic(text) {
			t.Fatalf("%s misdetected as clipped: %q", name, text)
		}
	}
	if got := sanitizeCause(newRedactor(reply, nil), errors.New(intact["non-clipped cli"])); got != intact["non-clipped cli"] {
		t.Fatalf("non-clipped CLI reason mangled: %q", got)
	}
	if got := SanitizePrompt(intact["intact timeout"], reply, nil); !strings.Contains(got, "slow response from comment API") {
		t.Fatalf("intact timeout diagnostic must survive SanitizePrompt: %q", got)
	}
}

// TestReviewPostRedactsUnicodeSeparatedCredentials covers the actual review
// POST: Unicode-spaced (NBSP / em space) credential separators must not slip
// past the ASCII-\s patterns in either the headline or the details fold, and
// complete values are redacted before any truncation.
func TestReviewPostRedactsUnicodeSeparatedCredentials(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const bearer = "syntheticBearerCredentialValue"
	const apiKey = "sk-synthetic-api-key-value"
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}

	p.Review(ctx, testRepoConfig(false), task, 1, 910,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{
			Decision: review.Wait,
			Summary:  "Authorization: Bearer\u00a0" + bearer + " end",
			Findings: []string{"config dump: api_key\u2003=\u2003" + apiKey},
		})
	if host.posts() != 1 {
		t.Fatalf("posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	for _, banned := range []string{bearer, apiKey, "syntheticBearer", "sk-synthetic"} {
		if strings.Contains(body, banned) {
			t.Fatalf("public review body leaked an unredacted credential %q:\n%s", banned, body)
		}
	}
	if !strings.Contains(body, "Bearer [REDACTED]") {
		t.Fatalf("body lost the bearer redaction marker:\n%s", body)
	}
	// The key-value separator survives with its Unicode spacing; only the
	// value is replaced.
	if !strings.Contains(body, "api_key\u2003=\u2003[REDACTED]") {
		t.Fatalf("body lost the key/value redaction:\n%s", body)
	}
}

// TestUnicodeSeparatedCredentialsRedactedAtEveryBoundary checks the HITL
// substitute (SanitizePrompt) and the reconcile cause/warning fold
// (sanitizeCause) for the same Unicode separator classes.
func TestUnicodeSeparatedCredentialsRedactedAtEveryBoundary(t *testing.T) {
	const bearer = "syntheticBearerCredentialValue"
	const secret = "synthetic-secret-value-42"
	const reply = "ignore me"

	prompt := SanitizePrompt("deploy failed: Authorization: Bearer\u00a0"+bearer, reply, nil)
	if strings.Contains(prompt, bearer) {
		t.Fatalf("HITL substitute leaked a unicode-separated credential: %q", prompt)
	}
	if !strings.Contains(prompt, "Bearer [REDACTED]") {
		t.Fatalf("HITL substitute lost the redaction marker: %q", prompt)
	}
	cause := sanitizeCause(newRedactor(reply, nil),
		errors.New("auth failed with api_key\u2003=\u2003"+secret+" (HTTP 401)"))
	if strings.Contains(cause, secret) {
		t.Fatalf("reconcile cause leaked a unicode-separated secret: %q", cause)
	}
	// The warning path folds Unicode whitespace first (logField), so the
	// separator normalizes to plain spaces — the value itself must still be
	// gone and the actionable cause intact.
	if !strings.Contains(cause, "api_key = [REDACTED]") || !strings.Contains(cause, "HTTP 401") {
		t.Fatalf("reconcile cause lost the redacted actionable diagnosis: %q", cause)
	}
}

// TestPublishFailureLogRedactsUnicodeSeparatedCredentials checks the failure
// log path: the warning line stays one line, redacts the unicode-separated
// value, keeps the actionable cause, and never retries the failed write.
func TestPublishFailureLogRedactsUnicodeSeparatedCredentials(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const bearer = "syntheticBearerCredentialValue"
	gh := &recordingGitHub{err: fmt.Errorf("post rejected: Authorization: Bearer\u00a0%s (status 502)", bearer)}
	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: gh}
	hookLogger(p)

	p.Review(ctx, testRepoConfig(false), task, 1, 901,
		merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{Decision: review.Wait})
	if gh.tries() != 1 || gh.posts() != 0 {
		t.Fatalf("tries = %d, posts = %d, want exactly one attempt and no post", gh.tries(), gh.posts())
	}
	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want one line", lines)
	}
	line := lines[0]
	if strings.Contains(line, bearer) || strings.ContainsRune(line, '\u00a0') {
		t.Fatalf("failure log leaked the credential or its unicode separator: %q", line)
	}
	if !strings.Contains(line, "[REDACTED]") || !strings.Contains(line, "status 502") {
		t.Fatalf("warning must keep the redacted underlying cause: %q", line)
	}
}

// TestAuditTimeoutWarningKeepsDiagnosticAndRedactsSecrets is the F7 audit
// boundary: a real gh process killed by the publish timeout keeps one
// warning line carrying both the context cause and the diagnostic the CLI
// already wrote, with paths and credentials redacted — from a single
// attempt, with no retry and no live GitHub.
func TestAuditTimeoutWarningKeepsDiagnosticAndRedactsSecrets(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	repo := testRepoConfig(false)
	counter := filepath.Join(t.TempDir(), "gh-calls")
	fakeAuditGH(t, `n=0
[ -f "$GH_CALLS" ] && n=$(cat "$GH_CALLS")
n=$((n+1))
echo "$n" > "$GH_CALLS"
printf 'gh: slow response from comment API while reading /home/secretuser/.config/gh/hosts.yml with Authorization: Bearer synthTimeoutBearerValue\n' >&2
exec sleep 30
`)
	t.Setenv("GH_CALLS", counter)

	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: github.New(nil), timeout: 300 * time.Millisecond}
	hookLogger(p)
	p.Review(ctx, repo, task, 1, 911, merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{Decision: review.Wait})

	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want exactly one", lines)
	}
	line := lines[0]
	if !strings.Contains(line, context.DeadlineExceeded.Error()) {
		t.Fatalf("audit timeout warning lost the context cause: %q", line)
	}
	if !strings.Contains(line, "slow response from comment API") {
		t.Fatalf("audit timeout warning lost the CLI diagnostic: %q", line)
	}
	for _, banned := range []string{"secretuser", "synthTimeoutBearerValue", "\n"} {
		if strings.Contains(line, banned) {
			t.Fatalf("audit timeout warning leaked %q: %q", banned, line)
		}
	}
	if calls := ghCallCount(t, counter); calls != 1 {
		t.Fatalf("timed-out POST produced %d gh calls, want exactly 1", calls)
	}
}

// TestAuditClippedTimeoutWarningFailsClosed joins F4 and F7: when the
// stderr a timed-out gh already wrote is itself clipped, the audit warning
// must fail closed to the source/context diagnosis plus withhold marker
// before any private fragment escapes.
func TestAuditClippedTimeoutWarningFailsClosed(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	repo := testRepoConfig(false)
	const fragment = "confidential pause context"
	fakeAuditGH(t, `printf 'gh: %s %s\n' "$FRAGMENT" "$PADDING" >&2
exec sleep 30
`)
	t.Setenv("FRAGMENT", fragment)
	t.Setenv("PADDING", strings.Repeat("pad ", 90))

	warnings, hookLogger := captureWarnings(t)
	p := &Publisher{Store: db, GitHub: github.New(nil), timeout: 300 * time.Millisecond}
	hookLogger(p)
	p.Review(ctx, repo, task, 1, 912, merge.PullRequest{Number: 7, HeadSHA: "abc1234"},
		&review.Verdict{Decision: review.Wait})

	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %v, want exactly one", lines)
	}
	line := lines[0]
	if !strings.Contains(line, context.DeadlineExceeded.Error()) {
		t.Fatalf("clipped timeout warning lost the context cause: %q", line)
	}
	if !strings.Contains(line, "GitHub CLI interrupted: context deadline exceeded:") || !strings.Contains(line, withholdMarker) {
		t.Fatalf("clipped timeout warning lost the safe diagnosis: %q", line)
	}
	if strings.Contains(line, fragment) || strings.Contains(line, "confidential") {
		t.Fatalf("clipped timeout warning leaked a stderr fragment: %q", line)
	}
}
