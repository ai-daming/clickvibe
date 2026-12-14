package audit

// Durable redelivery behavior (issue #454): the baseline single-shot loss it
// replaces, the deferred retry behind the configured schedule, the marker
// read-back that gates every replay after an uncertain or crashed attempt,
// the deterministic terminal outcomes, and the independently durable review
// and companion issue-comment stages.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// retryTransport is a fake delivery venue with the conclusive read-back
// surface the durable redelivery reconciles through.
type retryTransport struct {
	commentFunc
	comments func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error)
	reviews  func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error)
}

func (f retryTransport) FindAuditCommentForReconciliation(ctx context.Context, repo config.Repo, issue int, marker string) (github.AuditCommentLookup, error) {
	return f.comments(ctx, repo, issue, marker)
}

func (f retryTransport) FindAuditReviewForReconciliation(ctx context.Context, repo config.Repo, pr int, commit, marker string) (github.AuditReviewLookup, error) {
	return f.reviews(ctx, repo, pr, commit, marker)
}

// fullReviewTransport is a fake venue with the native review write, the
// companion comment write, and both conclusive read-backs.
type fullReviewTransport struct {
	commentFunc
	publish  func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error)
	comments func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error)
	reviews  func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error)
}

func (f fullReviewTransport) PublishPRReview(ctx context.Context, repo config.Repo, pr int, request github.PRReviewRequest) (github.PRReviewResult, error) {
	return f.publish(ctx, repo, pr, request)
}

func (f fullReviewTransport) FindAuditCommentForReconciliation(ctx context.Context, repo config.Repo, issue int, marker string) (github.AuditCommentLookup, error) {
	return f.comments(ctx, repo, issue, marker)
}

func (f fullReviewTransport) FindAuditReviewForReconciliation(ctx context.Context, repo config.Repo, pr int, commit, marker string) (github.AuditReviewLookup, error) {
	return f.reviews(ctx, repo, pr, commit, marker)
}

// fakeClock drives the reconciler's deferral windows.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.Now().UTC()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// retryBackoff is the test schedule: one minute per attempt, so deferral
// windows are exact.
func retryBackoff(attempt int) time.Duration { return time.Duration(attempt) * time.Minute }

func newRetryPublisher(db *store.Store, gh GitHub, clock *fakeClock, logs *bytes.Buffer) *Publisher {
	var logger *slog.Logger
	if logs != nil {
		logger = slog.New(slog.NewTextHandler(logs, nil))
	}
	p := NewPublisher(db, gh, nil, logger)
	p.ExternalBackoff = retryBackoff
	p.now = clock.Now
	return p
}

// crashAfterClaim simulates a process stop exactly between the committed
// claim and any remote call: the identity is journaled and its attempt rows
// are open, with the outcome unknown.
func crashAfterClaim(t *testing.T, db *store.Store, clock *fakeClock, event store.AuditEvent, stages []string) store.AuditEvent {
	t.Helper()
	if err := db.EnqueueAuditEvent(t.Context(), event); err != nil {
		t.Fatal(err)
	}
	var claimed store.AuditEvent
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		var ok bool
		var err error
		claimed, ok, err = tx.ClaimAuditMarker()
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v %v", ok, err)
		}
		return tx.OpenAuditAttempts(claimed, stages, clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	return claimed
}

func requireAttempts(t *testing.T, db *store.Store, taskID, key, stage, state string, attempts int) store.AuditAttempt {
	t.Helper()
	rows, err := db.AuditAttemptsFor(t.Context(), taskID, key)
	requirePublisherOK(t, err)
	for _, row := range rows {
		if row.Stage == stage {
			if row.State != state || row.Attempts != attempts {
				t.Fatalf("attempt %s state=%s attempts=%d, want %s/%d", stage, row.State, row.Attempts, state, attempts)
			}
			return row
		}
	}
	t.Fatalf("no attempt row for stage %s of %s/%s", stage, taskID, key)
	return store.AuditAttempt{}
}

func requireNoAttempts(t *testing.T, db *store.Store, taskID, key string) {
	t.Helper()
	rows, err := db.AuditAttemptsFor(t.Context(), taskID, key)
	requirePublisherOK(t, err)
	if len(rows) != 0 {
		t.Fatalf("attempt rows survived: %+v", rows)
	}
}

// requireAttemptStages pins the exact surviving stages of one identity with
// their states, so tests can hold both "the review settled" and "the
// companion still waits" in one assertion.
func requireAttemptStages(t *testing.T, db *store.Store, taskID, key string, want map[string]string) {
	t.Helper()
	rows, err := db.AuditAttemptsFor(t.Context(), taskID, key)
	requirePublisherOK(t, err)
	if len(rows) != len(want) {
		t.Fatalf("surviving stages = %+v, want %v", rows, want)
	}
	for _, row := range rows {
		if state, ok := want[row.Stage]; !ok || state != row.State {
			t.Fatalf("stage %s state = %q, want %q (all: %+v)", row.Stage, row.State, state, rows)
		}
	}
}

func requireJournalHolds(t *testing.T, db *store.Store, taskID, key string) {
	t.Helper()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		attempted, err := tx.AuditAttempted(taskID, key)
		if err != nil || !attempted {
			t.Fatalf("milestone lost its journal tombstone: %v %v", attempted, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPublisherBaselineLosesFailedMilestone reproduces the pre-#454 loss the
// durable redelivery replaces: without the opt-in, a waitable POST failure
// after the committed claim loses the milestone forever — the journal keeps
// the identity, the queue drains, and no retry ever happens, across restarts
// and even with the reconciliation transport available.
func TestPublisherBaselineLosesFailedMilestone(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	var posts int
	p := NewPublisher(db, commentFunc(func(context.Context, config.Repo, int, string) (github.Comment, error) {
		posts++
		return github.Comment{}, gitexec.WithFailureClass(
			errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
	}), nil, nil)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the milestone to be claimed")
	}
	if posts != 1 {
		t.Fatalf("posts = %d, want the single failed attempt", posts)
	}
	// The claimed identity is gone from the queue and stays gone.
	if events, err := db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("queue = %+v, %v", events, err)
	}
	requireJournalHolds(t, db, task.ID, fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead))
	// A restart with the reconciliation surface available still never
	// retries: without the opt-in the reconciliation does not run at all.
	clock := newFakeClock()
	restarted := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{ID: 404}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
	}, clock, nil)
	if restarted.ReconcileDue(ctx) {
		t.Fatal("reconciliation ran without the production opt-in")
	}
	clock.Advance(time.Hour)
	if restarted.dispatchNext(ctx) || restarted.ReconcileDue(ctx) || posts != 1 {
		t.Fatalf("lost milestone was retried: posts=%d", posts)
	}
}

