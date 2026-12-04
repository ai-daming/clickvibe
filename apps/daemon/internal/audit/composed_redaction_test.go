package audit

// Regression coverage for review finding F11 on the audit outbound boundary
// (issue #224): transcript and credential redaction must discover their
// coverage on the same normalized field and merge overlapping ranges before
// any substitution. Applied sequentially in either direction one transform
// destroys the other's match evidence — a private reply that is itself a
// credential label erases the key the credential rule needs and strands the
// value, while a credential value inside a longer private transcript erases
// the head of the transcript match and strands its tail. Both directions are
// pinned here across the production outlets (queued review head/details,
// reconcile POST, failure warning, HITL substitute), alongside the
// non-sensitive equivalences and the clip-boundary interaction.

import (
	"errors"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	composedLabel   = "password" // a credential key that is also a private reply
	composedSecret  = "syntheticComposedSecret51"
	composedPayload = `configuration excerpt {"` + composedLabel + `":"` + composedSecret + `"}`
)

// TestComposedRedactionTranscriptLabelMasksCredentialAcrossOutlets walks the
// production outlets with a private reply that is itself a credential key:
// no outlet may publish the value the key rule can no longer see, and the
// rendered fields must show both redactions.
func TestComposedRedactionTranscriptLabelMasksCredentialAcrossOutlets(t *testing.T) {
	mutate := func(task *store.Task) error { task.ReplyText = composedLabel; return nil }

	// Queued review head/details through the real dispatcher → SQLite → POST.
	body := dispatchReviewBody(t, mutate, composedPayload)
	if strings.Contains(body, composedSecret) || strings.Contains(body, composedLabel) {
		t.Fatalf("queued review POST leaked after a private reply masked the field name:\n%s", body)
	}
	if !strings.Contains(body, `[REDACTED]":[REDACTED]`) {
		t.Fatalf("queued review POST lost the key+value redactions:\n%s", body)
	}

	// Reconcile publication, failure warning, and HITL substitute on one
	// fixture task carrying the same envelope.
	ctx, db, task := fixture(t, mutate)
	paused := openReconcileAttention(t, db, ctx, task, composedPayload)
	host := &recordingGitHub{}
	pub := &Publisher{Store: db, GitHub: host}
	pub.Reconcile(ctx, testRepoConfig(false), paused, paused.Revision, "review", errors.New(composedPayload))
	if host.posts() != 1 {
		t.Fatalf("reconcile posts=%d", host.posts())
	}
	if strings.Contains(host.bodies[0], composedSecret) {
		t.Fatalf("reconcile POST leaked the stranded credential value:\n%s", host.bodies[0])
	}

	warnings, set := captureWarnings(t)
	warn := &recordingGitHub{err: errors.New(composedPayload)}
	wp := &Publisher{Store: db, GitHub: warn}
	set(wp)
	wp.Merged(ctx, testRepoConfig(false), task, testPR(7, "abcdef0123456789"))
	lines := warnings()
	if warn.tries() != 1 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", warn.tries(), len(lines))
	}
	if strings.Contains(lines[0], composedSecret) {
		t.Fatalf("failure warning leaked the stranded credential value: %q", lines[0])
	}

	if got := SanitizeTaskPrompt(ctx, db, task, composedPayload); strings.Contains(got, composedSecret) {
		t.Fatalf("HITL substitute leaked the stranded credential value: %q", got)
	}
}

// TestComposedRedactionCredentialInsideTranscriptKeepsTailCovered pins the
// reverse overlap: a credential value inside a longer private transcript
// with a tail must collapse with the whole transcript into one placeholder —
// a credential-first ordering would erase the head of the transcript match
// and strand the private tail.
func TestComposedRedactionCredentialInsideTranscriptKeepsTailCovered(t *testing.T) {
	const unrelated = "unrelated private reply text"
	const steering = composedLabel + "=" + composedSecret + " and a private tail note"
	if got := SanitizePrompt("quoted: "+steering, unrelated, []string{steering}); got != "quoted: [REDACTED]" {
		t.Fatalf("credential inside transcript did not collapse with its tail: %q", got)
	}
	const bearer = "rotate bearer syntheticBearerComposedValue52 private tail"
	if got := SanitizePrompt("quoted: "+bearer, unrelated, []string{bearer}); got != "quoted: [REDACTED]" {
		t.Fatalf("bearer value inside transcript did not collapse with its tail: %q", got)
	}
	// A transcript that is only the credential label masks the key while the
	// value rule still consumes the value and the public tail stays.
	if got := SanitizePrompt(composedLabel+"="+composedSecret+" tail", composedLabel, nil); got != "[REDACTED]=[REDACTED] tail" {
		t.Fatalf("label reply did not mask the key without stranding the value: %q", got)
	}
}

