package runner

// Durable hosted-CI waiting regressions (issue #515). The tests use the
// strict local-origin fixture with controlled GitHub snapshots and a
// deterministic Engine clock, so no test sleeps toward a real deadline:
// the escalation bounds are crossed by moving the clock.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// scriptedClock advances deterministically: the first observation reads the
// base instant, every later observation reads base plus the jump.
type scriptedClock struct {
	base  time.Time
	jump  time.Duration
	calls atomic.Int64
}

func (c *scriptedClock) Now() time.Time {
	if c.calls.Add(1) == 1 {
		return c.base
	}
	return c.base.Add(c.jump)
}

// The scheduler cannot claim a parked task before its persisted due time,
// even if the test has already prepared the next GitHub snapshot.
func (f *strictFixture) claimDueCIWait(parked store.Task) store.Task {
	f.t.Helper()
	delay := time.Until(parked.WaitDue)
	if parked.WaitDue.IsZero() || delay > time.Second {
		f.t.Fatalf("unexpected CI recheck due time: %v", parked.WaitDue)
	}
	time.Sleep(delay)
	if parked.ResumeState == store.Merging {
		return f.claimMerging()
	}
	return f.claimQueued()
}

func TestHostedCIWaitParksAndResumesWithoutRerunningReviewer(t *testing.T) {
	f := newStrictFixture(t, "manual")
	resumeLimit := f.engine.CIWaitLimit
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }

	// Park: the in-slot window expires during a normal pending wait.
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Reviewing {
		t.Fatalf("parked state = %s/%s, want queued pinning reviewing", parked.State, parked.ResumeState)
	}
	expected, err := f.engine.GitHub.GetPR(f.ctx, f.repo, parked.PRNumber)
	if err != nil {
		t.Fatal(err)
	}
	if parked.CIWait == nil || parked.CIWait.Phase != store.CIWaitReviewing ||
		parked.CIWait.PRNumber != parked.PRNumber ||
		parked.CIWait.HeadSHA != expected.HeadSHA || parked.CIWait.BaseSHA != expected.BaseSHA {
		t.Fatalf("parked CI wait record = %+v (pr head=%q base=%q)", parked.CIWait, expected.HeadSHA, expected.BaseSHA)
	}
	if !strings.Contains(parked.CIWait.Reason, "托管 GitHub CI 等待中") ||
		strings.Contains(parked.CIWait.Reason, "external service") {
		t.Fatalf("park reason is not the healthy CI vocabulary: %q", parked.CIWait.Reason)
	}
	if parked.CIWait.DeferredReview == nil || !strings.Contains(parked.CIWait.DeferredReview.Text, "APPROVE") {
		t.Fatalf("park lost the validated deferred approval: %+v", parked.CIWait.DeferredReview)
	}
	if parked.WaitDue.IsZero() {
		t.Fatal("park did not persist the recheck due gate")
	}
	if slots, err := f.db.ActiveCount(f.ctx); err != nil || slots != 0 {
		t.Fatalf("parked CI wait holds a slot: %d (%v)", slots, err)
	}
	if _, err := f.db.OpenAttention(f.ctx, parked.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("park produced a human attention: %v", err)
	}
	// The verdict is not yet applied: no approval, no round increment.
	if parked.ReviewedSHA != "" || parked.ApprovedSHA != "" || parked.ReviewRounds != 0 {
		t.Fatalf("park applied the verdict early: %+v", parked)
	}

	// The checks turn green before the durable recheck: the resumed attempt
	// applies the deferred approval exactly once and reaches ready_to_merge
	// without a second Reviewer turn.
	reviews := f.reviews
	// Re-flip the same host instance the engine still reads.
	f.engine.CIWaitLimit = resumeLimit // Only pending checks need the short parking window.
	if flip, ok := f.engine.GitHub.(*flipHost); ok {
		flip.host.set("green")
	}
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("resumed run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.ReadyToMerge || final.ReviewedSHA == "" || final.ReviewRounds != 1 ||
		final.CIWait != nil || final.CIRepairRounds != 0 {
		t.Fatalf("resumed task = %+v", final)
	}
	if f.reviews != reviews {
		t.Fatalf("resume re-ran the Reviewer: %d -> %d", reviews, f.reviews)
	}
	if f.host.merged != 0 {
		t.Fatal("manual policy merged without human approval")
	}
}

// pendingHost holds the hosted gate state until the test flips it; flipHost
// serializes every flip against the reads the engine makes.
type pendingHost struct {
	mu     sync.Mutex
	checks string // "pending", "green", "failed"
	rollup []merge.CheckEvidence
	// clearRollupAfterReads, when positive, drops the rollup after that
	// many open-PR reads: a pending snapshot whose items temporarily
	// disappear mid-wait, deterministic for tests.
	clearRollupAfterReads int
	reads                 int
}

func (h *pendingHost) set(state string) {
	h.mu.Lock()
	h.checks = state
	h.mu.Unlock()
}

// flipHost serves the strict snapshot but applies the pendingHost flip on
// every open-PR read the engine makes.
type flipHost struct {
	*strictPRHost
	host *pendingHost
}

func (h *flipHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	pr, err := h.strictPRHost.GetPR(ctx, repo, number)
	if err != nil {
		return pr, err
	}
	h.host.mu.Lock()
	defer h.host.mu.Unlock()
	h.host.reads++
	if h.host.clearRollupAfterReads > 0 && h.host.reads == h.host.clearRollupAfterReads {
		h.host.rollup = nil
	}
	switch h.host.checks {
	case "pending":
		pr.ChecksGreen, pr.ChecksPending = false, true
		pr.Checks = h.host.rollup
	case "failed":
		pr.ChecksGreen, pr.ChecksPending = false, false
		pr.Checks = h.host.rollup
	default:
		pr.ChecksGreen, pr.ChecksPending = true, false
		pr.Checks = nil
	}
	return pr, nil
}