// TestPublisherDurableWaitablePostDefersThenReadsBack covers the full
// waitable loop: the first POST fails waitably, the stage defers on the
// configured schedule with a sanitized cause, the backlog keeps draining,
// and the due retry reads back before writing exactly once more.
func TestPublisherDurableWaitablePostDefersThenReadsBack(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	var posts, lookups int
	var bodies []string
	p := newRetryPublisher(db, retryTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			posts++
			if posts == 1 {
				return github.Comment{}, gitexec.WithFailureClass(
					errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
			}
			bodies = append(bodies, body)
			return github.Comment{ID: int64(900 + posts)}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			lookups++
			return github.AuditCommentLookup{}, nil // conclusively absent
		},
	}, clock, nil)
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the milestone to be claimed and its stage deferred")
	}
	if posts != 1 || lookups != 0 {
		t.Fatalf("posts=%d lookups=%d, want one failed POST and no read yet", posts, lookups)
	}
	row := requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptDeferred, 1)
	if row.Cause == "" || strings.Contains(row.Cause, "\n") || row.Phase != "post comment" {
		t.Fatalf("unsanitized deferral diagnostics: %+v", row)
	}
	if !row.NextAttemptAt.Equal(clock.Now().Add(retryBackoff(1))) || !row.FirstFailedAt.Equal(clock.Now()) {
		t.Fatalf("deferral scheduled at %s, first failure %s", row.NextAttemptAt, row.FirstFailedAt)
	}

	// The backlog keeps draining while the stage waits: a second milestone
	// dispatches and settles on its own schedule.
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 9, publisherHead))
	secondKey := fmt.Sprintf("merge/pr=%d:head=%s", 9, publisherHead)
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the deferred head not to block the backlog")
	}
	requireNoAttempts(t, db, task.ID, secondKey)
	if posts != 2 {
		t.Fatalf("backlog posts = %d, want the backlog write", posts)
	}
	requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptDeferred, 1)
	requireJournalHolds(t, db, task.ID, secondKey)

	// Early reconciliation finds nothing due; the scheduled retry reads back
	// (absent) and writes exactly once more, then settles.
	if p.ReconcileDue(ctx) {
		t.Fatal("reconciled before the scheduled instant")
	}
	clock.Advance(retryBackoff(1))
	if !p.ReconcileDue(ctx) {
		t.Fatal("scheduled retry did not run")
	}
	if posts != 3 || lookups != 1 {
		t.Fatalf("posts=%d lookups=%d, want one read-back and one replay write", posts, lookups)
	}
	requireNoAttempts(t, db, task.ID, mergeKey)
	requireJournalHolds(t, db, task.ID, mergeKey)
	// The replayed body still carries the exact marker, and the settled
	// identity can never re-enter the queue. bodies[0] is the backlog
	// milestone's own write; bodies[1] is the deferred milestone's replay.
	if len(bodies) != 2 || !strings.HasSuffix(bodies[1], MarkerLine(task.ID, store.AuditMerge, mergeKey)+"\n") {
		t.Fatalf("replayed body lost the marker: %q", bodies)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.EnqueueAuditEvent(store.AuditEvent{TaskID: task.ID, Key: mergeKey, Kind: store.AuditMerge,
			PRNumber: 7, HeadSHA: publisherHead})
	}); err != nil {
		t.Fatal(err)
	}
	if events, err := db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("settled identity re-enqueued: %+v, %v", events, err)
	}
}

// TestPublisherRestartAfterClaimSettlesFromReadBack covers the shutdown
// between the committed claim and the remote call: a restart reconciles the
// unknown outcome through the marker read-back and settles a confirmed
// write without any POST; conclusive absence produces exactly one write.
func TestPublisherRestartAfterClaimSettlesFromReadBack(t *testing.T) {
	for name, found := range map[string]bool{"published": true, "absent": false} {
		t.Run(name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			clock := newFakeClock()
			mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
			crashAfterClaim(t, db, clock, store.AuditEvent{TaskID: task.ID, Key: mergeKey,
				Kind: store.AuditMerge, PRNumber: 7, HeadSHA: publisherHead}, []string{store.AuditStageComment})
			requireJournalHolds(t, db, task.ID, mergeKey)

			var posts int
			var lookedMarker string
			p := newRetryPublisher(db, retryTransport{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					posts++
					return github.Comment{ID: 777}, nil
				},
				comments: func(_ context.Context, _ config.Repo, _ int, marker string) (github.AuditCommentLookup, error) {
					lookedMarker = marker
					return github.AuditCommentLookup{Found: found, Comment: github.Comment{ID: 555}}, nil
				},
			}, clock, nil)
			// Reconciliation runs with no queue work and no wake.
			if !p.ReconcileDue(ctx) {
				t.Fatal("crashed claim was not reconciled")
			}
			if lookedMarker != MarkerLine(task.ID, store.AuditMerge, mergeKey) {
				t.Fatalf("read-back used a non-canonical marker: %q", lookedMarker)
			}
			requireNoAttempts(t, db, task.ID, mergeKey)
			requireJournalHolds(t, db, task.ID, mergeKey)
			if found {
				if posts != 0 {
					t.Fatalf("confirmed write was POSTed again: posts=%d", posts)
				}
			} else {
				if posts != 1 {
					t.Fatalf("conclusive absence did not produce exactly one write: posts=%d", posts)
				}
			}
			// The settled identity stays terminal across further cycles.
			clock.Advance(time.Hour)
			if p.ReconcileDue(ctx) || posts > 1 {
				t.Fatalf("settled milestone reconciled again: posts=%d", posts)
			}
		})
	}
}

// TestPublisherReadBackFailuresDeferAndKeepMarker covers the inconclusive
// read outcomes: typed waitable and needs_human read failures defer the
// stage on the same schedule with the marker kept, and never write.
func TestPublisherReadBackFailuresDeferAndKeepMarker(t *testing.T) {
	for name, class := range map[string]gitexec.FailureClass{
		"waitable":    gitexec.FailureWaitable,
		"needs_human": gitexec.FailureNeedsHuman,
	} {
		t.Run(name, func(t *testing.T) {
			db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			clock := newFakeClock()
			mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
			crashAfterClaim(t, db, clock, store.AuditEvent{TaskID: task.ID, Key: mergeKey,
				Kind: store.AuditMerge, PRNumber: 7, HeadSHA: publisherHead}, []string{store.AuditStageComment})
			var posts int
			p := newRetryPublisher(db, retryTransport{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					posts++
					return github.Comment{ID: 1}, nil
				},
				comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
					return github.AuditCommentLookup{}, gitexec.WithFailureClass(
						errors.New("gh: could not read username for the fixture host"), class)
				},
			}, clock, nil)
			if !p.ReconcileDue(ctx) {
				t.Fatal("the read failure was not booked")
			}
			if posts != 0 {
				t.Fatalf("inconclusive read led to a write: posts=%d", posts)
			}
			row := requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptDeferred, 1)
			if row.Phase != "audit comment read-back" || row.Cause == "" || strings.Contains(row.Cause, "\n") {
				t.Fatalf("read failure diagnostics drifted: %+v", row)
			}
			// The retry stays on the same schedule and settles through the
			// conclusive read without ever writing.
			clock.Advance(retryBackoff(1))
			requireJournalHolds(t, db, task.ID, mergeKey)
			p2 := newRetryPublisher(db, retryTransport{
				commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
					posts++
					return github.Comment{ID: 2}, nil
				},
				comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
					return github.AuditCommentLookup{Found: true, Comment: github.Comment{ID: 42}}, nil
				},
			}, clock, nil)
			if !p2.ReconcileDue(ctx) {
				t.Fatal("the scheduled read-back did not run")
			}
			if posts != 0 {
				t.Fatalf("confirmed published milestone was written: posts=%d", posts)
			}
			requireNoAttempts(t, db, task.ID, mergeKey)
		})
	}
}

