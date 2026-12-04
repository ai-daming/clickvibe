package audit

// Permanent regressions for the recovery-boundary fixes:
//
// F14 — the durable delivery path's privacy lookup is one helper
// (taskPrivacyEnvelope) for the eager startup snapshot and the recovery
// re-read, always including the durable resolved-reply history: a recovery
// read can never bypass history, a cancelled context is never re-read (the
// bounded shutdown typed diagnosis covers that shape), and unavailable or
// over-cap history degrades to safe metadata with the detail withheld.
// Normal short diagnoses survive untouched, and the claim is retained on
// every uncertain POST outcome.
//
// F15 — the audit reconcile outlet renders the phase through the one shared
// trusted state-to-phase mapping on the actual task (task.ResumeState is the
// stored original phase), independent of cause redaction, and the dynamic
// cause renders exactly once — never appended raw behind its sanitized form.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// corruptSteeringJSON overwrites the task row's steering_json through raw
// SQL so the next task read fails and the eager privacy snapshot reports the
// envelope unavailable; a later call repairs it through the same write.
func corruptSteeringJSON(t *testing.T, db *store.Store, ctx context.Context, taskID, raw string) {
	t.Helper()
	err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE tasks SET steering_json=? WHERE id=?", raw, taskID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// enqueuePending seeds one durable review milestone for task and returns the
// pending row with its marker key.
func enqueuePending(t *testing.T, db *store.Store, ctx context.Context, task store.Task) (store.AuditDelivery, string) {
	t.Helper()
	const key = "review/run=858"
	if _, inserted, err := db.EnqueueAuditDelivery(ctx, store.AuditDelivery{
		TaskID: task.ID, Repo: task.Repo, IssueNumber: task.IssueNumber,
		Kind: kindReview, MarkerKey: key, Body: "sanitized fixture",
	}); err != nil || !inserted {
		t.Fatalf("enqueue: %v, %v", inserted, err)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 1)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending: %d, %v", len(pending), err)
	}
	return pending[0], key
}

// cancellingGitHub records the single POST attempt, cancels the caller's
// context (a bounded shutdown expiry), and fails with an error wrapping
// context.Canceled that echoes a private reply.
type cancellingGitHub struct {
	mu     sync.Mutex
	tries  int
	cancel context.CancelFunc
}

func (g *cancellingGitHub) PostComment(context.Context, config.Repo, int, string) (github.Comment, error) {
	g.mu.Lock()
	g.tries++
	g.mu.Unlock()
	g.cancel()
	return github.Comment{}, fmt.Errorf("gh: post aborted: %w: remote echoed %s",
		context.Canceled, historyPriorOne)
}

func (g *cancellingGitHub) attempts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.tries
}

// TestDeliverPendingRecoveryRebuildsFullEnvelopeWithHistory walks the F14
// gap end to end: a prior needs_input reply was overwritten on the task row
// and survives only in the durable resolved-reply history. A failed task
// read (corrupt steering) forces the recovery re-read; once the row is
// repaired mid-call, a POST failure echoing the overwritten reply must be
// redacted by the full envelope while the actionable HTTP status survives —
// from exactly one attempt, with the claim retained. Without the forced
// recovery the same short diagnosis renders verbatim over the full envelope.
func TestDeliverPendingRecoveryRebuildsFullEnvelopeWithHistory(t *testing.T) {
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprint(recovery), func(t *testing.T) {
			ctx, db, task := fixture(t, nil)
			task = historyTask(t, db, ctx, task)
			row, key := enqueuePending(t, db, ctx, task)
			if recovery {
				corruptSteeringJSON(t, db, ctx, task.ID, "{")
				if _, err := db.Task(ctx, task.ID); err == nil {
					t.Fatal("initial read should fail")
				}
			}
			host := &recordingGitHub{err: errors.New("comment rejected (HTTP 502): " + historyPriorOne)}
			pub := &Publisher{Store: db, GitHub: host,
				Resolve: func(context.Context, string) (config.Repo, error) {
					if recovery {
						corruptSteeringJSON(t, db, ctx, task.ID, "[]")
					}
					return testRepoConfig(false), nil
				}}
			warnings, set := captureWarnings(t)
			set(pub)
			if err := pub.DeliverPending(ctx, row); err != nil {
				t.Fatal(err)
			}
			lines := warnings()
			if host.tries() != 1 || len(lines) != 1 {
				t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
			}
			if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
				t.Fatalf("claim: %v, %v", claimed, err)
			}
			if !strings.Contains(lines[0], "HTTP 502") {
				t.Fatalf("actionable diagnostic lost: %q", lines[0])
			}
			if strings.Contains(lines[0], historyPriorOne) || !strings.Contains(lines[0], "[REDACTED]") {
				t.Fatalf("warning lost the full-envelope redaction: %q", lines[0])
			}
		})
	}
}