// flipRemote adapts the flipped PR host to the merge guard's Remote: the
// guard reads the same flipped snapshots the engine does, while the merge
// PUT stays on the counting strict host.
type flipRemote struct{ flip *flipHost }

func (r flipRemote) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return r.flip.GetPR(ctx, repo, number)
}

func (r flipRemote) MergePR(ctx context.Context, repo config.Repo, number int, sha string) error {
	return r.flip.strictPRHost.MergePR(ctx, repo, number, sha)
}

// controlledWindow fires a local deadline at a scripted I/O boundary.
// The fixture's parent still enforces the real overall timeout.
type controlledWindow struct{ context.Context }

func (w controlledWindow) Err() error {
	if context.Cause(w.Context) == context.DeadlineExceeded {
		return context.DeadlineExceeded
	}
	return w.Context.Err()
}

type guardedTimeoutHost struct {
	*flipHost
	calls     atomic.Int64
	blockFrom int64 // 1-based GetPR call number that blocks until deadline
	blocked   chan struct{}
	expire    func()
}

func (h *guardedTimeoutHost) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	n := h.calls.Add(1)
	if h.blockFrom > 0 && n >= h.blockFrom {
		h.blocked <- struct{}{}
		h.expire()
		<-ctx.Done()
		return merge.PullRequest{}, fmt.Errorf("merge: get pr #%d under lock: %w", number, ctx.Err())
	}
	return h.flipHost.GetPR(ctx, repo, number)
}

// guardedRemote adapts the timeout-controlled host to the merge guard's
// Remote so the guard's reads are the ones that hit the window deadline.
type guardedRemote struct{ h *guardedTimeoutHost }

func (r guardedRemote) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return r.h.GetPR(ctx, repo, number)
}

func (r guardedRemote) MergePR(ctx context.Context, repo config.Repo, number int, sha string) error {
	return r.h.flipHost.strictPRHost.MergePR(ctx, repo, number, sha)
}

func newMergeWaitFixture(t *testing.T, label, checks string) (*strictFixture, *guardedTimeoutHost) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate(label)
	f.seedPR17()
	base := f.originBase()
	pr := f.host.pr
	pr.ChecksGreen, pr.ChecksPending = false, true
	host := &flipHost{strictPRHost: f.host, host: &pendingHost{checks: checks}}
	guarded := &guardedTimeoutHost{flipHost: host, blocked: make(chan struct{}, 1)}
	f.engine.GitHub = guarded
	f.engine.Guard = merge.New(guardedRemote{h: guarded})
	f.engine.CIPollInterval = time.Millisecond
	f.engine.mergePollWindow = func(parent context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancelCause(parent)
		guarded.expire = func() { cancel(context.DeadlineExceeded) }
		return controlledWindow{ctx}, func() { cancel(context.Canceled) }
	}
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.PRURL = strictIssueBranch, 17, pr.URL
		task.ResumeState, task.ReviewedSHA, task.ReviewedBaseSHA = store.Merging, head, base
	})
	return f, guarded
}