// TestPublisherReadBackConflictRefusesWithoutReplay covers the definitive
// conflicting read-back evidence: the stage is refused — no replay ever,
// the sanitized diagnostics and the journal are preserved — and the
// milestone can never re-enter the queue.
func TestPublisherReadBackConflictRefusesWithoutReplay(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	crashAfterClaim(t, db, clock, store.AuditEvent{TaskID: task.ID, Key: mergeKey,
		Kind: store.AuditMerge, PRNumber: 7, HeadSHA: publisherHead}, []string{store.AuditStageComment})
	var logs bytes.Buffer
	var posts int
	p := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{ID: 1}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, gitexec.WithFailureClass(
				errors.New("audit comment lookup: audit marker matched multiple milestone comments"),
				gitexec.FailureDeterministic)
		},
	}, clock, &logs)
	if !p.ReconcileDue(ctx) {
		t.Fatal("the conflicting evidence was not booked")
	}
	if posts != 0 {
		t.Fatalf("conflicting evidence led to a write: posts=%d", posts)
	}
	row := requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptRefused, 1)
	// The raw conflicting-evidence text stays withheld by the outbound
	// envelope; the persisted tombstone keeps the bounded single-line label
	// and the phase.
	if row.Cause == "" || strings.Contains(row.Cause, "\n") || row.Phase != "audit comment read-back" {
		t.Fatalf("refusal diagnostics drifted: %+v", row)
	}
	if !strings.Contains(logs.String(), "audit comment read-back") ||
		!strings.Contains(logs.String(), "withheld") {
		t.Fatalf("refusal diagnostics missing from the log: %q", logs.String())
	}
	requireJournalHolds(t, db, task.ID, mergeKey)
	// The refused stage is never selected again.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) || posts != 0 {
		t.Fatalf("refused stage replayed: posts=%d", posts)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.EnqueueAuditEvent(store.AuditEvent{TaskID: task.ID, Key: mergeKey, Kind: store.AuditMerge,
			PRNumber: 7, HeadSHA: publisherHead})
	}); err != nil {
		t.Fatal(err)
	}
	if events, err := db.AuditEvents(ctx, 10); err != nil || len(events) != 0 {
		t.Fatalf("refused identity re-enqueued: %+v, %v", events, err)
	}
}

// TestPublisherDeterministic4xxPostRefuses covers the deterministic 4xx
// rejection path: one POST, refused forever, existing log diagnostics, and
// no replay across restarts or clock advancement.
func TestPublisherDeterministic4xxPostRefuses(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	const secret = "fixtureRetryCredential"
	var logs bytes.Buffer
	var posts, lookups int
	p := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{}, gitexec.WithFailureClass(
				errors.New("gh: could not add comment (HTTP 422): token "+secret),
				gitexec.FailureDeterministic)
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			lookups++
			return github.AuditCommentLookup{}, nil
		},
	}, clock, &logs)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the milestone to be claimed and refused")
	}
	if posts != 1 || lookups != 0 {
		t.Fatalf("posts=%d lookups=%d, want one refused POST", posts, lookups)
	}
	requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptRefused, 1)
	requireJournalHolds(t, db, task.ID, mergeKey)
	if !strings.Contains(logs.String(), "post comment") || strings.Contains(logs.String(), secret) {
		t.Fatalf("refusal diagnostics leaked or lost their phase: %q", logs.String())
	}
	// Deterministic refusals never replay, across clocks, restarts and
	// reconciliation passes.
	clock.Advance(time.Hour)
	restarted := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{ID: 2}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			lookups++
			return github.AuditCommentLookup{}, nil
		},
	}, clock, nil)
	if restarted.ReconcileDue(ctx) || posts != 1 || lookups != 0 {
		t.Fatalf("deterministic refusal replayed: posts=%d lookups=%d", posts, lookups)
	}
}

// TestPublisherAmbiguousCommentAckDefers covers the ambiguous
// successful-looking acknowledgement: a comment response without a positive
// identity is never trusted — the stage defers and settles through the
// marker read-back instead of a second write.
func TestPublisherAmbiguousCommentAckDefers(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	var posts, lookups int
	p := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			return github.Comment{}, nil // successful-looking, but no identity
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			lookups++
			return github.AuditCommentLookup{Found: true, Comment: github.Comment{ID: 8128}}, nil
		},
	}, clock, nil)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the milestone to be claimed")
	}
	requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptDeferred, 1)
	if posts != 1 || lookups != 0 {
		t.Fatalf("posts=%d lookups=%d, want one untrusted POST", posts, lookups)
	}
	clock.Advance(retryBackoff(1))
	if !p.ReconcileDue(ctx) {
		t.Fatal("the deferred ambiguous ack was not reconciled")
	}
	if posts != 1 || lookups != 1 {
		t.Fatalf("posts=%d lookups=%d, want the read-back to settle without a write", posts, lookups)
	}
	requireNoAttempts(t, db, task.ID, mergeKey)
	requireJournalHolds(t, db, task.ID, mergeKey)
}

// TestPublisherReviewStagesIndependentAcrossRestart covers the Lead's
// explicit window: the review write settles and the companion comment fails
// waitably. A restart must never repeat the review write, must settle it
// from the read-back, and must produce exactly one companion comment whose
// body reports the confirmed review identity.
func TestPublisherReviewStagesIndependentAcrossRestart(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	reviewKey := "review/run=24"
	var reviewPosts, companionPosts, reviewLookups, commentLookups int
	transport := fullReviewTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			companionPosts++
			return github.Comment{}, gitexec.WithFailureClass(
				errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			return github.PRReviewResult{ID: 77}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			commentLookups++
			return github.AuditCommentLookup{}, nil // companion conclusively absent
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			reviewLookups++
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}
	p := newRetryPublisher(db, transport, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed with both stages open")
	}
	if reviewPosts != 1 {
		t.Fatalf("review writes = %d, want exactly one", reviewPosts)
	}
	// The review stage settled through its success; the companion deferred.
	requireAttemptStages(t, db, task.ID, reviewKey, map[string]string{
		store.AuditStageComment: store.AuditAttemptDeferred,
	})
	row := requireAttempts(t, db, task.ID, reviewKey, store.AuditStageComment, store.AuditAttemptDeferred, 1)
	if row.Phase != "post review status to issue" {
		t.Fatalf("companion deferral phase = %q", row.Phase)
	}
	if reviewLookups != 0 || commentLookups != 0 {
		t.Fatalf("fresh dispatch read: reviews=%d comments=%d", reviewLookups, commentLookups)
	}

	// Restart: the review row is settled, the companion is due behind the
	// schedule. The companion read-back proves absence; the write happens
	// once, reporting the confirmed review identity from its own read-back.
	clock.Advance(retryBackoff(1))
	var companionBodies []string
	restarted := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			companionPosts++
			companionBodies = append(companionBodies, body)
			return github.Comment{ID: 91}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			return github.PRReviewResult{ID: 78}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			commentLookups++
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			reviewLookups++
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}, clock, nil)
	if !restarted.ReconcileDue(ctx) {
		t.Fatal("the deferred companion was not reconciled")
	}
	if reviewPosts != 1 {
		t.Fatalf("the settled review write was repeated across restart: %d", reviewPosts)
	}
	if companionPosts != 2 || companionBodies[len(companionBodies)-1] == "" ||
		!strings.Contains(companionBodies[len(companionBodies)-1], "#pullrequestreview-77") {
		t.Fatalf("companion wrote %d times without the confirmed identity: %q", companionPosts-1, companionBodies)
	}
	requireNoAttempts(t, db, task.ID, reviewKey)
	requireJournalHolds(t, db, task.ID, reviewKey)
	// Terminal: no further reconciliation touches either stage.
	clock.Advance(time.Hour)
	if restarted.ReconcileDue(ctx) || reviewPosts != 1 || companionPosts != 2 {
		t.Fatalf("settled stages reconciled again: reviews=%d companions=%d", reviewPosts, companionPosts)
	}
}