// TestDeliverPendingRecoveryUnavailableAndCancelledHistory pins the
// fail-closed degradation when the full envelope cannot be rebuilt: an
// unrepaired store hiccup keeps suspect details out of the log behind the
// explicit withhold reason, and a context cancelled by the failed POST
// itself is never re-read — the typed shutdown diagnosis names it once while
// no raw error text surfaces. Both shapes keep the claim.
func TestDeliverPendingRecoveryUnavailableAndCancelledHistory(t *testing.T) {
	t.Run("unavailable history withholds detail", func(t *testing.T) {
		ctx, db, task := fixture(t, nil)
		task = historyTask(t, db, ctx, task)
		row, key := enqueuePending(t, db, ctx, task)
		corruptSteeringJSON(t, db, ctx, task.ID, "{")
		host := &recordingGitHub{err: errors.New("comment rejected (HTTP 502): " + historyPriorOne)}
		pub := &Publisher{Store: db, GitHub: host}
		warnings, set := captureWarnings(t)
		set(pub)
		if err := pub.DeliverPending(ctx, row); err != nil {
			t.Fatal(err)
		}
		lines := warnings()
		if host.tries() != 1 || len(lines) != 1 {
			t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
		}
		if !strings.Contains(lines[0], "details withheld: task privacy envelope unavailable") {
			t.Fatalf("withhold reason missing: %q", lines[0])
		}
		if strings.Contains(lines[0], historyPriorOne) || strings.Contains(lines[0], "HTTP 502") {
			t.Fatalf("unavailable envelope leaked suspect detail: %q", lines[0])
		}
		if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
	})
	t.Run("cancelled context keeps typed diagnosis", func(t *testing.T) {
		ctx, db, task := fixture(t, nil)
		task = historyTask(t, db, ctx, task)
		row, key := enqueuePending(t, db, ctx, task)
		corruptSteeringJSON(t, db, ctx, task.ID, "{")
		parent, cancel := context.WithCancel(ctx)
		defer cancel()
		host := &cancellingGitHub{cancel: cancel}
		pub := &Publisher{Store: db, GitHub: host}
		warnings, set := captureWarnings(t)
		set(pub)
		if err := pub.DeliverPending(parent, row); err != nil {
			t.Fatal(err)
		}
		lines := warnings()
		if host.attempts() != 1 || len(lines) != 1 {
			t.Fatalf("attempts=%d warnings=%d", host.attempts(), len(lines))
		}
		if !strings.Contains(lines[0],
			"context canceled; details withheld: task privacy envelope unavailable") {
			t.Fatalf("typed shutdown diagnosis missing: %q", lines[0])
		}
		if strings.Contains(lines[0], historyPriorOne) || strings.Contains(lines[0], "post aborted") {
			t.Fatalf("cancelled recovery leaked raw detail: %q", lines[0])
		}
		if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
			t.Fatalf("claim: %v, %v", claimed, err)
		}
	})
}