// A window deadline hit by a guard read BEFORE any pending snapshot was
// confirmed is an ordinary read failure: the task reconciles and no CI wait
// record exists — an expiry without pending evidence never parks.
func TestMergeWaitExpiryWithoutPendingIsReadFault(t *testing.T) {
	f, guarded := newMergeWaitFixture(t, "candidate", "pending")
	guarded.blockFrom = 1 // the very first guard read times out
	runErr := f.engine.Run(f.ctx, f.claimMerging())
	if guarded.calls.Load() != 1 || len(guarded.blocked) != 1 {
		t.Fatal("deadline missed the first guard read")
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if runErr == nil && final.State != store.Reconcile {
		t.Fatalf("pre-pending expiry neither failed nor reconciled: %s/%s reason=%q", final.State, final.ResumeState, final.ReconcileReason)
	}
	if final.CIWait != nil || final.State == store.Queued {
		t.Fatalf("pre-pending expiry parked instead of read-faulting: runErr=%v state=%s/%s reason=%q ci_wait=%+v", runErr, final.State, final.ResumeState, final.ReconcileReason, final.CIWait)
	}
}

// A window deadline hit by a LATER guard poll after this episode already
// confirmed pending parks the durable wait exactly like the timer path.
func TestMergeWaitExpiryAfterPendingParks(t *testing.T) {
	f, guarded := newMergeWaitFixture(t, "candidate", "pending")
	guarded.blockFrom = 2
	if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
		t.Fatalf("post-pending expiry run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.Queued || final.ResumeState != store.Merging || final.CIWait == nil {
		t.Fatalf("post-pending expiry landed as %s/%s reason=%q ci_wait=%+v",
			final.State, final.ResumeState, final.ReconcileReason, final.CIWait)
	}
	if guarded.calls.Load() != 2 || len(guarded.blocked) != 1 {
		t.Fatalf("deadline missed second guarded read: calls=%d blocked=%d", guarded.calls.Load(), len(guarded.blocked))
	}
	if final.PendingEffect != "" {
		t.Fatalf("expiry park journaled an intent early: %q", final.PendingEffect)
	}
}

// An expiry AFTER the merge intent journal committed — the guarded write or
// its readback timing out — is unknown-write territory: no CI wait park,
// the journaled intent is preserved for reconcile.
func TestMergeWaitExpiryAfterIntentKeepsReconcile(t *testing.T) {
	f, _ := newMergeWaitFixture(t, "candidate", "green")
	// Expire the window inside the PUT, after the intent has committed.
	f.engine.Guard = merge.New(timeoutMergeRemote{h: f.engine.GitHub.(*guardedTimeoutHost)})
	// Run returns nil here: the indeterminate write routes to the ordinary
	// reconcile pause, never to a CI wait park.
	_ = f.engine.Run(f.ctx, f.claimMerging())
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.CIWait != nil || final.State == store.Queued {
		t.Fatalf("unknown-write expiry parked: %s/%s ci_wait=%+v", final.State, final.ResumeState, final.CIWait)
	}
	if final.PendingEffect == "" {
		t.Fatalf("intent journal lost after write timeout: %+v", final)
	}
}

// timeoutMergeRemote lets reads pass but holds the merge PUT until the
// window deadline: the write provably times out after the intent committed.
type timeoutMergeRemote struct{ h *guardedTimeoutHost }

func (r timeoutMergeRemote) GetPR(ctx context.Context, repo config.Repo, number int) (merge.PullRequest, error) {
	return r.h.GetPR(ctx, repo, number)
}

func (r timeoutMergeRemote) MergePR(ctx context.Context, repo config.Repo, number int, sha string) error {
	r.h.expire()
	<-ctx.Done()
	return ctx.Err()
}

// Mixed evidence: a pending snapshot that already carries one known optional
// failure and one in-flight check parks with both recorded for diagnosis,
// then a terminal rollup failure routes the existing CI handoff exactly
// once; the disabled-repair rule still pauses for a human.
func TestHostedCIWaitMixedEvidenceThenTerminalFailureHandsOffOnce(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.repo.MaxCIRepairRounds = 0 // disabled: the handoff pauses, never routes to Lead
	rollup := []merge.CheckEvidence{
		{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Name: "test", Status: "IN_PROGRESS"},
	}
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending", rollup: rollup}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }

	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.CIWait == nil || len(parked.CIWait.KnownFailures) != 1 ||
		parked.CIWait.KnownFailures[0].Name != "build" ||
		len(parked.CIWait.Unfinished) != 1 || parked.CIWait.Unfinished[0].Name != "test" {
		t.Fatalf("mixed-evidence park = %+v", parked.CIWait)
	}
	// Diagnosis only: the failure evidence must not have routed a repair or
	// opened an attention while the gate still reports pending.
	if messages, err := f.db.PendingActorMessages(f.ctx, parked.ID, store.LeadActorID(parked.ID)); err != nil || len(messages) != 0 {
		t.Fatalf("failure evidence routed while pending: %+v (%v)", messages, err)
	}

	// Terminal rollup failure on the resumed attempt: the existing handoff
	// fires once and pauses for a human under the disabled rule.
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "failed", rollup: rollup}}
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("terminal run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.NeedsInput || final.ResumeState != store.Running || final.CIRepairRounds != 0 {
		t.Fatalf("terminal failure task = %+v", final)
	}
	if messages, err := f.db.PendingActorMessages(f.ctx, final.ID, store.LeadActorID(final.ID)); err != nil || len(messages) != 0 {
		t.Fatalf("disabled repair routed to the Lead: %+v (%v)", messages, err)
	}
	attention, err := f.db.OpenAttention(f.ctx, final.ID)
	if err != nil || attention.Kind != store.NeedsInput || !strings.Contains(attention.Prompt, "build") {
		t.Fatalf("terminal failure attention = %+v (%v)", attention, err)
	}
}

// Enabled repair budget: the same mixed-evidence wait ends in a terminal
// aggregate failure and routes exactly one ci_checks_failed mailbox event to
// the original Lead while the automatic repair round increments by exactly
// one. Names observed while pending survive a pending snapshot whose rollup
// temporarily carries no items, diagnosis only. Replaying the same handoff
// against the repaired row conflicts and never duplicates the event; cancel
// still ends the task cleanly.
func TestHostedCIWaitEnabledRepairHandsOffOncePerFailure(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.repo.MaxCIRepairRounds = 1 // enabled: one automatic repair round
	rollup := []merge.CheckEvidence{
		{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Name: "test", Status: "IN_PROGRESS"},
	}
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending", rollup: rollup,
		clearRollupAfterReads: 6}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }

	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || parked.CIWait == nil {
		t.Fatalf("mixed-evidence park = %+v (%v)", parked.CIWait, err)
	}
	// The rollup disappears after the second open-PR read while still
	// pending: the park keeps the names this episode already saw as carried
	// diagnosis. Expected-missing vs ordinary-finished evidence stays
	// distinguishable because the bounds and the failure handoff read
	// KnownFailures/Unfinished of the CURRENT snapshot; retained names are
	// diagnosis only and never satisfy a gate — the terminal confirmation
	// below still requires a fresh !ChecksGreen && !ChecksPending read.
	if len(parked.CIWait.KnownFailures) != 1 || parked.CIWait.KnownFailures[0].Name != "build" ||
		len(parked.CIWait.Unfinished) != 1 || parked.CIWait.Unfinished[0].Name != "test" {
		t.Fatalf("vanished-rollup park lost prior diagnosis = %+v (%v)", parked.CIWait, err)
	}
	// Diagnosis only: the failure evidence must not have routed a repair or
	// opened an attention while the gate still reports pending.
	if messages, err := f.db.PendingActorMessages(f.ctx, parked.ID, store.LeadActorID(parked.ID)); err != nil || len(messages) != 0 {
		t.Fatalf("failure evidence routed while pending: %+v (%v)", messages, err)
	}
	// The stale snapshot replays the pre-repair row exactly as the parked
	// handoff saw it.
	stale := parked

	// Terminal aggregate failure with other finished jobs on the resumed
	// attempt: exactly one automatic repair round and one Lead mailbox event.
	terminal := []merge.CheckEvidence{
		{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Name: "lint", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "failed", rollup: terminal}}
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("terminal run: %v", err)
	}
	// The automatic repair reruns the review against the same terminal
	// snapshot: the second failure is the exhausted budget (1/1 used), so
	// the task lands in needs-input with exactly the one mailbox event from
	// the automatic round and a needs-human attention naming the failure.
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || final.State != store.NeedsInput || final.ResumeState != store.Running || final.CIRepairRounds != 1 {
		t.Fatalf("terminal failure task = %+v (%v)", final, err)
	}
	// The handoff event may already be delivered to the Lead actor's prompt
	// within the same run; count the mailbox history, not pending rows.
	messages, err := f.db.ListActorMessages(f.ctx, final.ID, 10)
	if err != nil || len(messages) != 1 || messages[0].Kind != store.MailboxCIChecksFailed {
		t.Fatalf("terminal failure mailbox = %+v (%v)", messages, err)
	}
	handoffPayload, _, err := f.db.LatestCIRepairHandoff(f.ctx, final.ID)
	if err != nil || !strings.Contains(string(handoffPayload), `"round":1`) || !strings.Contains(string(handoffPayload), `"limit":1`) {
		t.Fatalf("handoff payload = %s (%v)", handoffPayload, err)
	}
	attention, err := f.db.OpenAttention(f.ctx, final.ID)
	if err != nil || attention.Kind != store.NeedsInput || !strings.Contains(attention.Prompt, "build") {
		t.Fatalf("exhausted attention = %+v (%v)", attention, err)
	}

	// Replaying the same handoff against the repaired row conflicts: no
	// second event, no second round.
	if err := f.engine.routeReviewCIError(f.ctx, &stale, f.repo,
		&ciFailure{prNumber: 17, head: stale.ReviewedSHA, summary: "replayed handoff"}); err == nil {
		t.Fatal("replayed handoff against the repaired row did not conflict")
	}
	messages, err = f.db.ListActorMessages(f.ctx, final.ID, 10)
	if err != nil || len(messages) != 1 {
		t.Fatalf("replay duplicated the mailbox: %+v (%v)", messages, err)
	}
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || current.CIRepairRounds != 1 {
		t.Fatalf("replay moved the repair round = %+v (%v)", current, err)
	}

	// Cancel still ends the repaired task cleanly without further writes.
	merges := f.host.merged
	cancelled := f.hitl("cancel", "")
	if cancelled.State != store.Cancelled {
		t.Fatalf("cancel state = %s", cancelled.State)
	}
	messages, err = f.db.ListActorMessages(f.ctx, final.ID, 10)
	if err != nil || len(messages) != 1 || f.host.merged != merges {
		t.Fatalf("cancel wrote remotely or duplicated mail: %+v merged=%d (%v)", messages, f.host.merged, err)
	}
}