// TestPublisherReviewCrashBetweenStagesWritesCompanionOnce covers the exact
// crash window the durable staging exists for: the review settles and the
// process stops before the companion comment settles. The restart must
// write the companion exactly once and never repeat the review.
func TestPublisherReviewCrashBetweenStagesWritesCompanionOnce(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	clock := newFakeClock()
	reviewKey := "review/run=24"
	var reviewPosts, companionPosts int
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			companionPosts++
			t.Error("companion posted after the review stage crashed the dispatch")
			return github.Comment{ID: 1}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			// The process stops right here: the dispatch context dies under
			// the successful review write, before the companion stage runs.
			cancel()
			return github.PRReviewResult{ID: 77}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(t.Context(), task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	if reviewPosts != 1 || companionPosts != 0 {
		t.Fatalf("crash window posts: reviews=%d companions=%d", reviewPosts, companionPosts)
	}
	// The review stage settled durably; the companion stayed pending.
	requireAttemptStages(t, db, task.ID, reviewKey, map[string]string{
		store.AuditStageComment: store.AuditAttemptPending,
	})
	requireAttempts(t, db, task.ID, reviewKey, store.AuditStageComment, store.AuditAttemptPending, 0)

	// Restart: the companion reconciles once, reporting the review confirmed
	// through its own read-back; the review write is never repeated.
	restartCtx := t.Context()
	var companionBodies []string
	restarted := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			companionPosts++
			companionBodies = append(companionBodies, body)
			return github.Comment{ID: 92}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			return github.PRReviewResult{ID: 79}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}, clock, nil)
	if !restarted.ReconcileDue(restartCtx) {
		t.Fatal("the pending companion was not reconciled after the crash")
	}
	if reviewPosts != 1 {
		t.Fatalf("the settled review write was repeated after the crash: %d", reviewPosts)
	}
	if companionPosts != 1 || len(companionBodies) != 1 ||
		!strings.Contains(companionBodies[0], "#pullrequestreview-77") {
		t.Fatalf("companion wrote %+v without the confirmed review identity", companionBodies)
	}
	requireNoAttempts(t, db, task.ID, reviewKey)
	requireJournalHolds(t, db, task.ID, reviewKey)
}

// TestPublisherAmbiguousReviewAckDefersToReadBack covers the review write
// whose acknowledgement looks successful but carries no identity: the stage
// defers and settles through the review read-back, the companion reporting
// the confirmed review once it is known.
func TestPublisherAmbiguousReviewAckDefersToReadBack(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	reviewKey := "review/run=24"
	var reviewPosts, reviewLookups int
	p := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			t.Error("the companion posted while its review stage was unresolved")
			return github.Comment{ID: 1}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			return github.PRReviewResult{}, nil // ambiguous: no identity
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			reviewLookups++
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}, clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	requireAttempts(t, db, task.ID, reviewKey, store.AuditStageReview, store.AuditAttemptDeferred, 1)
	// The companion stayed parked behind its unresolved review.
	requireAttempts(t, db, task.ID, reviewKey, store.AuditStageComment, store.AuditAttemptPending, 0)
	// The scheduled read-back settles the review without a second write; the
	// companion then posts once with the confirmed identity.
	clock.Advance(retryBackoff(1))
	var companionBodies []string
	restarted := newRetryPublisher(db, fullReviewTransport{
		commentFunc: func(_ context.Context, _ config.Repo, _ int, body string) (github.Comment, error) {
			companionBodies = append(companionBodies, body)
			return github.Comment{ID: 93}, nil
		},
		publish: func(context.Context, config.Repo, int, github.PRReviewRequest) (github.PRReviewResult, error) {
			reviewPosts++
			return github.PRReviewResult{ID: 78}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
		reviews: func(context.Context, config.Repo, int, string, string) (github.AuditReviewLookup, error) {
			reviewLookups++
			return github.AuditReviewLookup{Found: true, ID: 77, State: "APPROVED"}, nil
		},
	}, clock, nil)
	if !restarted.ReconcileDue(ctx) {
		t.Fatal("the ambiguous review ack was not reconciled")
	}
	if reviewPosts != 1 || reviewLookups != 2 {
		// Two lookups: the review stage's settle read-back and the companion
		// status resolution; both pure reads, one write.
		t.Fatalf("review writes=%d lookups=%d, want the read-back to settle", reviewPosts, reviewLookups)
	}
	if len(companionBodies) != 1 || !strings.Contains(companionBodies[0], "#pullrequestreview-77") {
		t.Fatalf("companion bodies = %q", companionBodies)
	}
	requireNoAttempts(t, db, task.ID, reviewKey)
}

// TestPublisherReadBackParityThroughActualVenue pins the renderer/validator
// parity end to end: the canonical marker line this package renders is
// accepted, matched and ownership-verified by the production GitHub client
// over the real gh venue, so a durable replay decision rests on the same
// evidence grammar the publisher writes.
func TestPublisherReadBackParityThroughActualVenue(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	marker := MarkerLine(task.ID, store.AuditMerge, mergeKey)
	t.Setenv("PARITY_CALLS", filepath.Join(dir, "calls"))
	t.Setenv("PARITY_MARKER", marker)
	fakeGH(t, `
printf '%s %s\n' "$6" "$4" >> "$PARITY_CALLS"
case "$4:$6" in
  'user:GET')
    printf '%s\n' 'cv-fixture-bot' ;;
  'repos/org/repo/issues/8/comments?per_page=100&page=1:GET')
    printf '%s' '[{"id":5150,"user":{"login":"cv-fixture-bot"},"body":"unrelated prose\n'"$PARITY_MARKER"'\n","issue_url":"https://api.github.com/repos/org/repo/issues/8"}]' ;;
  *)
    printf '%s' '{"id":999}' ;;
esac
`)
	crashAfterClaim(t, db, clock, store.AuditEvent{TaskID: task.ID, Key: mergeKey,
		Kind: store.AuditMerge, PRNumber: 7, HeadSHA: publisherHead}, []string{store.AuditStageComment})
	p := newRetryPublisher(db, github.New(nil), clock, nil)
	if !p.ReconcileDue(ctx) {
		t.Fatal("the venue-backed read-back did not settle the crashed claim")
	}
	requireNoAttempts(t, db, task.ID, mergeKey)
	requireJournalHolds(t, db, task.ID, mergeKey)
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if string(calls) != "GET repos/org/repo/issues/8/comments?per_page=100&page=1\nGET user\n" {
		t.Fatalf("venue calls = %q, want the comments read and the ownership read only", calls)
	}
}

// eventually polls cond until it holds or the test times out, so tests can
// drive the real Run loop without fixed sleeps.
func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for the publisher loop")
}

