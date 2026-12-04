package audit

// Architecture boundary tests for the outbound render path: text that has
// already left the one shared sanitize pass (safeCause/sanitizeCause) must
// never be fed back through transcript matching. The [REDACTED] markers and
// trusted context fallbacks the pass emits are daemon-generated constants,
// not private text; re-quoting them can only re-match the placeholders
// against private-transcript patterns and degrade an already-safe,
// actionable diagnosis to the generic withheld constant.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestReconcileKeepsRedactedCauseWithoutReRedaction pins the boundary: the
// task's private transcript literally contains the substitution marker, so
// the redactor flags placeholder collision (replCollides). A cause holding a
// credential still sanitizes to an actionable diagnosis with an emitted
// [REDACTED] marker — and that terminal text must reach the comment body
// verbatim instead of being re-quoted into the withheld constant.
func TestReconcileKeepsRedactedCauseWithoutReRedaction(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "[REDACTED]"
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	paused := openReconcileAttention(t, db, ctx, task, "apply failed quoting")
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review",
		errors.New("gh: push rejected: ghp_ABCDEF123456789abcdef"))

	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	const want = "Cause: gh: push rejected: [REDACTED]"
	if !strings.Contains(body, want) {
		t.Fatalf("already-redacted diagnosis must survive verbatim, missing %q:\n%s", want, body)
	}
	if strings.Contains(body, withheldText) {
		t.Fatalf("emitted marker must not re-withhold a safe cause:\n%s", body)
	}
	if strings.Contains(body, "ghp_ABCDEF") {
		t.Fatalf("raw credential leaked:\n%s", body)
	}
}

// TestReconcileTrustedContextFallbackSkipsTranscriptMatching pins the trusted
// metadata boundary: when the privacy envelope cannot prove coverage, an
// errors.Is-matched context cause still renders as daemon constants — never
// through the transcript pipeline, and never degraded to the withheld
// constant — while the uncoverable transcript itself stays withheld.
func TestReconcileTrustedContextFallbackSkipsTranscriptMatching(t *testing.T) {
	big := strings.Repeat("confidential plan ", 400) // exceeds maxVerbatimChars
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = big
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	paused := openReconcileAttention(t, db, ctx, task, "apply failed quoting")
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review",
		fmt.Errorf("drain interrupted: %w", context.DeadlineExceeded))

	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	if strings.Contains(body, "confidential") {
		t.Fatalf("uncoverable transcript leaked:\n%s", body)
	}
	const want = "Cause: context deadline exceeded; details withheld"
	if !strings.Contains(body, want) {
		t.Fatalf("trusted context fallback must render verbatim, missing %q:\n%s", want, body)
	}
	if !strings.Contains(body, "Phase: independent review") || strings.Contains(body, withheldText) {
		t.Fatalf("trusted phase must render and nothing else may withhold:\n%s", body)
	}
}

// TestReconcileUntrustedPhaseTakesSingleSharedPass pins the untrusted-prose
// boundary: a non-allowlisted phase is raw dynamic text that takes the one
// shared sanitize pass exactly once — in-place transcript redaction plus
// markup/mention escaping — with only presentation afterwards.
func TestReconcileUntrustedPhaseTakesSingleSharedPass(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.Steering = []string{"shadow phase"}
		return nil
	})
	gh := &recordingGitHub{}
	p := &Publisher{Store: db, GitHub: gh}

	paused := openReconcileAttention(t, db, ctx, task, "apply failed quoting")
	p.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision,
		"shadow phase <b>@team</b>", errors.New("boom"))

	if gh.posts() != 1 {
		t.Fatalf("posts = %d, want 1", gh.posts())
	}
	body := gh.bodies[0]
	const want = "Phase: [REDACTED] &lt;b&gt;&#64;team&lt;/b&gt;"
	if !strings.Contains(body, want) {
		t.Fatalf("untrusted phase must pass through the shared pass once, missing %q:\n%s", want, body)
	}
	for _, banned := range []string{"shadow phase", "<b>", "@team"} {
		if strings.Contains(body, banned) {
			t.Fatalf("untrusted phase leaked raw text %q:\n%s", banned, body)
		}
	}
}
