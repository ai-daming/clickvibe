package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// overCapHistorySeed leaves one reply more than the bounded history read
// loads, so the envelope cannot prove coverage and fails closed.
func overCapHistorySeed(t *testing.T, db *store.Store, ctx context.Context, taskID string) {
	t.Helper()
	for i := 0; i <= maxHistoryReplies; i++ {
		seedResolvedReply(t, db, ctx, taskID, fmt.Sprintf("fixture private reply %d", i))
	}
}

// TestSafeCauseKeepsTypedContextWhenDetailsWithheld pins the publisher-level
// wrapper: a withheld sanitizer result still names a wrapped context
// cancellation or deadline deterministically, a normal sanitized cause is
// returned once and never duplicated behind a fallback, and anything else
// stays at the withheld constant.
func TestSafeCauseKeepsTypedContextWhenDetailsWithheld(t *testing.T) {
	cases := []struct {
		name        string
		err         error
		uncovered   bool
		want        string
		wantTrusted bool
	}{
		{"wrapped deadline withheld", fmt.Errorf("wrapped: %w", context.DeadlineExceeded), true,
			"context deadline exceeded; details withheld", true},
		{"wrapped cancel withheld", fmt.Errorf("outer: %w", context.Canceled), true,
			"context canceled; details withheld", true},
		{"plain deadline sentinel withheld", context.DeadlineExceeded, true,
			"context deadline exceeded; details withheld", true},
		{"unrelated error stays withheld", errors.New("boom"), true, withheldText, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRedactor("", nil)
			r.uncovered = tc.uncovered
			got, trusted := safeCause(r, tc.err)
			if got != tc.want || trusted != tc.wantTrusted {
				t.Fatalf("safeCause = (%q, %v), want (%q, %v)", got, trusted, tc.want, tc.wantTrusted)
			}
		})
	}
	t.Run("normal cause returned once", func(t *testing.T) {
		got, trusted := safeCause(newRedactor("", nil),
			fmt.Errorf("wrapped: %w", context.DeadlineExceeded))
		if trusted || got != "wrapped: context deadline exceeded" {
			t.Fatalf("normal cause = (%q, %v), want the sanitizer text with no fallback", got, trusted)
		}
		if n := strings.Count(got, "context deadline exceeded"); n != 1 {
			t.Fatalf("normal cause duplicated %d times: %q", n, got)
		}
	})
}

// TestMergedWarningKeepsTypedDeadlineOverCapHistory replays the reviewer
// scenario end to end: history past the bounded read leaves the envelope
// uncovered, yet the wrapped-deadline POST failure still names the typed
// reason — once, with no raw wrapper text — and the claim is retained so the
// milestone is never re-posted.
func TestMergedWarningKeepsTypedDeadlineOverCapHistory(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	overCapHistorySeed(t, db, ctx, task.ID)
	host := &recordingGitHub{err: fmt.Errorf("wrapped error: %w", context.DeadlineExceeded)}
	warnings, set := captureWarnings(t)
	pub := &Publisher{Store: db, GitHub: host}
	set(pub)
	d := NewDispatcher(ctx, pub, 0)
	d.Merged(ctx, testRepoConfig(false), task, testPR(7, "abcdef0123456789"))
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	lines := warnings()
	if host.tries() != 1 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
	}
	if !strings.Contains(lines[0], context.DeadlineExceeded.Error()) {
		t.Fatalf("typed deadline missing: %q", lines[0])
	}
	if strings.Contains(lines[0], "wrapped error") {
		t.Fatalf("raw error text leaked alongside the trusted fallback: %q", lines[0])
	}
	if n := strings.Count(lines[0], "context deadline exceeded"); n != 1 {
		t.Fatalf("typed reason duplicated %d times: %q", n, lines[0])
	}
	claimed, err := db.AuditMarkerClaimed(ctx, task.ID, "merge/pr=7:head=abcdef0123456789")
	if err != nil || !claimed {
		t.Fatalf("claim must be retained on the uncertain POST: claimed=%v err=%v", claimed, err)
	}
}

