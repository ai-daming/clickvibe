package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// ciWaitFixture seeds one repo with one queued task and claims it, so the
// caller parks an active snapshot like the runner does.
func ciWaitFixture(t *testing.T, db *Store, repo string, number int) Task {
	t.Helper()
	return waitFixture(t, db, repo, number)
}

func parkCI(t *testing.T, db *Store, expected Task, phase string, record *CIWait, due time.Time) Task {
	t.Helper()
	parked, err := db.ParkCIWait(context.Background(), expected, phase, nil, record, due)
	if err != nil {
		t.Fatalf("park CI wait: %v", err)
	}
	return parked
}

func reload(t *testing.T, db *Store, id string) Task {
	t.Helper()
	current, err := db.Task(context.Background(), id)
	if err != nil {
		t.Fatalf("reload %s: %v", id, err)
	}
	return current
}

func ciWaitRecord(phase string, task Task, head string) *CIWait {
	now := time.Now().UTC()
	return &CIWait{
		Phase: phase, PRNumber: task.PRNumber, HeadSHA: head,
		BaseSHA: task.ReviewedBaseSHA, BaseBranch: "main",
		Reason:   "托管 GitHub CI 等待中（阶段 reviewing，已等待 1s）",
		Attempts: 1, FirstPendingAt: now, LastProgressAt: now,
	}
}

// A park pins the interrupted phase, releases the slot and persists the
// due gate the admission consumes.
func TestParkCIWaitPinsPhaseAndReleasesSlot(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 17
		current.ReviewedSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		current.ReviewedBaseSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().UTC().Add(-time.Second)
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt = due.Add(-2 * time.Minute)
	record.LastProgressAt = due.Add(-time.Minute)
	parked := parkCI(t, db, current, CIWaitReviewing, record, due)
	if parked.State != Queued || parked.ResumeState != CIWaitReviewing {
		t.Fatalf("parked state = %s/%s, want queued pinning reviewing", parked.State, parked.ResumeState)
	}
	if parked.CIWait == nil || parked.CIWait.Phase != CIWaitReviewing || parked.CIWait.PRNumber != 17 ||
		parked.CIWait.HeadSHA != current.ReviewedSHA {
		t.Fatalf("parked record = %+v", parked.CIWait)
	}
	if !parked.WaitDue.Equal(due) {
		t.Fatalf("parked due = %s, want %s", parked.WaitDue, due)
	}
	if used, err := db.ActiveCount(ctx); err != nil || used != 0 {
		t.Fatalf("parked CI wait holds a slot: %d (%v)", used, err)
	}
	// Due: admission restores the pinned phase and consumes the record.
	admitted, ok, err := db.Claim(ctx, 1, []string{"org/ci"})
	if err != nil || !ok || admitted.ID != parked.ID {
		t.Fatalf("due admission: %+v %t (%v)", admitted, ok, err)
	}
	if admitted.State != Reviewing || admitted.ResumeState != "" || admitted.CIWait == nil {
		t.Fatalf("admitted CI wait shape: %+v", admitted)
	}
	if !admitted.WaitDue.IsZero() || admitted.ExternalWait != nil {
		t.Fatalf("admission left wait bookkeeping: %+v", admitted)
	}
}

// A claim of an already-parked wait continues the episode: attempts and the
// first-pending clock survive, so elapsed time and deadlines are preserved
// across queued restarts and automatic retries.
func TestParkCIWaitContinuesEpisode(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-episode", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 3
		current.ReviewedSHA = "cccccccccccccccccccccccccccccccccccccccc"
		current.ReviewedBaseSHA = "dddddddddddddddddddddddddddddddddddddddd"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	first := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	first.FirstPendingAt = time.Now().UTC().Add(-3 * time.Hour)
	first.LastProgressAt = first.FirstPendingAt
	parked := parkCI(t, db, current, CIWaitReviewing, first, time.Now().UTC().Add(-time.Second))
	if parked.CIWait.Attempts != 1 || !parked.CIWait.FirstPendingAt.Equal(first.FirstPendingAt) {
		t.Fatalf("first episode = %+v", parked.CIWait)
	}
	// Re-claim and re-park: the episode continues with attempts 2 and the
	// preserved first-pending instant.
	claimed, ok, err := db.Claim(ctx, 1, []string{"org/ci-episode"})
	if err != nil || !ok {
		t.Fatalf("reclaim: %t (%v)", ok, err)
	}
	second := ciWaitRecord(CIWaitReviewing, claimed, claimed.ReviewedSHA)
	second.FirstPendingAt = time.Now().UTC()
	second.LastProgressAt = second.FirstPendingAt
	reparked, err := db.ParkCIWait(ctx, claimed, CIWaitReviewing, parked.CIWait, second, time.Now().UTC().Add(time.Minute))
	if err != nil {
		t.Fatalf("re-park: %v", err)
	}
	if reparked.CIWait == nil || reparked.CIWait.Attempts != 2 ||
		!reparked.CIWait.FirstPendingAt.Equal(first.FirstPendingAt) ||
		reparked.CIWait.LastProgressAt.Before(first.LastProgressAt) {
		t.Fatalf("continued episode = %+v", reparked.CIWait)
	}
}