// The escalation bounds fire on a deterministic clock: missing evidence at
// 30m, no progress at 60m, and the overall cap at 4h even with progress.
// Escalation is the ordinary reconcile pause of the reviewing phase with a
// bounded single-line prompt naming phase, elapsed, failures and unfinished
// checks and no commands.
func TestHostedCIWaitEscalationBounds(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		jump                  time.Duration
		rollup                []merge.CheckEvidence
		clearRollupAfterReads int
		contains              []string
	}{
		{
			name: "missing-evidence-30m", jump: 31 * time.Minute,
			contains: []string{"阶段 review", "已等待", "托管 GitHub CI 等待缺少证据"},
		},
		{
			// Names seen before the rollup disappeared stay in the prompt as
			// carried diagnosis, but they must NOT suppress the missing bound:
			// the latest fresh snapshot carries no qualifying evidence, so the
			// 30m missing limit fires (not the 60m no-progress limit).
			name: "missing-30m-after-vanished-rollup", jump: 31 * time.Minute,
			rollup:                []merge.CheckEvidence{{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"}, {Name: "test", Status: "IN_PROGRESS"}},
			clearRollupAfterReads: 3,
			contains:              []string{"托管 GitHub CI 等待缺少证据", "已知失败检查：build", "未完成检查：test"},
		},
		{
			name: "no-progress-60m", jump: 61 * time.Minute,
			rollup:   []merge.CheckEvidence{{Name: "test", Status: "IN_PROGRESS"}},
			contains: []string{"托管 GitHub CI 等待停滞", "未完成检查：test (IN_PROGRESS)"},
		},
		{
			name: "overall-cap-4h", jump: 4*time.Hour + time.Minute,
			rollup:   []merge.CheckEvidence{{Name: "build", Status: "COMPLETED", Conclusion: "FAILURE"}, {Name: "test", Status: "IN_PROGRESS"}},
			contains: []string{"托管 GitHub CI 等待超上限", "已知失败检查：build (FAILURE)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStrictFixture(t, "manual")
			clock := &scriptedClock{base: time.Now().UTC(), jump: tc.jump}
			f.engine.Now = clock.Now
			f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending", rollup: tc.rollup,
				clearRollupAfterReads: tc.clearRollupAfterReads}}
			// The scripted clock triggers escalation. Keep the fixture's
			// normal window so all scripted snapshots can be read before parking.
			f.engine.CIPollInterval = time.Millisecond
			f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }

			task := f.claimQueued()
			f.taskID = task.ID
			if err := f.engine.Run(f.ctx, task); err != nil {
				t.Fatalf("escalating run: %v", err)
			}
			final, err := f.db.Task(f.ctx, f.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if final.State != store.Reconcile || final.ResumeState != store.Reviewing || final.CIWait != nil {
				t.Fatalf("escalated task = %+v", final)
			}
			prompt := final.ReconcileReason
			if strings.ContainsAny(prompt, "\r\n") || len([]rune(prompt)) > 600 {
				t.Fatalf("escalation prompt is not a bounded single line: %q", prompt)
			}
			for _, want := range tc.contains {
				if !strings.Contains(prompt, want) {
					t.Errorf("prompt misses %q: %q", want, prompt)
				}
			}
			if strings.Contains(prompt, "/resume") || strings.Contains(prompt, "/cancel") {
				t.Errorf("prompt embeds commands: %q", prompt)
			}
			if attention, err := f.db.OpenAttention(f.ctx, final.ID); err != nil || attention.Kind != "reconcile_required" {
				t.Fatalf("escalation attention = %+v (%v)", attention, err)
			}
		})
	}
}