// TestMergedWarningKeepsWrappedCancellation covers the sibling typed
// sentinel on the same over-cap-history path.
func TestMergedWarningKeepsWrappedCancellation(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	overCapHistorySeed(t, db, ctx, task.ID)
	host := &recordingGitHub{err: fmt.Errorf("outer: %w", context.Canceled)}
	warnings, set := captureWarnings(t)
	pub := &Publisher{Store: db, GitHub: host}
	set(pub)
	d := NewDispatcher(ctx, pub, 0)
	d.Merged(ctx, testRepoConfig(false), task, testPR(7, "abcdef0123456789"))
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	lines := warnings()
	if host.tries() != 1 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
	}
	if !strings.Contains(lines[0], "context canceled; details withheld") {
		t.Fatalf("typed cancellation missing: %q", lines[0])
	}
	if strings.Contains(lines[0], "outer:") {
		t.Fatalf("raw wrapper text leaked: %q", lines[0])
	}
}

// TestSynchronousPostFailureKeepsNormalCauseOnce pins the no-duplication
// rule on the covered-envelope path: the sanitizer's useful text survives
// verbatim with no trusted fallback appended.
func TestSynchronousPostFailureKeepsNormalCauseOnce(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	const cause = "post rejected: http 502 from api.github.com"
	host := &recordingGitHub{err: errors.New(cause)}
	warnings, set := captureWarnings(t)
	pub := &Publisher{Store: db, GitHub: host}
	set(pub)
	pub.Merged(ctx, testRepoConfig(false), task, testPR(7, "abcdef0123456789"))
	lines := warnings()
	if host.tries() != 1 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
	}
	if !strings.Contains(lines[0], cause) {
		t.Fatalf("normal useful cause lost: %q", lines[0])
	}
	if strings.Contains(lines[0], "details withheld") || strings.Count(lines[0], cause) != 1 {
		t.Fatalf("normal cause duplicated or fallback appended: %q", lines[0])
	}
}

// TestDeliverPendingUnavailableEnvelopeKeepsTypedContext covers the
// envelope-unavailable edge: when even the eager task read fails (here the
// context is already cancelled), a typed cancellation on the failed claim
// still names itself with the explicit withhold reason — and no raw store
// text or POST attempt appears.
func TestDeliverPendingUnavailableEnvelopeKeepsTypedContext(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	if _, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{TaskID: task.ID,
		Repo: task.Repo, IssueNumber: task.IssueNumber, Kind: kindMerged,
		MarkerKey: "merge/pr=7:head=abcdef0123456789", Body: "body"}); err != nil || !inserted {
		t.Fatalf("seed row: inserted=%v err=%v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("seed scan: %d rows, %v", len(pending), err)
	}
	row := pending[0]
	host := &recordingGitHub{}
	warnings, set := captureWarnings(t)
	pub := &Publisher{Store: db, GitHub: host}
	set(pub)

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := pub.DeliverPending(cancelled, row); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeliverPending = %v, want the surfaced claim error", err)
	}
	lines := warnings()
	if host.tries() != 0 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
	}
	if !strings.Contains(lines[0],
		"context canceled; details withheld: task privacy envelope unavailable") {
		t.Fatalf("typed label with explicit withhold reason missing: %q", lines[0])
	}
	for _, banned := range []string{"sql", "database"} {
		if strings.Contains(lines[0], banned) {
			t.Fatalf("raw store text leaked: %q", lines[0])
		}
	}
}