// Park refusals: an active attempt without a matching phase, a pending
// effect, an existing external wait, and a moved row all conflict without
// writing.
func TestParkCIWaitRefusals(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-refuse", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 21
		current.ReviewedSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbc"
		current.ReviewedBaseSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbd"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, claimed, claimed.ReviewedSHA)
	record.FirstPendingAt, record.LastProgressAt = now, now
	if _, err := db.ParkCIWait(ctx, claimed, CIWaitMerging, nil, record, now.Add(time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("phase mismatch park = %v, want conflict", err)
	}
	if _, err := db.ParkCIWait(ctx, claimed, CIWaitReviewing, nil, record, now.Add(time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("invalid record park = %v, want conflict", err)
	}
	valid := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	valid.FirstPendingAt, valid.LastProgressAt = now, now
	if _, err := db.ParkCIWait(ctx, current, CIWaitReviewing, nil, valid, now.Add(time.Minute)); err != nil {
		t.Fatalf("valid park: %v", err)
	}
	current, err = db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ParkCIWait(ctx, current, CIWaitReviewing, nil, valid, now.Add(time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-park of queued task = %v, want conflict", err)
	}
}

// Retire clears the record under the caller's snapshot; a moved row
// conflicts.
func TestRetireCIWait(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-retire", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 9
		current.ReviewedSHA = "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
		current.ReviewedBaseSHA = "ffffffffffffffffffffffffffffffffffffffff"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt, record.LastProgressAt = now, now
	parked := parkCI(t, db, current, CIWaitReviewing, record, now.Add(time.Minute))
	retired, err := db.RetireCIWait(ctx, parked)
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	if retired.CIWait != nil {
		t.Fatalf("retired record survived: %+v", retired.CIWait)
	}
	if _, err := db.RetireCIWait(ctx, parked); !errors.Is(err, ErrConflict) {
		t.Fatalf("double retire = %v, want conflict", err)
	}
}

// Escalation converts a parked or mid-attempt wait into the ordinary
// reconcile pause of its phase with a bounded single-line prompt that
// names phase, elapsed wait, known failures and unfinished checks and
// carries no commands.
func TestEscalateCIWait(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-escalate", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 11
		current.ReviewedSHA = "1111111111111111111111111111111111111111"
		current.ReviewedBaseSHA = "2222222222222222222222222222222222222222"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt = now.Add(-35 * time.Minute)
	record.LastProgressAt = record.FirstPendingAt
	record.KnownFailures = []CICheckState{{Name: "build", Conclusion: "FAILURE"}}
	record.Unfinished = []CICheckState{{Name: "test", Status: "IN_PROGRESS"}}
	parked := parkCI(t, db, current, CIWaitReviewing, record, now.Add(time.Minute))
	escalated, prompt, err := db.EscalateCIWait(ctx, parked, parked.CIWait, now, "托管 GitHub CI 等待缺少证据", "30m0s 内未观察到任何预期检查结果")
	if err != nil {
		t.Fatalf("escalate: %v", err)
	}
	if escalated.State != Reconcile || escalated.ResumeState != Reviewing || escalated.CIWait != nil {
		t.Fatalf("escalated task = %+v", escalated)
	}
	if escalated.ReconcileReason != prompt {
		t.Fatalf("reconcile reason = %q, want %q", escalated.ReconcileReason, prompt)
	}
	for _, want := range []string{"阶段 review", "已等待", "已知失败检查：build (FAILURE)", "未完成检查：test (IN_PROGRESS)", "托管 GitHub CI 等待缺少证据"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("escalation prompt misses %q: %q", want, prompt)
		}
	}
	if strings.Contains(prompt, "/resume") || strings.Contains(prompt, "/cancel") {
		t.Errorf("escalation prompt embeds commands: %q", prompt)
	}
	if strings.ContainsAny(prompt, "\r\n") || len([]rune(prompt)) > 600 {
		t.Errorf("escalation prompt is not a bounded single line: %q", prompt)
	}
	if _, err := db.OpenAttention(ctx, escalated.ID); err != nil {
		t.Fatalf("escalation attention: %v", err)
	}
}

// Any binding change retires a stale CI wait record in the same save, so a
// moved head/base, a pending effect, or a phase transition can never carry
// obsolete wait evidence.
func TestSaveTaskRetiresStaleCIWait(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-stale", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 12
		current.ReviewedSHA = "3333333333333333333333333333333333333333"
		current.ReviewedBaseSHA = "4444444444444444444444444444444444444444"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt, record.LastProgressAt = now, now
	parked := parkCI(t, db, current, CIWaitReviewing, record, now.Add(time.Minute))

	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.ReviewedBaseSHA = "5555555555555555555555555555555555555555"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Task(ctx, parked.ID); err != nil || got.CIWait != nil {
		t.Fatalf("moved base kept the CI wait: %+v (%v)", got.CIWait, err)
	}

	// A merging-phase record with a different head is stale.
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.ReviewedBaseSHA = "4444444444444444444444444444444444444444"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	record2 := ciWaitRecord(CIWaitMerging, parked, parked.ReviewedSHA)
	record2.FirstPendingAt, record2.LastProgressAt = now, now
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.State = Queued
		current.ResumeState = Merging
		current.CIWait = record2
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.ReviewedSHA = "6666666666666666666666666666666666666666"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Task(ctx, parked.ID); err != nil || got.CIWait != nil {
		t.Fatalf("moved head kept the merging CI wait: %+v (%v)", got.CIWait, err)
	}

	// A pending effect always retires the record.
	record3 := ciWaitRecord(CIWaitReviewing, parked, parked.ReviewedSHA)
	record3.FirstPendingAt, record3.LastProgressAt = now, now
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.ReviewedSHA = "3333333333333333333333333333333333333333"
		current.ResumeState = Reviewing
		current.CIWait = record3
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.PendingEffect = "push:" + current.ReviewedSHA
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Task(ctx, parked.ID); err != nil || got.CIWait != nil || got.PendingEffect == "" {
		t.Fatalf("pending effect kept the CI wait: %+v (%v)", got.CIWait, err)
	}
}

// waitableCause builds a typed external failure without importing the
// daemon GitHub adapter.
type waitableCause struct{ cause error }

func (w waitableCause) Error() string { return w.cause.Error() }
func (w waitableCause) Unwrap() error { return w.cause }
func (w waitableCause) FailureClass() (gitexec.FailureClass, bool) {
	return gitexec.FailureWaitable, true
}

// A waitable external failure interleaved with a parked CI wait supersedes
// the healthy wait in the same transaction without orphaning anything: the
// CI record is dropped, the external episode (first-failure clock and
// attempts) is preserved, and the ordinary reconcile resume stays intact.
func TestExternalWaitSupersedesCIWaitPreservingEpisode(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-interleave", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 13
		current.ReviewedSHA = "7777777777777777777777777777777777777777"
		current.ReviewedBaseSHA = "8888888888888888888888888888888888888888"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt = now.Add(-time.Minute)
	record.LastProgressAt = now.Add(-time.Minute)
	parkCI(t, db, current, CIWaitReviewing, record, now.Add(-time.Second))

	// The due admission restores the reviewing attempt, which then hits a
	// waitable external failure; the owning gate parks it through the
	// shared external-wait primitive.
	resumedAttempt, ok, err := db.Claim(ctx, 1, []string{"org/ci-interleave"})
	if err != nil || !ok || resumedAttempt.State != Reviewing {
		t.Fatalf("due CI admission: %+v %t (%v)", resumedAttempt, ok, err)
	}
	park := ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "push timeout", Reason: "push timed out",
		FailedAt: now, NextAttempt: now.Add(-time.Second),
		ResumePhase: Reviewing, ResumeAction: reconcile.Resume,
	}
	combined, err := db.ParkExternalWait(ctx, resumedAttempt, park)
	if err != nil {
		t.Fatalf("external park over CI wait: %v", err)
	}
	if combined.ExternalWait == nil || combined.CIWait != nil {
		t.Fatalf("interleaved park = external %+v ci %+v", combined.ExternalWait, combined.CIWait)
	}
	if combined.WaitEpisode == nil || combined.WaitEpisode.Class != WaitClassWaitable ||
		!combined.WaitEpisode.FirstFailedAt.Equal(now) {
		t.Fatalf("external episode was not established: %+v", combined.WaitEpisode)
	}
	// The external wait owns the due gate; the CI wait record cannot come
	// back until the external episode ends.
	if _, err := db.ParkCIWait(ctx, reload(t, db, combined.ID), CIWaitReviewing, nil, record, now.Add(time.Minute)); !errors.Is(err, ErrConflict) {
		t.Fatalf("CI park over external wait = %v, want conflict", err)
	}
	// The ordinary admission restores the phase; the episode survives so a
	// repeat failure escalates the same schedule.
	resumed, ok, err := db.Claim(ctx, 1, []string{"org/ci-interleave"})
	if err != nil || !ok || resumed.State != Reviewing {
		t.Fatalf("due external admission: %+v %t (%v)", resumed, ok, err)
	}
	_ = resumedAttempt
	if resumed.WaitEpisode == nil || resumed.WaitEpisode.Attempts != 1 {
		t.Fatalf("episode lost across admission: %+v", resumed.WaitEpisode)
	}
	again, err := db.ParkExternalWait(ctx, reload(t, db, resumed.ID), ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "push timeout", Reason: "push timed out",
		FailedAt: now.Add(time.Minute), NextAttempt: now.Add(2 * time.Minute),
		ResumePhase: Reviewing, ResumeAction: reconcile.Resume,
	})
	if err != nil {
		t.Fatalf("second external park: %v", err)
	}
	if again.WaitEpisode.Attempts != 2 || !again.WaitEpisode.FirstFailedAt.Equal(now) {
		t.Fatalf("episode did not continue: %+v", again.WaitEpisode)
	}
}