// A parent cancellation inside the pending window is a decision, not a
// window expiry: the run reports the context error and writes no park.
func TestHostedCIWaitParentCancelIsNotAPark(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 5 * time.Second
	task := f.claimQueued()
	f.taskID = task.ID
	ctx, cancel := context.WithCancel(f.ctx)
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	err := f.engine.Run(ctx, task)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait = %v, want context.Canceled", err)
	}
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if current.CIWait != nil || !current.WaitDue.IsZero() ||
		current.State != task.State || current.ResumeState != task.ResumeState {
		t.Fatalf("cancel wrote a park or moved the claimed task: state=%s/%s want %s/%s ci_wait=%+v due=%s",
			current.State, current.ResumeState, task.State, task.ResumeState, current.CIWait, current.WaitDue)
	}
}

// The merge phase waits durably the same way: an expiring pending window
// during the guarded merge parks the queued merge hand-off, and the resumed
// attempt re-runs the full guarded merge exactly once.
func TestMergeWaitsDurablyAndResumesThroughFullGuard(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	base := f.originBase()
	pending := f.host.pr
	pending.ChecksGreen, pending.ChecksPending = false, true
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.Guard = merge.New(flipRemote{flip: f.engine.GitHub.(*flipHost)})
	f.engine.CIPollInterval = 5 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	f.engine.CIWaitLimit = 300 * time.Millisecond
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.PRURL = strictIssueBranch, 17, pending.URL
		task.ResumeState, task.ReviewedSHA, task.ReviewedBaseSHA = store.Merging, head, base
	})
	if err := f.engine.Run(f.ctx, f.claimMerging()); err != nil {
		t.Fatalf("merging park run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Merging {
		t.Fatalf("merge park state = %s/%s reason=%q", parked.State, parked.ResumeState, parked.ReconcileReason)
	}
	if parked.CIWait == nil || parked.CIWait.Phase != store.CIWaitMerging ||
		parked.CIWait.HeadSHA != head || parked.CIWait.BaseSHA != base {
		t.Fatalf("merge park record = %+v", parked.CIWait)
	}
	if parked.PendingEffect != "" {
		t.Fatalf("merge park journaled an intent early: %q", parked.PendingEffect)
	}

	// Green: the resumed attempt re-runs the guarded merge exactly once and
	// finalizes the delivery. Only the pending run needs a short poll window.
	f.engine.CIWaitLimit = 5 * time.Second
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "green"}}
	f.engine.Guard = merge.New(flipRemote{flip: f.engine.GitHub.(*flipHost)})
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("merge resume run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.Merged || final.ReviewedSHA != head || final.CIWait != nil {
		t.Fatalf("merged task = %+v", final)
	}
	if f.host.mergeCalls != 1 || f.host.merged != 1 {
		t.Fatalf("guarded merge ran %d times, want exactly one", f.host.mergeCalls)
	}
	if parked2, err := f.db.Task(f.ctx, f.taskID); err != nil || parked2.ReviewedBaseSHA != base {
		t.Fatalf("merge resume lost the frozen base: %+v (%v)", parked2.ReviewedBaseSHA, err)
	}
}

// The hosted-CI poll window bounds the pending poll cycle only: a window
// expiring while the guarded merge's real Git fetch is in flight must not
// kill the fetch — a killed git update-ref strands a tracking-ref lock and
// an I/O failure would surface disguised as pending. The fetch is blocked
// past the window deterministically; the run still parks and the resumed
// attempt merges through the full guard exactly once.
type fetchGateManager struct {
	WorktreeManager
	entered chan struct{}
	release chan struct{}
	// windowCut records a FetchBase invoked under an already-expired
	// context: exactly what the poll window must never do to real Git I/O.
	windowCut bool
}

func (g *fetchGateManager) FetchBase(ctx context.Context, repo config.Repo, ws Workspace) (string, error) {
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-ctx.Done():
		// The context died while the guarded fetch was held blocked: the
		// poll window cut real Git I/O.
		g.windowCut = true
		return "", ctx.Err()
	}
	if ctx.Err() != nil {
		g.windowCut = true
		return "", ctx.Err()
	}
	return g.WorktreeManager.FetchBase(ctx, repo, ws)
}

func TestMergeWaitWindowDoesNotCutGuardFetch(t *testing.T) {
	f := newStrictFixture(t, "auto-if-green")
	head := f.commitCandidate("candidate")
	f.seedPR17()
	base := f.originBase()
	pending := f.host.pr
	pending.ChecksGreen, pending.ChecksPending = false, true
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.Guard = merge.New(flipRemote{flip: f.engine.GitHub.(*flipHost)})
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 500 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	gate := &fetchGateManager{WorktreeManager: f.engine.Worktrees,
		entered: make(chan struct{}), release: make(chan struct{})}
	f.engine.Worktrees = gate
	f.seedMergingAdmission(func(task *store.Task) {
		task.Branch, task.PRNumber, task.PRURL = strictIssueBranch, 17, pending.URL
		task.ResumeState, task.ReviewedSHA, task.ReviewedBaseSHA = store.Merging, head, base
	})
	claimed := f.claimMerging()
	done := make(chan error, 1)
	go func() { done <- f.engine.Run(f.ctx, claimed) }()
	select {
	case <-gate.entered:
	case err := <-done:
		t.Fatalf("park run finished before the guarded fetch: %v", err)
	}
	// The 500ms window expires while the fetch is provably in flight.
	time.Sleep(800 * time.Millisecond)
	close(gate.release)
	if err := <-done; err != nil {
		t.Fatalf("park run with an expiring window cut no fetch but failed: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Merging {
		t.Fatalf("mid-fetch window expiry parked as %s/%s reason=%q", parked.State, parked.ResumeState, parked.ReconcileReason)
	}
	if parked.CIWait == nil || parked.CIWait.Phase != store.CIWaitMerging ||
		parked.CIWait.HeadSHA != head || parked.CIWait.BaseSHA != base {
		t.Fatalf("mid-fetch park record = %+v", parked.CIWait)
	}
	if gate.windowCut {
		t.Fatalf("the poll window cut the guarded base fetch (the run still parked, hiding a killed git update-ref)")
	}

	// Green: the resumed attempt re-runs the guarded merge exactly once.
	// The tight window was only needed to expire mid-fetch; the resume gets
	// the ordinary fixture budget so its intent journal and merge run
	// unconstrained by the parked wait's poll window.
	f.engine.Worktrees = gate.WorktreeManager
	f.engine.CIWaitLimit = 5 * time.Second
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "green"}}
	f.engine.Guard = merge.New(flipRemote{flip: f.engine.GitHub.(*flipHost)})
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("merge resume run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || final.State != store.Merged {
		t.Fatalf("merged task = %+v (%v)", final, err)
	}
	if f.host.mergeCalls != 1 || f.host.merged != 1 {
		t.Fatalf("guarded merge ran %d times, want exactly one", f.host.mergeCalls)
	}
}