// TestReconcileKeepsTrustedPhaseIndependentOfCoverage pins the closed phase
// allowlist: every existing daemon phase renders its trusted label — HTML
// escaped, never re-withheld — even when private coverage is unavailable, a
// typed deadline cause keeps its label, and unknown phase text is never
// trusted (withheld when coverage fails, escaped verbatim when it holds).
func TestReconcileKeepsTrustedPhaseIndependentOfCoverage(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	overCapHistorySeed(t, db, ctx, task.ID)
	uncovered := (&Publisher{Store: db}).taskEnvelope(ctx, task)
	if uncovered.coversAll() {
		t.Fatal("sanity: over-cap history must leave the envelope uncovered")
	}
	for phase, want := range map[string]string{
		"review":        "Phase: independent review",
		"merge":         "Phase: merge delivery",
		store.Queued:    "Phase: queued",
		store.Running:   "Phase: development",
		store.Reviewing: "Phase: independent review",
		store.Merging:   "Phase: merge delivery",
		"":              "Phase: unspecified",
	} {
		body, _ := renderReconcile(task, 3, phase, errors.New("review failed"), uncovered)
		if !strings.Contains(body, want) {
			t.Fatalf("phase %q: body missing %q:\n%s", phase, want, body)
		}
		if strings.Contains(body, "Phase: "+withheldText) {
			t.Fatalf("phase %q: trusted label was re-withheld:\n%s", phase, body)
		}
	}
	body, _ := renderReconcile(task, 3, "review",
		fmt.Errorf("wrapped: %w", context.DeadlineExceeded), uncovered)
	if !strings.Contains(body, "Cause: context deadline exceeded; details withheld") {
		t.Fatalf("typed reconcile cause missing:\n%s", body)
	}
	if strings.Contains(body, "wrapped:") {
		t.Fatalf("raw error text leaked in the reconcile cause:\n%s", body)
	}
	body, _ = renderReconcile(task, 3, "<b>mystery stage</b>", nil, uncovered)
	if !strings.Contains(body, "Phase: "+withheldText) || strings.Contains(body, "mystery") {
		t.Fatalf("unknown phase must fail closed when coverage is unavailable:\n%s", body)
	}
	body, _ = renderReconcile(task, 3, "<b>mystery stage</b>", nil, newRedactor("", nil))
	if !strings.Contains(body, "Phase: &lt;b&gt;mystery stage&lt;/b&gt;") || strings.Contains(body, "<b>") {
		t.Fatalf("unknown phase must stay escaped verbatim:\n%s", body)
	}
}

// TestHistoryHiccupThenRecoveryKeepsSafeMetadata covers the temporary
// history-read failure: while the read is unavailable the envelope fails
// closed yet trusted phase labels and typed causes still render and the HITL
// prompt pipeline stays unchanged; once the read recovers, the same task
// yields a covered envelope, the normal useful cause returns, and no phase
// is invented at any point.
func TestHistoryHiccupThenRecoveryKeepsSafeMetadata(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	hiccup, stop := context.WithCancel(ctx)
	stop()

	uncovered := (&Publisher{Store: db}).taskEnvelope(hiccup, task)
	if uncovered.coversAll() {
		t.Fatal("an unavailable history read must fail the envelope closed")
	}
	body, _ := renderReconcile(task, 5, "review",
		fmt.Errorf("merge: %w", context.DeadlineExceeded), uncovered)
	if !strings.Contains(body, "Phase: independent review") {
		t.Fatalf("trusted phase lost during the hiccup:\n%s", body)
	}
	if !strings.Contains(body, "Cause: context deadline exceeded; details withheld") {
		t.Fatalf("typed cause lost during the hiccup:\n%s", body)
	}
	if got := SanitizeTaskPrompt(hiccup, db, task, "continue with review failed"); got != withheldText {
		t.Fatalf("HITL prompt during the hiccup = %q, want %q", got, withheldText)
	}

	recovered := (&Publisher{Store: db}).taskEnvelope(ctx, task)
	if !recovered.coversAll() {
		t.Fatal("the same task must recover a covered envelope once the read works again")
	}
	body, _ = renderReconcile(task, 5, "review", errors.New("boom reason"), recovered)
	if !strings.Contains(body, "Cause: boom reason") {
		t.Fatalf("normal useful cause lost after recovery:\n%s", body)
	}
	if strings.Contains(body, withheldText) {
		t.Fatalf("recovered envelope must not withhold:\n%s", body)
	}
	if got := SanitizeTaskPrompt(ctx, db, task, "continue with review failed"); got != "continue with review failed" {
		t.Fatalf("HITL prompt after recovery = %q, want the useful text", got)
	}
}