// TestPublisherRunDrainsDeferredRedelivery drives the whole loop: Run
// dispatches (the first POST fails waitably), the stage defers, and — after
// the schedule elapses on the pinned clock — the loop's own reconciliation
// reads back (absent) and writes exactly once more.
func TestPublisherRunDrainsDeferredRedelivery(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	var posts int
	p := newRetryPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			if posts == 1 {
				return github.Comment{}, gitexec.WithFailureClass(
					errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
			}
			return github.Comment{ID: int64(900 + posts)}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			return github.AuditCommentLookup{}, nil
		},
	}, clock, nil)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	done := startPublisher(ctx, p)
	requirePublisherOK(t, p.EnqueueMerge(ctx, task, 7, publisherHead))
	eventually(t, func() bool {
		rows, err := db.AuditAttemptsFor(t.Context(), task.ID, mergeKey)
		return err == nil && len(rows) == 1 && rows[0].State == store.AuditAttemptDeferred && rows[0].Attempts == 1
	})
	if posts != 1 {
		t.Fatalf("posts = %d, want the single failed attempt", posts)
	}
	clock.Advance(retryBackoff(1))
	p.Wake()
	eventually(t, func() bool {
		rows, err := db.AuditAttemptsFor(t.Context(), task.ID, mergeKey)
		return err == nil && len(rows) == 0 && posts == 2
	})
	requireJournalHolds(t, db, task.ID, mergeKey)
	stop()
	<-done
}

// seedReconcileMilestone pauses the task behind an open reconcile attention
// and returns the exact milestone identity the pause claims: the attention
// revision is the milestone's round, and the stored claim predicate matches
// on exactly that pair.
func seedReconcileMilestone(t *testing.T, db *store.Store, taskID string) (store.AuditEvent, int64) {
	t.Helper()
	ctx := t.Context()
	requirePublisherOK(t, db.SetAttention(ctx, taskID, store.Reviewing, store.Reconcile, store.AttentionReconcile, "pending remote operation"))
	attention, err := db.OpenAttention(ctx, taskID)
	requirePublisherOK(t, err)
	if attention.Kind != store.AttentionReconcile || attention.Revision <= 0 {
		t.Fatalf("seeded attention drifted: %+v", attention)
	}
	return store.AuditEvent{TaskID: taskID, Key: ReconcileMarkerKey(attention.Revision),
		Kind: store.AuditReconcile, Round: attention.Revision}, attention.Revision
}

// resolveOpenAttention closes the task's open attention the way a human
// decision would, without creating a replacement.
func resolveOpenAttention(t *testing.T, db *store.Store, taskID, response string) {
	t.Helper()
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		attention, err := tx.OpenAttention(taskID)
		if err != nil {
			return err
		}
		return tx.ResolveAttention(attention, "fixture", response)
	}); err != nil {
		t.Fatal(err)
	}
}

// TestPublisherReconcileReplayGatesOnExactOpenAttention pins the stored
// reconcile claim predicate on the replay path: a milestone whose exact open
// attention was closed or replaced never reads back against the venue a
// second time and never replays its POST, both when the attention moved
// before the retry and while the lookup itself was running.
func TestPublisherReconcileReplayGatesOnExactOpenAttention(t *testing.T) {
	t.Run("closed between failed claim and retry", func(t *testing.T) {
		db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
		task := seedPublisherTask(t, db)
		ctx := t.Context()
		clock := newFakeClock()
		event, _ := seedReconcileMilestone(t, db, task.ID)
		var posts, lookups int
		p := newRetryPublisher(db, retryTransport{
			commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
				posts++
				return github.Comment{}, gitexec.WithFailureClass(
					errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
			},
			comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
				lookups++
				return github.AuditCommentLookup{}, nil
			},
		}, clock, nil)
		requirePublisherOK(t, db.EnqueueAuditEvent(ctx, event))
		if !p.dispatchNext(ctx) {
			t.Fatal("expected the pause milestone to be claimed and deferred")
		}
		if posts != 1 || lookups != 0 {
			t.Fatalf("posts=%d lookups=%d, want the single failed POST", posts, lookups)
		}
		requireAttempts(t, db, task.ID, event.Key, store.AuditStageComment, store.AuditAttemptDeferred, 1)
		// The human closes the pause; the milestone's exact attention is gone.
		resolveOpenAttention(t, db, task.ID, "resolved by hand")
		clock.Advance(retryBackoff(1))
		if !p.ReconcileDue(ctx) {
			t.Fatal("the stale pause milestone was not retired")
		}
		if posts != 1 || lookups != 0 {
			t.Fatalf("second POST or lookup after the attention closed: posts=%d lookups=%d", posts, lookups)
		}
		// The consumed retry cycle that discovered the closed attention is
		// counted like any other attempt; nothing else runs afterwards.
		row := requireAttempts(t, db, task.ID, event.Key, store.AuditStageComment, store.AuditAttemptRefused, 2)
		if row.Cause == "" || row.Phase != "audit redelivery" {
			t.Fatalf("stale-milestone refusal diagnostics drifted: %+v", row)
		}
		requireJournalHolds(t, db, task.ID, event.Key)
		clock.Advance(time.Hour)
		if p.ReconcileDue(ctx) || posts != 1 {
			t.Fatalf("refused pause milestone replayed: posts=%d", posts)
		}
	})

	t.Run("replaced between failed claim and retry", func(t *testing.T) {
		db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
		task := seedPublisherTask(t, db)
		ctx := t.Context()
		clock := newFakeClock()
		event, revision := seedReconcileMilestone(t, db, task.ID)
		var posts int
		p := newRetryPublisher(db, retryTransport{
			commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
				posts++
				return github.Comment{}, gitexec.WithFailureClass(
					errors.New("gh: connection reset by peer"), gitexec.FailureWaitable)
			},
			comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
				return github.AuditCommentLookup{}, nil
			},
		}, clock, nil)
		requirePublisherOK(t, db.EnqueueAuditEvent(ctx, event))
		if !p.dispatchNext(ctx) {
			t.Fatal("expected the pause milestone to be claimed and deferred")
		}
		// A new pause replaces the old blocker at a later revision.
		requirePublisherOK(t, db.SetAttention(ctx, task.ID, store.Reconcile, store.Reconcile, store.AttentionReconcile, "a different pending operation"))
		attention, err := db.OpenAttention(ctx, task.ID)
		requirePublisherOK(t, err)
		if attention.Revision <= revision {
			t.Fatalf("replacement did not move the revision: %d", attention.Revision)
		}
		clock.Advance(retryBackoff(1))
		if !p.ReconcileDue(ctx) {
			t.Fatal("the superseded pause milestone was not retired")
		}
		if posts != 1 {
			t.Fatalf("superseded pause milestone replayed: posts=%d", posts)
		}
		requireAttempts(t, db, task.ID, event.Key, store.AuditStageComment, store.AuditAttemptRefused, 2)
	})

	t.Run("replaced during the lookup", func(t *testing.T) {
		db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
		task := seedPublisherTask(t, db)
		ctx := t.Context()
		clock := newFakeClock()
		event, _ := seedReconcileMilestone(t, db, task.ID)
		var posts, lookups int
		p := newRetryPublisher(db, retryTransport{
			commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
				posts++
				return github.Comment{ID: 1}, nil
			},
			comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
				lookups++
				// The attention moves while the read-back is in flight; the
				// conclusive absence below must not authorize the write.
				requirePublisherOK(t, db.SetAttention(ctx, task.ID, store.Reconcile, store.Reconcile, store.AttentionReconcile, "moved during lookup"))
				return github.AuditCommentLookup{}, nil
			},
		}, clock, nil)
		crashAfterClaim(t, db, clock, event, []string{store.AuditStageComment})
		if !p.ReconcileDue(ctx) {
			t.Fatal("the attempt was not reconciled")
		}
		if posts != 0 || lookups != 1 {
			t.Fatalf("posts=%d lookups=%d, want the read-back to run and the write to be refused", posts, lookups)
		}
		requireAttempts(t, db, task.ID, event.Key, store.AuditStageComment, store.AuditAttemptRefused, 1)
		requireJournalHolds(t, db, task.ID, event.Key)
	})

	t.Run("matching attention still replays once", func(t *testing.T) {
		db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
		task := seedPublisherTask(t, db)
		ctx := t.Context()
		clock := newFakeClock()
		event, _ := seedReconcileMilestone(t, db, task.ID)
		var posts, lookups int
		p := newRetryPublisher(db, retryTransport{
			commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
				posts++
				return github.Comment{ID: 2}, nil
			},
			comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
				lookups++
				return github.AuditCommentLookup{}, nil
			},
		}, clock, nil)
		crashAfterClaim(t, db, clock, event, []string{store.AuditStageComment})
		if !p.ReconcileDue(ctx) {
			t.Fatal("the authorized pause milestone was not reconciled")
		}
		if posts != 1 || lookups != 1 {
			t.Fatalf("posts=%d lookups=%d, want the gated single write", posts, lookups)
		}
		requireNoAttempts(t, db, task.ID, event.Key)
		requireJournalHolds(t, db, task.ID, event.Key)
	})
}