// Cancelling a parked CI wait ends the wait cleanly: the record and due
// stamp drop with the terminal save and no further remote writes happen.
func TestHostedCIWaitCancelClearsRecord(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || parked.CIWait == nil {
		t.Fatalf("parked task = %+v (%v)", parked, err)
	}
	merges := f.host.merged
	final := f.hitl("cancel", "")
	if final.State != store.Cancelled {
		t.Fatalf("cancel state = %s", final.State)
	}
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || current.CIWait != nil || !current.WaitDue.IsZero() {
		t.Fatalf("cancelled task kept CI wait: %+v (%v)", current.CIWait, err)
	}
	if f.host.merged != merges || f.host.published != 1 {
		t.Fatalf("cancel wrote remotely: published=%d merged=%d", f.host.published, f.host.merged)
	}
}

// A binding change (moved candidate or base) retires the stale wait record
// before the resume acts: the deferred verdict is discarded and the task
// re-enters its phase without applying obsolete evidence.
func TestHostedCIWaitStaleBindingIsRetired(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || parked.CIWait == nil {
		t.Fatalf("parked task = %+v (%v)", parked, err)
	}
	// The candidate moved externally: the record must retire on the next
	// save against the moved row.
	if err := f.db.Change(f.ctx, func(tx *store.Tx) error {
		current, err := tx.Task(parked.ID)
		if err != nil {
			return err
		}
		current.ReviewedBaseSHA = "cccccccccccccccccccccccccccccccccccccccc"
		return tx.SaveTask(&current)
	}); err != nil {
		t.Fatal(err)
	}
	current, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || current.CIWait != nil {
		t.Fatalf("stale binding kept the CI wait: %+v (%v)", current.CIWait, err)
	}
}

// The poll-window classifier distinguishes a local deadline expiring during
// a normal pending wait from a parent cancellation and from an exit-carrying
// remote diagnostic (including the close race where the process already
// exited with stderr evidence as the context died).
func TestPollWindowExpiryClassification(t *testing.T) {
	parent, parentCancel := context.WithCancel(context.Background())
	defer parentCancel()
	window, windowCancel := context.WithTimeout(parent, time.Millisecond)
	defer windowCancel()
	time.Sleep(5 * time.Millisecond)
	if !pollWindowExpired(window, parent, nil) {
		t.Error("a pure local deadline expiry is not classified as window expiry")
	}
	if !pollWindowExpired(window, parent, fmt.Errorf("required GitHub checks still pending: %w", context.DeadlineExceeded)) {
		t.Error("a deadline-wrapped benign cause must stay a window expiry")
	}
	parentCancel()
	if pollWindowExpired(window, parent, nil) {
		t.Error("a parent cancellation must never classify as window expiry")
	}
	var exit exitCause
	if pollWindowExpired(window, context.Background(), &exit) {
		t.Error("an exit-carrying remote diagnostic must stay a read error")
	}
}

// A poll window that is already expired before the first pending poll —
// the loaded-host shape of a window that elapsed during the entry gate or
// the first local read — is still a normal window expiry: the task parks on
// the durable wait instead of surfacing a read fault/reconcile pause. On the
// pre-fix engine this reconciles with a bare "context deadline exceeded".
func TestHostedCIWaitFirstPollWindowExpiryParks(t *testing.T) {
	f := newStrictFixture(t, "manual")
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = time.Nanosecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("first-poll expiry run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Reviewing || parked.CIWait == nil {
		t.Fatalf("first-poll window expiry landed as %s/%s reason=%q ci_wait=%+v",
			parked.State, parked.ResumeState, parked.ReconcileReason, parked.CIWait)
	}
}

// exitCause carries a completed process exit, the shape the close-race
// guard looks for.
type exitCause struct{}

func (*exitCause) Error() string                 { return "gh read attempt failed after exit" }
func (*exitCause) ExitCode() (code int, ok bool) { return 1, true }