// TestComposedRedactionKeepsNonSensitiveTextEquivalent checks that a
// label-shaped reply in the envelope leaves non-sensitive diagnostics, paths,
// repo-relative references, URLs, and idempotent placeholders at their
// existing rendering, and that Unicode separators and JSON-escaped
// credential values keep their prior semantics.
func TestComposedRedactionKeepsNonSensitiveTextEquivalent(t *testing.T) {
	r := newRedactor(composedLabel, nil)
	for in, want := range map[string]string{
		"build log at /workspace/ci/secrets.env done":     "build log at [REDACTED] done",
		"see apps/daemon/internal/store/schema.go":        "see apps/daemon/internal/store/schema.go",
		"clone https://github.com/example/project/pull/7": "clone https://github.com/example/project/pull/7",
		"retry after token=[REDACTED] rotation":           "retry after token=[REDACTED] rotation",
		"passwordless login works":                        "passwordless login works",
	} {
		if got := quote(r, in, 900); got != want {
			t.Fatalf("quote(%q) = %q, want %q", in, got, want)
		}
	}
	// Unicode key/value separator preserved; both key and value redacted.
	if got := quote(r, composedLabel+"\u2003:\u2003syntheticUnicodeValue53 end", 900); got != "[REDACTED]\u2003:\u2003[REDACTED] end" {
		t.Fatalf("unicode separator not preserved: %q", got)
	}
	// JSON-escaped credential values are consumed whole.
	if got := quote(r, `dump {"password":"head \"hq1\" mid \\ tail tq1"}`, 900); strings.Contains(got, "hq1") || strings.Contains(got, "tq1") {
		t.Fatalf("JSON-escaped credential fragments leaked: %q", got)
	}
}

// TestComposedRedactionClipOverlapStaysAttributable pins the clip boundary:
// a transcript overlapping the surviving diagnostic shape is redacted inside
// the safe diagnosis instead of the clip replacement becoming the only
// unredacted copy, credentials inside the clipped remainder go with the
// span, and an unattributable clip under an uncoverable envelope degrades to
// the generic diagnosis that carries no original text at all.
func TestComposedRedactionClipOverlapStaysAttributable(t *testing.T) {
	r := newRedactor("status 1", nil) // overlaps the surviving diagnostic shape
	got := quote(r, "probe GitHub CLI exited with status 1: detail... [clipped]", 900)
	if strings.Contains(got, "status 1") || !strings.Contains(got, withholdMarker) {
		t.Fatalf("attributable clip kept a private overlap: %q", got)
	}
	if !strings.Contains(got, "GitHub CLI exited with") {
		t.Fatalf("attributable clip lost the safe context: %q", got)
	}
	if got := quote(r, "GitHub CLI exited with status 2: token="+composedSecret+"... [clipped]", 900); strings.Contains(got, composedSecret) {
		t.Fatalf("clipped diagnostic leaked the credential value: %q", got)
	}
	// Multi-line composites are unattributable: the whole text collapses to
	// the diagnosis, whose surviving prefix is still redacted.
	if got := quote(r, "GitHub CLI exited with status 1: detail\nmore... [clipped]", 900); strings.Contains(got, "status 1") || !strings.Contains(got, withholdMarker) {
		t.Fatalf("unattributable clip kept a private overlap: %q", got)
	}
	r2 := newRedactor(composedLabel, nil)
	r2.uncovered = true
	if got := quote(r2, "GitHub CLI exited with status 1: detail\nmore... [clipped]", 900); got != safeCLIDiagnosis("") {
		t.Fatalf("unattributable clip under an uncoverable envelope must degrade to the generic diagnosis: %q", got)
	}
}

// TestComposedRedactionCrossingClipSpanWithholdsUnion pins the crossing
// rule on the quote boundary: a private transcript straddling the clip span
// boundary — its head inside the replaced diagnostic, its tail outside —
// merges with the span into one withheld union. Replacing the span before
// the scans (the pre-mutation design) breaks the transcript match and
// publishes the surviving tail verbatim.
func TestComposedRedactionCrossingClipSpanWithholdsUnion(t *testing.T) {
	const reply = "crossingConfidentialHead ... crossingPrivateTail"
	r := newRedactor(reply, nil)
	got := quote(r, "GitHub CLI exited with status 1: gh: boom: "+reply, 900)
	if strings.Contains(got, "crossingConfidentialHead") || strings.Contains(got, "crossingPrivateTail") {
		t.Fatalf("transcript crossing the clip span leaked a fragment: %q", got)
	}
	if got != safeCLIDiagnosis("") {
		t.Fatalf("crossing union did not withhold to the generic diagnosis: %q", got)
	}
}

// TestComposedRedactionCrossingClipCauseKeepsPublicTail pins the same
// crossing rule on the warning-cause boundary with an interrupted shape:
// the straddled transcript withholds with the span into the generic
// diagnosis while the harmless public tail outside the union survives.
func TestComposedRedactionCrossingClipCauseKeepsPublicTail(t *testing.T) {
	const reply = "crossingSecretHead ... crossingPrivateSuffix"
	err := errors.New("GitHub CLI interrupted: context deadline exceeded: gh: boom: " + reply + " then public tail")
	got := sanitizeCause(newRedactor(reply, nil), err)
	if strings.Contains(got, "crossingSecretHead") || strings.Contains(got, "crossingPrivateSuffix") {
		t.Fatalf("transcript crossing the clip span leaked a fragment: %q", got)
	}
	if !strings.Contains(got, withholdMarker) || !strings.Contains(got, "then public tail") {
		t.Fatalf("crossing union lost the safe diagnosis or the public tail: %q", got)
	}
}