// TestPublisherReplayNeverSubstitutesDriftedTarget pins the no-substitution
// rule: when the resolved routing drifts while the read-back runs, the
// replay refuses instead of writing to a different target than the one the
// read-back proved absent.
func TestPublisherReplayNeverSubstitutesDriftedTarget(t *testing.T) {
	db := openPublisherStore(t, filepath.Join(t.TempDir(), "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	mergeKey := fmt.Sprintf("merge/pr=%d:head=%s", 7, publisherHead)
	crashAfterClaim(t, db, clock, store.AuditEvent{TaskID: task.ID, Key: mergeKey,
		Kind: store.AuditMerge, PRNumber: 7, HeadSHA: publisherHead}, []string{store.AuditStageComment})
	var posts, lookups, resolves int
	var logger bytes.Buffer
	p := NewPublisher(db, retryTransport{
		commentFunc: func(context.Context, config.Repo, int, string) (github.Comment, error) {
			posts++
			t.Error("the replay wrote to a target the read-back did not prove")
			return github.Comment{ID: 1}, nil
		},
		comments: func(context.Context, config.Repo, int, string) (github.AuditCommentLookup, error) {
			lookups++
			return github.AuditCommentLookup{}, nil
		},
	}, func(context.Context, string) (config.Repo, error) {
		resolves++
		if resolves == 1 {
			return config.Repo{Repo: "org/repo"}, nil
		}
		// The routing moves while the lookup runs.
		return config.Repo{Repo: "other/repo"}, nil
	}, slog.New(slog.NewTextHandler(&logger, nil)))
	p.ExternalBackoff = retryBackoff
	p.now = clock.Now
	if !p.ReconcileDue(ctx) {
		t.Fatal("the drifted replay was not retired")
	}
	if posts != 0 || lookups != 1 {
		t.Fatalf("posts=%d lookups=%d, want the lookup to run and the write to be refused", posts, lookups)
	}
	requireAttempts(t, db, task.ID, mergeKey, store.AuditStageComment, store.AuditAttemptRefused, 1)
}

// denialFixture runs one native PR review submission through the production
// GitHub adapter over a fake gh whose reviews POST answers HTTP 422 with a
// non-restriction validation message, and returns the result, the error and
// the recorded gh calls.
func denialFixture(t *testing.T, exitZero bool) (github.PRReviewResult, error, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DENIAL_CALLS", filepath.Join(dir, "calls"))
	framing := `printf 'HTTP/1.1 422 Unprocessable Entity\r\nContent-Type: application/json\r\n\r\n{"message":"Validation Failed","errors":[{"message":"required status check is failing"}]}'`
	ghBody := `
printf '%s %s\n' "$6" "$4" >> "$DENIAL_CALLS"
case "$4:$6" in
  'repos/org/repo/pulls/7:GET')
    printf '%s' '{"head":{"sha":"` + publisherHead + `"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
  'repos/org/repo/pulls/7/reviews:POST')
    ` + framing + `
    printf '%s\n' 'gh: HTTP 422: Validation Failed' >&2
    exit 1 ;;
  *) exit 21 ;;
esac
`
	if exitZero {
		// A venue that acknowledges the denial but exits zero: no CLI failure
		// evidence exists, only the included response status.
		ghBody = strings.Replace(ghBody, "    exit 1 ;;", "    ;;", 1)
		ghBody = strings.Replace(ghBody, "printf '%s\\n' 'gh: HTTP 422: Validation Failed' >&2\n", "", 1)
	}
	fakeGH(t, ghBody)
	client := github.New(nil)
	marker := MarkerLine("task-1", store.AuditReview, "review/run=24")
	request := codehost.ChangeReviewRequest{Head: publisherHead, Event: "APPROVE",
		Body: "fixture review body", Marker: marker}
	result, err := client.PublishPRReview(t.Context(), config.Repo{Repo: "org/repo"}, 7, request)
	calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, readErr)
	return result, err, string(calls)
}

// TestPRReviewDenialClassSurvivesThroughAdapter pins the adapter's typed
// deterministic rejection reaching the durable classifier: both the CLI-error
// denial and the exit-zero acknowledged denial surface as
// *github.PRReviewRejectionError with a proven status and structured detail,
// never as an uncertain write, and never run the self-review fallback.
func TestPRReviewDenialClassSurvivesThroughAdapter(t *testing.T) {
	t.Run("typed 422 denial via the CLI failure evidence", func(t *testing.T) {
		result, err, calls := denialFixture(t, false)
		if err == nil || result.ID != 0 {
			t.Fatalf("denial not surfaced: result=%+v err=%v", result, err)
		}
		var uncertain *github.PRReviewUncertainError
		if errors.As(err, &uncertain) {
			t.Fatalf("a definitive 4xx rejection surfaced as an uncertain write: %v", err)
		}
		var rejection *github.PRReviewRejectionError
		if !errors.As(err, &rejection) {
			t.Fatalf("definite 422 denial is not a typed rejection: %T: %v", err, err)
		}
		if status, detail := rejection.Rejection(); status != 422 ||
			!strings.Contains(detail, "required status check is failing") {
			t.Fatalf("Rejection() = (%d, %q)", status, detail)
		}
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("422 denial lost its deterministic class: class=%q ok=%v (%v)", class, ok, err)
		}
		if strings.Count(calls, "POST repos/org/repo/pulls/7/reviews") != 1 {
			t.Fatalf("the non-restriction denial ran the fallback POSTs: %q", calls)
		}
		if !strings.Contains(calls, "GET repos/org/repo/pulls/7") {
			t.Fatalf("submission skipped its revision snapshot read: %q", calls)
		}
	})

	t.Run("acknowledged 422 without a CLI exit status", func(t *testing.T) {
		result, err, calls := denialFixture(t, true)
		if err == nil || result.ID != 0 {
			t.Fatalf("acknowledged denial not surfaced: result=%+v err=%v", result, err)
		}
		var uncertain *github.PRReviewUncertainError
		if errors.As(err, &uncertain) {
			t.Fatalf("exit-zero rejection surfaced as an uncertain write: %v", err)
		}
		var rejection *github.PRReviewRejectionError
		if !errors.As(err, &rejection) {
			t.Fatalf("exit-zero denial is not a typed rejection: %T: %v", err, err)
		}
		if status, detail := rejection.Rejection(); status != 422 ||
			!strings.Contains(detail, "required status check is failing") {
			t.Fatalf("Rejection() = (%d, %q)", status, detail)
		}
		// The framed rejection is deterministic even without CLI failure
		// evidence: a proven refusal refuses the stage terminally and is
		// never read back or replayed.
		if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureDeterministic {
			t.Fatalf("exit-zero rejection lost its deterministic class: class=%q ok=%v (%v)", class, ok, err)
		}
		if strings.Count(calls, "POST repos/org/repo/pulls/7/reviews") != 1 {
			t.Fatalf("acknowledged denial replayed the write: %q", calls)
		}
	})
}