// A crash between the deferred-verdict park commit and the detached
// reviewer teardown leaves a committed cleanup route: startup proves the
// exact parked binding from the frozen sidecar and settles idempotently
// without replaying the Reviewer or applying the verdict twice.
func TestDetachedCIParkCommittedRecovery(t *testing.T) {
	engine, task, repo, _, wsDir := newReviewerFixture(t)
	ctx := t.Context()
	task, err := engine.Store.UpdateTask(ctx, task.ID, store.Reviewing, func(current *store.Task) error {
		current.ReviewedBaseSHA = reviewFrozenBase
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	session := &fakeDetachable{events: make(chan SessionEvent), pid: 42, marker: "start-42"}
	run := seedHotDetachedReview(t, engine, &task, repo, wsDir, session)
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		t.Fatal(err)
	}
	binding.Result = &reviewerTurnResult{Text: approveVerdictText(), SessionID: "sess-ci"}
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	// The resumed task parks on the hosted-CI wait with the validated
	// detached result frozen in the wait record and the sidecar marker set.
	digest := prDigest("fixture title", "fixture body")
	record := &store.CIWait{
		Phase: store.CIWaitReviewing, PRNumber: task.PRNumber, HeadSHA: reviewCandidateHEAD,
		BaseSHA: reviewFrozenBase, BaseBranch: repo.BaseBranch, PRDigest: digest,
		Reason:   "托管 GitHub CI 等待中（阶段 reviewing，已等待 1s）",
		Attempts: 1, FirstPendingAt: time.Now().UTC().Add(-time.Second), LastProgressAt: time.Now().UTC().Add(-time.Second),
		DeferredReview: &store.DeferredReview{
			Text: approveVerdictText(), PRDigest: digest, IssueDigest: binding.IssueDigest,
			RunID: run.ID, Attempt: run.Attempt,
		},
	}
	parked, err := engine.Store.ParkCIWait(ctx, task, store.Reviewing, nil, record, time.Now().UTC().Add(-time.Second))
	if err != nil {
		t.Fatalf("park: %v (task rev=%d gen=%d state=%s phase=%s pe=%q)",
			err, task.Revision, task.ExecutionGeneration, task.State, record.Phase, task.PendingEffect)
	}
	// Without the sidecar marker the committed route does not claim it.
	binding.CIWaitParked = false
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	old := reviewerExecution{task: parked, run: run, binding: binding}
	if proven, err := old.committedCIWaitPark(ctx, engine.Store); err != nil || proven {
		t.Fatalf("unmarked sidecar claimed the committed park: %t (%v)", proven, err)
	}
	// Marking the sidecar proves the exact parked binding.
	binding.CIWaitParked = true
	if err := saveReviewContinuation(run, binding); err != nil {
		t.Fatal(err)
	}
	old.binding = binding
	proven, err := old.committedCIWaitPark(ctx, engine.Store)
	if err != nil || !proven {
		t.Fatalf("marked sidecar did not prove the committed park: %t (%v)", proven, err)
	}
	// A moved binding (different head) never proves the route.
	moved, err := engine.Store.UpdateTask(ctx, parked.ID, parked.State, func(current *store.Task) error {
		current.ReviewedBaseSHA = "dddddddddddddddddddddddddddddddddddddddd"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	old.task = moved
	if proven, err := old.committedCIWaitPark(ctx, engine.Store); err != nil || proven {
		t.Fatalf("moved binding proved the committed park: %t (%v)", proven, err)
	}
}

// A classified read outage during the reviewing phase parks the external
// wait while the matching hosted-CI episode survives underneath: the CI
// clock, the deferred validated approval and the failure-free admission all
// survive the interlude, the external overlay alone owns the due schedule,
// and the recovered green admission applies the deferred approval without a
// second Reviewer turn.
type outageFetchWorktrees struct {
	WorktreeManager
	failNext bool
}

func (w *outageFetchWorktrees) FetchBase(ctx context.Context, repo config.Repo, ws Workspace) (string, error) {
	if w.failNext {
		w.failNext = false
		return "", gitexec.WithFailureClass(fmt.Errorf("fetch base: connection timed out"), gitexec.FailureWaitable)
	}
	return w.WorktreeManager.FetchBase(ctx, repo, ws)
}

func TestHostedCIWaitSurvivesExternalOutageWithoutReset(t *testing.T) {
	f := newStrictFixture(t, "manual")
	resumeLimit := f.engine.CIWaitLimit
	f.seedPR17()
	f.engine.GitHub = &flipHost{strictPRHost: f.host, host: &pendingHost{checks: "pending"}}
	f.engine.CIPollInterval = time.Millisecond
	f.engine.CIWaitLimit = 40 * time.Millisecond
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Millisecond }

	// Healthy pending park with the deferred approval frozen.
	task := f.claimQueued()
	f.taskID = task.ID
	if err := f.engine.Run(f.ctx, task); err != nil {
		t.Fatalf("parking run: %v", err)
	}
	parked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil || parked.CIWait == nil || parked.CIWait.DeferredReview == nil {
		t.Fatalf("healthy park = %+v (%v)", parked.CIWait, err)
	}
	originalClock := parked.CIWait.FirstPendingAt

	// The next admission hits a classified waitable read failure: the
	// engine parks the external wait. The matching CI episode and its
	// deferred approval must survive; the external overlay alone owns due.
	outage := &outageFetchWorktrees{WorktreeManager: f.engine.Worktrees, failNext: true}
	f.engine.Worktrees = outage
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(parked)); err != nil {
		t.Fatalf("outage run: %v", err)
	}
	outaged, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if outaged.ExternalWait == nil || outaged.ExternalWait.Class != store.WaitClassWaitable {
		t.Fatalf("classified outage did not park the external wait: %+v", outaged.ExternalWait)
	}
	if outaged.WaitDue.IsZero() || outaged.WaitDue != outaged.ExternalWait.NextAttemptAt {
		t.Fatalf("external overlay does not own the due: %v vs %+v", outaged.WaitDue, outaged.ExternalWait)
	}
	if outaged.CIWait == nil || !outaged.CIWait.FirstPendingAt.Equal(originalClock) ||
		outaged.CIWait.DeferredReview == nil {
		t.Fatalf("outage reset the CI episode or its deferred approval: %+v", outaged.CIWait)
	}
	if _, err := f.db.OpenAttention(f.ctx, f.taskID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("external wait opened human attention: %v", err)
	}

	// Recovered outage, still pending: make the external wait due and admit
	// it. The overlay is consumed and the fresh pending snapshot parks the
	// CI wait again with the ORIGINAL first-pending clock (not a reset).
	if _, err := f.db.RetryExternalWait(f.ctx, f.taskID, time.Now()); err != nil {
		t.Fatalf("due the external wait: %v", err)
	}
	if err := f.engine.Run(f.ctx, func() store.Task {
		claimed, ok, err := f.db.Claim(f.ctx, 1, []string{f.repo.Repo})
		if err != nil || !ok {
			t.Fatalf("due external admission: %+v %t (%v)", claimed, ok, err)
		}
		return claimed
	}()); err != nil {
		t.Fatalf("recovered pending run: %v", err)
	}
	reparked, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if reparked.ExternalWait != nil || reparked.WaitEpisode != nil {
		t.Fatalf("healthy pending park kept external bookkeeping: %+v / %+v", reparked.ExternalWait, reparked.WaitEpisode)
	}
	if reparked.CIWait == nil || !reparked.CIWait.FirstPendingAt.Equal(originalClock) ||
		reparked.CIWait.DeferredReview == nil {
		t.Fatalf("recovered park did not preserve the CI episode: %+v", reparked.CIWait)
	}

	// Green with the same candidate: the deferred approval applies without
	// a second Reviewer turn and the delivery reaches ready_to_merge.
	reviews := f.reviews
	f.engine.CIWaitLimit = resumeLimit // Green checks run the full local Git validation.
	if flip, ok := f.engine.GitHub.(*flipHost); ok {
		flip.host.set("green")
	}
	if err := f.engine.Run(f.ctx, f.claimDueCIWait(reparked)); err != nil {
		t.Fatalf("green run: %v", err)
	}
	final, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if final.State != store.ReadyToMerge || final.ReviewRounds != 1 || final.CIWait != nil {
		t.Fatalf("green run after outage = %+v", final)
	}
	if f.reviews != reviews {
		t.Fatalf("recovery re-ran the Reviewer: %d -> %d", reviews, f.reviews)
	}
}

// A local window expiry that already crosses an escalation bound schedules
// a prompt, bounded, nonzero fresh read (one minute) instead of the regular
// recheck delay: earliestDeadline keeps crossed deadlines, and parkCIWait
// clamps them so the bound is re-evaluated on a fresh snapshot and repeated
// local timeouts cannot spin the remote. The park itself does not escalate:
// bounds are only ever confirmed from a fresh pending read.
func TestCIWaitOverdueExpirySchedulesPromptRecheck(t *testing.T) {
	f := newStrictFixture(t, "manual")
	queued, _, err := f.db.Tasks(f.ctx, store.Filter{Repo: f.repo.Repo, State: store.Queued})
	if err != nil || len(queued) != 1 {
		t.Fatalf("queued discovery row: %v (%d)", err, len(queued))
	}
	f.taskID = queued[0].ID
	pr := f.host.pr
	pr.ChecksGreen, pr.ChecksPending = false, true
	now := time.Now().UTC()
	prior := &store.CIWait{
		Phase: store.CIWaitReviewing, PRNumber: 17,
		HeadSHA: "1111111111111111111111111111111111111111",
		BaseSHA: "2222222222222222222222222222222222222222", BaseBranch: "main",
		Reason: "托管 GitHub CI 等待中（阶段 reviewing，已等待 31m0s）", Attempts: 1,
		FirstPendingAt: now.Add(-31 * time.Minute), LastProgressAt: now.Add(-31 * time.Minute),
	}
	// The carried episode crossed the missing-evidence bound while no fresh
	// qualifying evidence exists: escalation() reports it, and
	// earliestDeadline returns the CROSSED deadline instead of filtering it.
	tracker := newCIWaitTracker(prior, now, pr)
	if head, cause := tracker.escalation(now); head == "" || !strings.Contains(cause, "30m0s") {
		t.Fatalf("crossed missing bound not reported: %q / %q", head, cause)
	}
	if deadline := tracker.earliestDeadline(now); deadline.IsZero() || deadline.After(now) {
		t.Fatalf("crossed bound deadline filtered: %v", deadline)
	}

	// The park clamps the crossed deadline to the bounded overdue recheck
	// (not the regular hourly recheck) and parks without escalating.
	if _, err := f.db.UpdateTask(f.ctx, f.taskID, store.Queued, func(latest *store.Task) error {
		latest.State = store.Reviewing
		latest.PRNumber = 17
		latest.ReviewedSHA = prior.HeadSHA
		latest.ReviewedBaseSHA = prior.BaseSHA
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(f.ctx, f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	f.engine.CIWaitRecheck = func(int) time.Duration { return time.Hour }
	// errCIWaitParked is the successful park marker; task carries the row.
	if parkErr := f.engine.parkCIWait(f.ctx, &task, store.Reviewing, tracker, prior.HeadSHA, prior.BaseBranch, "", "", nil, now); !errors.Is(parkErr, errCIWaitParked) {
		t.Fatalf("overdue park: %v", parkErr)
	}
	if task.State != store.Queued || task.ResumeState != store.Reviewing {
		t.Fatalf("overdue park escalated or moved the task: %s/%s reason=%q", task.State, task.ResumeState, task.ReconcileReason)
	}
	recheckDelay := task.WaitDue.Sub(now)
	if recheckDelay <= 0 || recheckDelay > 2*ciWaitOverdueRecheck {
		t.Fatalf("overdue park scheduled due in %v, want the bounded %v fresh read", recheckDelay, ciWaitOverdueRecheck)
	}
	if _, attentionErr := f.db.OpenAttention(f.ctx, f.taskID); !errors.Is(attentionErr, store.ErrNotFound) {
		t.Fatalf("overdue park opened human attention: %v", attentionErr)
	}
}
