package audit

// Permanent regression coverage for the CLI diagnostic producer/consumer
// contract (issue #224, F13). The GitHub CLI adapter irreversibly masks
// credentials in its Error() string before the audit boundary renders the
// field, which destroys transcript match evidence; the typed failure now
// privately retains the complete unredacted stderr so sanitizeCause composes
// over the unmodified text at the output boundary. Pinned here: the real-CLI
// source-redaction flow (no stranded reply tail in a public POST), the
// evidence completeness rule (clipped stderr retains nothing and fails
// closed exactly as before), and the string-only suspect rule (persisted
// source-redacted causes collapse to the source/status/context diagnosis,
// while intact non-clipped CLI reasons and non-CLI [REDACTED] idempotence
// keep their useful text).

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	f13Reply  = "rotate bearer synthValueForLocalTest and keep the synthetic tail"
	f13Banned = "keep the synthetic tail"
)

// TestReconcileComposesCLIEvidenceOverSourceRedaction walks the real adapter:
// the CLI masks the bearer before audit renders the cause, so only the typed
// failure's retained original evidence lets the composed transcript sweep
// cover the whole reply. The public body keeps the fixed status shape and the
// redaction, never the private reply.
func TestReconcileComposesCLIEvidenceOverSourceRedaction(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error { task.ReplyText = f13Reply; return nil })
	fakeAuditGH(t, "printf 'gh: received: %s\\n' \"$F13_REPLY_STDERR\" >&2\nexit 1\n")
	t.Setenv("F13_REPLY_STDERR", f13Reply)
	_, cause := github.New(nil).GetPR(ctx, testRepoConfig(false), 7)
	if cause == nil || strings.Contains(cause.Error(), cliClipIndicator) {
		t.Fatalf("unclipped fixture must keep the producer's local contract: %v", cause)
	}
	if !strings.Contains(cause.Error(), "[REDACTED]") || strings.Contains(cause.Error(), "synthValueForLocalTest") {
		t.Fatalf("local error lost the source mask contract: %q", cause.Error())
	}
	paused := openReconcileAttention(t, db, ctx, task, "review paused")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", cause)
	if host.tries() != 1 || host.posts() != 1 {
		t.Fatalf("attempts=%d posts=%d", host.tries(), host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, f13Banned) || strings.Contains(body, "synthValueForLocalTest") {
		t.Fatalf("public POST stranded the private tail past the source mask:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1: gh: received: [REDACTED]") {
		t.Fatalf("composed cause lost the fixed shape and source mask:\n%s", body)
	}
}

// TestClippedCLIEvidenceStillFailsClosed pins the evidence completeness rule:
// stderr past the summary bound retains no original evidence, so the clip
// path withholds exactly as before the contract existed.
func TestClippedCLIEvidenceStillFailsClosed(t *testing.T) {
	const fragment = "confidential clipped fragment"
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = fragment + " " + strings.Repeat("private padding ", 30)
		return nil
	})
	fakeAuditGH(t, "printf 'gh: boom: %s\\n' \"$F13_LONG_STDERR\" >&2\nexit 1\n")
	t.Setenv("F13_LONG_STDERR", task.ReplyText+" tail beyond the bound")
	_, cause := github.New(nil).GetPR(ctx, testRepoConfig(false), 7)
	if cause == nil || !strings.Contains(cause.Error(), cliClipIndicator) {
		t.Fatal("fixture must traverse the producer clip")
	}
	paused := openReconcileAttention(t, db, ctx, task, "review failed")
	host := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: host}
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", cause)
	if host.posts() != 1 {
		t.Fatalf("posts = %d, want 1", host.posts())
	}
	body := host.bodies[0]
	if strings.Contains(body, fragment) {
		t.Fatalf("clipped stderr fragment leaked without evidence:\n%s", body)
	}
	if !strings.Contains(body, "GitHub CLI exited with status 1:") || !strings.Contains(body, withholdMarker) {
		t.Fatalf("clipped cause lost the safe diagnosis:\n%s", body)
	}
}

// TestSourceRedactedCLICauseStringFailsClosed covers string-only copies — a
// persisted source-redacted CLI cause re-quoted at any boundary — which carry
// no typed evidence and must collapse to the source/status/context
// diagnosis; intact non-clipped CLI reasons keep their detail and non-CLI
// [REDACTED] idempotence is untouched.
func TestSourceRedactedCLICauseStringFailsClosed(t *testing.T) {
	const reply = "unrelated private reply"
	masked := "GitHub CLI exited with status 1: gh: received rotate bearer [REDACTED] and " + f13Banned
	got := sanitizeCause(newRedactor(reply, nil), errors.New(masked))
	if strings.Contains(got, f13Banned) {
		t.Fatalf("source-redacted string kept the unprovable remainder: %q", got)
	}
	if !strings.Contains(got, "GitHub CLI exited with status 1:") || !strings.Contains(got, sourceWithholdMarker) {
		t.Fatalf("suspect cause lost the source/status diagnosis: %q", got)
	}
	prompt := SanitizePrompt("merge failed: "+masked, reply, nil)
	if strings.Contains(prompt, f13Banned) {
		t.Fatalf("persisted source-redacted prompt leaked a fragment: %q", prompt)
	}
	if !strings.Contains(prompt, "GitHub CLI exited with status 1:") || !strings.Contains(prompt, sourceWithholdMarker) {
		t.Fatalf("persisted suspect prompt lost the safe diagnosis: %q", prompt)
	}
	const intact = "GitHub CLI exited with status 1: gh: Not Found (HTTP 404)"
	if got := sanitizeCause(newRedactor(reply, nil), errors.New(intact)); got != intact {
		t.Fatalf("intact non-clipped CLI reason mangled: %q", got)
	}
	if got := SanitizePrompt("cause: token=[REDACTED] fine", reply, nil); got != "cause: token=[REDACTED] fine" {
		t.Fatalf("non-CLI placeholder idempotence broken: %q", got)
	}
}