// TestPublisherReviewDeterministic422RefusesWithoutReplay drives the whole
// durable stage path through the production adapter: a rejected review POST
// (HTTP 422, non-restriction message) refuses the review stage — the
// companion still posts its unconfirmed status — and no lookup or replay
// ever runs for the refused stage.
func TestPublisherReviewDeterministic422RefusesWithoutReplay(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	reviewKey := "review/run=24"
	t.Setenv("DENIAL_CALLS", filepath.Join(dir, "calls"))
	fakeGH(t, `
printf '%s %s\n' "$6" "$4" >> "$DENIAL_CALLS"
case "$4:$6" in
  'repos/org/repo/pulls/7:GET')
    printf '%s' '{"head":{"sha":"`+publisherHead+`"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
  'repos/org/repo/pulls/7/reviews:POST')
    printf 'HTTP/1.1 422 Unprocessable Entity\r\nContent-Type: application/json\r\n\r\n{"message":"Validation Failed","errors":[{"message":"required status check is failing"}]}'
    printf '%s\n' 'gh: HTTP 422: Validation Failed' >&2
    exit 1 ;;
  'repos/org/repo/issues/8/comments:POST')
    printf '%s' '{"id":410}' ;;
  *) exit 21 ;;
esac
`)
	p := newRetryPublisher(db, github.New(nil), clock, nil)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	// The review stage refused on the typed denial; the companion posted its
	// unconfirmed status exactly like the single-shot dispatch. The refused
	// review row stays as the terminal diagnostic tombstone.
	requireAttemptStages(t, db, task.ID, reviewKey, map[string]string{
		store.AuditStageReview: store.AuditAttemptRefused,
	})
	requireAttempts(t, db, task.ID, reviewKey, store.AuditStageReview, store.AuditAttemptRefused, 1)
	requireJournalHolds(t, db, task.ID, reviewKey)
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 {
		t.Fatalf("review POST count = %q", calls)
	}
	// No read-back lookup ran: the refused stage is terminal and the settled
	// companion needs none. (The revision snapshot read before the POST is
	// the submission's own read, not a reconciliation lookup.)
	if strings.Contains(string(calls), "reviews?per_page=") {
		t.Fatalf("refused stage was read back: %q", calls)
	}
	// Nothing replays across clocks or reconciliation passes.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) {
		t.Fatal("a refused stage came due")
	}
	calls, err = os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if strings.Contains(string(calls), "reviews?per_page=") || strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 {
		t.Fatalf("refused stage replayed after the clock advanced: %q", calls)
	}
}

// TestPublisherReviewPermission403RefusesTerminallyThroughAdapter drives an
// explicit permission refusal through the real GitHub adapter and the durable
// publisher: the adapter keeps the needs_human CLI class on a proven 403
// rejection, and audit must still refuse the stage terminally instead of
// parking it for an automatic repost. The companion reports the safe reason,
// no review read-back runs and no POST replays.
func TestPublisherReviewPermission403RefusesTerminallyThroughAdapter(t *testing.T) {
	dir := t.TempDir()
	db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
	task := seedPublisherTask(t, db)
	ctx := t.Context()
	clock := newFakeClock()
	key := "review/run=24"
	t.Setenv("GRANT_CALLS", filepath.Join(dir, "calls"))
	commentsPath := filepath.Join(dir, "comments")
	t.Setenv("GRANT_COMMENTS", commentsPath)
	fakeGH(t, `
printf '%s %s
' "$6" "$4" >> "$GRANT_CALLS"
case "$4:$6" in
  'repos/org/repo/pulls/7:GET')
    printf '%s' '{"head":{"sha":"`+publisherHead+`"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
  'repos/org/repo/pulls/7/reviews:POST')
    printf 'HTTP/1.1 403 Forbidden\r\nContent-Type: application/json\r\n\r\n{"message":"Resource not accessible by integration"}'
    printf '%s\n' 'gh: Resource not accessible by integration (HTTP 403)' >&2
    exit 1 ;;
  'repos/org/repo/issues/8/comments:POST')
    printf '%s' "$8" >> "$GRANT_COMMENTS"
    printf '%s' '{"id":420}' ;;
  *) exit 21 ;;
esac
`)
	var logs bytes.Buffer
	p := newRetryPublisher(db, github.New(nil), clock, &logs)
	requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
		review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
	if !p.dispatchNext(ctx) {
		t.Fatal("expected the review to be claimed")
	}
	row := requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptRefused, 1)
	const cause = "GitHub refused the review submission (HTTP 403): Resource not accessible by integration"
	if row.Phase != reviewRefusalPhase || row.Cause != cause {
		t.Fatalf("permission refusal = phase %q cause %q", row.Phase, row.Cause)
	}
	requireJournalHolds(t, db, task.ID, key)
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 ||
		strings.Contains(string(calls), "reviews?per_page=") {
		t.Fatalf("permission refusal read back or replayed: %q", calls)
	}
	body, err := os.ReadFile(commentsPath)
	requirePublisherOK(t, err)
	if !strings.Contains(string(body), cause) ||
		strings.Contains(string(body), "publication could not be confirmed") ||
		strings.Contains(string(body), "#pullrequestreview-") {
		t.Fatalf("companion body = %q", body)
	}
	// Never parked for an automatic repost.
	clock.Advance(24 * time.Hour)
	if p.ReconcileDue(ctx) {
		t.Fatal("a terminal permission refusal came due")
	}
	calls, err = os.ReadFile(filepath.Join(dir, "calls"))
	requirePublisherOK(t, err)
	if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 ||
		strings.Contains(string(calls), "reviews?per_page=") {
		t.Fatalf("permission refusal replayed after the clock advanced: %q", calls)
	}
	if strings.Contains(logs.String(), "Resource not accessible by integration") == false {
		t.Fatalf("safe refusal reason missing from diagnostics: %s", logs.String())
	}
}