// TestDeliverPendingRecoveryOverCapHistoryFailsClosed pins the excess bound
// on the recovery path: the rebuilt envelope carries more resolved replies
// than the bounded read loads, so a POST failure echoing an old historical
// reply degrades to the withheld constant while the safe warning shape and
// the claim survive.
func TestDeliverPendingRecoveryOverCapHistoryFailsClosed(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	overCapHistorySeed(t, db, ctx, task.ID)
	row, key := enqueuePending(t, db, ctx, task)
	corruptSteeringJSON(t, db, ctx, task.ID, "{")
	host := &recordingGitHub{err: errors.New("comment rejected: fixture private reply 3 was quoted back")}
	pub := &Publisher{Store: db, GitHub: host,
		Resolve: func(context.Context, string) (config.Repo, error) {
			corruptSteeringJSON(t, db, ctx, task.ID, "[]")
			return testRepoConfig(false), nil
		}}
	warnings, set := captureWarnings(t)
	set(pub)
	if err := pub.DeliverPending(ctx, row); err != nil {
		t.Fatal(err)
	}
	lines := warnings()
	if host.tries() != 1 || len(lines) != 1 {
		t.Fatalf("attempts=%d warnings=%d", host.tries(), len(lines))
	}
	if !strings.Contains(lines[0], "post failed, claim kept") || !strings.Contains(lines[0], withheldText) {
		t.Fatalf("safe metadata or withheld constant missing: %q", lines[0])
	}
	if strings.Contains(lines[0], "fixture private reply 3") {
		t.Fatalf("over-cap recovery leaked historical text: %q", lines[0])
	}
	if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, key); err != nil || !claimed {
		t.Fatalf("claim: %v, %v", claimed, err)
	}
}

// TestReconcilePhaseFromStoredStateAndSingleCause pins the shared F15
// mapping on the audit outlet: the phase resolves from the stored original
// phase (task.ResumeState) — trusted even with an uncovered envelope, never
// overridden by caller-passed text — and the dynamic cause renders exactly
// once. The HITL substitute prompt shares the same mapping and the same
// single-cause rule, and a missing stored phase is never invented.
func TestReconcilePhaseFromStoredStateAndSingleCause(t *testing.T) {
	ctx, db, task := fixture(t, nil)
	// The resolved-reply history must exist before the reconcile attention
	// opens: the store keeps one open attention per task.
	overCapHistorySeed(t, db, ctx, task.ID)
	paused := openReconcileAttention(t, db, ctx, task, "review paused")
	if paused.ResumeState != store.Reviewing {
		t.Fatalf("fixture precondition: ResumeState=%q", paused.ResumeState)
	}
	uncovered := (&Publisher{Store: db}).taskEnvelope(ctx, paused)
	if uncovered.coversAll() {
		t.Fatal("sanity: over-cap history must leave the envelope uncovered")
	}
	// With no caller-passed phase, the stored original phase (ResumeState)
	// resolves to the trusted label — even uncovered — while the dynamic
	// cause is withheld exactly once.
	body, _ := renderReconcile(paused, paused.Revision, "",
		errors.New("review failed"), uncovered)
	if !strings.Contains(body, "Phase: independent review") {
		t.Fatalf("stored phase not resolved from the task:\n%s", body)
	}
	if !strings.Contains(body, "Cause: "+withheldText) || strings.Count(body, "Cause:") != 1 {
		t.Fatalf("cause not withheld exactly once:\n%s", body)
	}
	// A caller passing untrusted phase text keeps the single shared pass:
	// withheld when coverage fails — never silently replaced by the stored
	// phase.
	body, _ = renderReconcile(paused, paused.Revision, "<b>junk stage</b>", nil, uncovered)
	if !strings.Contains(body, "Phase: "+withheldText) || strings.Contains(body, "junk stage") {
		t.Fatalf("untrusted passed phase must fail closed uncovered:\n%s", body)
	}
	// Over-cap HITL prompt: the phase still renders; the prompt fails closed.
	if got := SanitizeReconcilePrompt(ctx, db, paused, "代码审查阶段暂停，需要核对：remote refused (HTTP 502)"); !strings.Contains(got, "Phase: independent review") ||
		strings.Contains(got, "HTTP 502") {
		t.Fatalf("over-cap HITL prompt lost the trusted phase or leaked the cause: %q", got)
	}
	// A task with no stored phase resolves to no phase at all — never invented.
	if got := SanitizeReconcilePrompt(ctx, nil, store.Task{State: store.Reviewing}, "p"); !strings.Contains(got, "Phase: unspecified") {
		t.Fatalf("missing stored phase must not be invented: %q", got)
	}
}