// A terminal state or a reconcile pause drops the CI wait record together
// with the external-wait bookkeeping.
func TestCIWaitClearsOnTerminalAndPause(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	claimed := ciWaitFixture(t, db, "org/ci-terminal", 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.State = Reviewing
		current.PRNumber = 14
		current.ReviewedSHA = "9999999999999999999999999999999999999999"
		current.ReviewedBaseSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaab"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	record := ciWaitRecord(CIWaitReviewing, current, current.ReviewedSHA)
	record.FirstPendingAt, record.LastProgressAt = now, now
	parked := parkCI(t, db, current, CIWaitReviewing, record, now.Add(time.Minute))
	if _, err := db.UpdateTask(ctx, parked.ID, Queued, func(current *Task) error {
		current.State = Cancelled
		current.ResumeState = ""
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := db.Task(ctx, parked.ID); err != nil || got.CIWait != nil || !got.WaitDue.IsZero() {
		t.Fatalf("cancelled task kept CI wait: %+v (%v)", got.CIWait, err)
	}
}

// The escalation bounds read the record deterministically: missing
// evidence, no progress and the overall cap each fire at their bound and
// not before.
func TestCIWaitBoundPredicates(t *testing.T) {
	base := time.Now().UTC()
	withProgress := &CIWait{FirstPendingAt: base, LastProgressAt: base.Add(time.Hour),
		KnownFailures: []CICheckState{{Name: "x"}}}
	if withProgress.NoEvidence(base.Add(2*time.Hour), 30*time.Minute) {
		t.Error("a wait with failure evidence must not satisfy the missing-evidence bound")
	}
	if withProgress.Stalled(base.Add(90*time.Minute), 60*time.Minute) {
		t.Error("progressed wait must not satisfy the no-progress bound")
	}
	if !withProgress.OverCap(base.Add(4*time.Hour), 4*time.Hour) {
		t.Error("overall cap must fire at 4h even with progress")
	}
	noEvidence := &CIWait{FirstPendingAt: base, LastProgressAt: base}
	if noEvidence.NoEvidence(base.Add(29*time.Minute), 30*time.Minute) {
		t.Error("missing-evidence bound fired early")
	}
	if !noEvidence.NoEvidence(base.Add(30*time.Minute), 30*time.Minute) {
		t.Error("missing-evidence bound did not fire at 30m")
	}
	if !noEvidence.Stalled(base.Add(60*time.Minute), 60*time.Minute) {
		t.Error("no-progress bound did not fire at 60m")
	}
}