// TestPublisherReviewUncertainWriteWithDeterministicCLIStaysPending keeps an
// uncertain native write pending even when the write chain carries a
// deterministic CLI cause. A subsequent failed or conflicting exact-marker
// read-back can never replay the review POST, elevate the outcome to a
// definite POST refusal, or let the companion claim success; the safe
// read-back phase/status/cause and bounded redaction are asserted.
func TestPublisherReviewUncertainWriteWithDeterministicCLIStaysPending(t *testing.T) {
	const secret = "fixtureUncertainSecret"
	marker := MarkerLine("task-1", store.AuditReview, "review/run=24")
	conflictJSON := fmt.Sprintf(`[{"id":91,"commit_id":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","state":"APPROVED","body":%q,"user":{"login":"clickvibe-bot"}}]`,
		"stale review\n\n"+marker)
	cases := []struct {
		name         string
		readSnippet  string
		wantRefused  bool
		wantComments int
	}{
		{"conflicting exact-marker read", "printf '%s' '" + conflictJSON + "'", true, 1},
		{"failed exact-marker read", "printf '%s\\n' 'gh: Resource not accessible by integration (HTTP 403)' >&2\n    exit 1", false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			db := openPublisherStore(t, filepath.Join(dir, "daemon.db"))
			task := seedPublisherTask(t, db)
			ctx := t.Context()
			clock := newFakeClock()
			key := "review/run=24"
			t.Setenv("UNCERTAIN_CALLS", filepath.Join(dir, "calls"))
			commentsPath := filepath.Join(dir, "comments")
			t.Setenv("UNCERTAIN_COMMENTS", commentsPath)
			script := `
printf '%s %s\n' "$6" "$4" >> "$UNCERTAIN_CALLS"
case "$4:$6" in
  'repos/org/repo/pulls/7:GET')
    printf '%s' '{"head":{"sha":"__HEAD__"},"base":{"sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}' ;;
  'repos/org/repo/pulls/7/reviews:POST')
    printf '%s\n' 'gh: Validation Failed (HTTP 422) Authorization: Bearer ` + secret + `' >&2
    exit 1 ;;
  'repos/org/repo/pulls/7/reviews?per_page=100&page=1:GET')
    __READ__ ;;
  'repos/org/repo/issues/8/comments?per_page=100&page=1:GET')
    printf '%s' '[]' ;;
  'repos/org/repo/issues/8/comments:POST')
    printf '%s' "$8" >> "$UNCERTAIN_COMMENTS"
    printf '%s' '{"id":421}' ;;
  *) exit 21 ;;
esac
`
			script = strings.ReplaceAll(script, "__HEAD__", publisherHead)
			script = strings.ReplaceAll(script, "__READ__", tc.readSnippet)
			fakeGH(t, script)
			var logs bytes.Buffer
			p := newRetryPublisher(db, github.New(nil), clock, &logs)
			requirePublisherOK(t, p.EnqueueReview(ctx, task, 24, 2, 7, publisherHead,
				review.Verdict{Decision: review.Approve, Summary: "A reviewer explanation"}))
			if !p.dispatchNext(ctx) {
				t.Fatal("expected the review to be claimed")
			}
			// The uncertain write stayed pending despite its deterministic
			// CLI cause, and the companion has not posted ahead of it.
			reviewRow := requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptDeferred, 1)
			if reviewRow.Phase != "publish PR review" || reviewRow.Cause == "" ||
				strings.Contains(reviewRow.Cause, secret) ||
				strings.HasPrefix(reviewRow.Cause, reviewRefusalPrefix) ||
				strings.ContainsAny(reviewRow.Cause, "\r\n") ||
				utf8.RuneCountInString(reviewRow.Cause) > maxCauseRunes+len("...") {
				t.Fatalf("uncertain write diagnostics = %+v", reviewRow)
			}
			requireAttemptStages(t, db, task.ID, key, map[string]string{
				store.AuditStageReview:  store.AuditAttemptDeferred,
				store.AuditStageComment: store.AuditAttemptPending,
			})
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			requirePublisherOK(t, err)
			if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 ||
				strings.Count(string(calls), "reviews?per_page=") != 1 {
				t.Fatalf("fresh uncertain dispatch calls = %q", calls)
			}
			clock.Advance(retryBackoff(1) + time.Second)
			if !p.ReconcileDue(ctx) {
				t.Fatal("the due uncertain read-back did not run")
			}
			reviewState := store.AuditAttemptDeferred
			if tc.wantRefused {
				requireAttemptStages(t, db, task.ID, key, map[string]string{
					store.AuditStageReview: store.AuditAttemptRefused,
				})
				reviewState = store.AuditAttemptRefused
			} else {
				requireAttemptStages(t, db, task.ID, key, map[string]string{
					store.AuditStageReview:  store.AuditAttemptDeferred,
					store.AuditStageComment: store.AuditAttemptPending,
				})
			}
			afterRow := requireAttempts(t, db, task.ID, key, store.AuditStageReview, reviewState, 2)
			if tc.wantRefused {
				if afterRow.Phase != "audit review read-back" || afterRow.Cause == "" ||
					strings.Contains(afterRow.Cause, secret) ||
					strings.Contains(afterRow.Cause, "different reviewed commit") ||
					strings.Contains(afterRow.Cause, reviewRefusalPrefix) ||
					strings.ContainsAny(afterRow.Cause, "\r\n") ||
					utf8.RuneCountInString(afterRow.Cause) > maxCauseRunes+len("...") {
					t.Fatalf("conflicting read-back diagnostics = %+v", afterRow)
				}
			} else if afterRow.Phase != "audit review read-back" || afterRow.Cause == "" ||
				strings.Contains(afterRow.Cause, secret) || strings.ContainsAny(afterRow.Cause, "\r\n") {
				t.Fatalf("failed read-back diagnostics = %+v", afterRow)
			}
			calls, err = os.ReadFile(filepath.Join(dir, "calls"))
			requirePublisherOK(t, err)
			if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 {
				t.Fatalf("uncertain review replayed: %q", calls)
			}
			if tc.wantComments == 0 {
				if _, statErr := os.Stat(commentsPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("failed read-back let the companion claim an outcome: %v", statErr)
				}
				// It stays pending across another due tick without a replay,
				// refusal or companion success claim.
				clock.Advance(retryBackoff(2) + time.Second)
				if !p.ReconcileDue(ctx) {
					t.Fatal("the deferred read-back did not run again")
				}
				requireAttempts(t, db, task.ID, key, store.AuditStageReview, store.AuditAttemptDeferred, 3)
				requireAttemptStages(t, db, task.ID, key, map[string]string{
					store.AuditStageReview:  store.AuditAttemptDeferred,
					store.AuditStageComment: store.AuditAttemptPending,
				})
				if _, statErr := os.Stat(commentsPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("failed read-back let the companion post: %v", statErr)
				}
			} else {
				body, readErr := os.ReadFile(commentsPath)
				requirePublisherOK(t, readErr)
				if !strings.Contains(string(body), "publication could not be confirmed") ||
					strings.Contains(string(body), reviewRefusalPrefix) ||
					strings.Contains(string(body), "#pullrequestreview-") ||
					strings.Contains(string(body), secret) {
					t.Fatalf("conflicting read-back companion claim = %q", body)
				}
			}
			// No success claim, definite POST refusal, or replay across
			// further reconciliation cycles.
			clock.Advance(24 * 60 * time.Minute)
			p.ReconcileDue(ctx)
			calls, err = os.ReadFile(filepath.Join(dir, "calls"))
			requirePublisherOK(t, err)
			if strings.Count(string(calls), "POST repos/org/repo/pulls/7/reviews") != 1 {
				t.Fatalf("uncertain review replayed after settling: %q", calls)
			}
			if strings.Contains(logs.String(), secret) {
				t.Fatalf("uncertain write diagnostics leaked the credential: %s", logs.String())
			}
			if strings.Contains(logs.String(), reviewRefusalPrefix) && !tc.wantRefused {
				t.Fatalf("failed read-back was elevated to a definite refusal: %s", logs.String())
			}
			if tc.wantRefused && !strings.Contains(logs.String(), "audit review read-back") {
				t.Fatalf("conflicting read-back phase missing from diagnostics: %s", logs.String())
			}
		})
	}
}
