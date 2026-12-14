package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// waitFixture seeds one repo with one queued task and returns the claimed
// (running) snapshot with its revision and execution generation.
func waitFixture(t *testing.T, db *Store, repo string, number int) Task {
	t.Helper()
	task := seedClaimTask(t, db, repo, number, time.Now().UTC())
	claimed, ok, err := db.Claim(context.Background(), 1, []string{repo})
	if err != nil || !ok || claimed.ID != task.ID {
		t.Fatalf("claim %s: %t (%v)", task.ID, ok, err)
	}
	return claimed
}

func parkWait(t *testing.T, db *Store, expected Task, park ExternalWaitPark) Task {
	t.Helper()
	parked, err := db.ParkExternalWait(context.Background(), expected, park)
	if err != nil {
		t.Fatalf("park %s: %v", expected.ID, err)
	}
	return parked
}

func waitEventPayloads(t *testing.T, db *Store, eventType string) []json.RawMessage {
	t.Helper()
	events, _, _, err := db.Events(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var payloads []json.RawMessage
	for _, event := range events {
		if event.Type == eventType {
			payloads = append(payloads, event.Payload)
		}
	}
	return payloads
}

// waitGroupMembers reads the persisted membership of one cause group.
func waitGroupMembers(t *testing.T, db *Store, class, causeKey string) []WaitGroupMember {
	t.Helper()
	var members []WaitGroupMember
	err := db.Change(context.Background(), func(tx *Tx) error {
		group, err := tx.loadWaitGroup(waitGroupKey(class, causeKey))
		if err != nil {
			return err
		}
		if group != nil {
			members = group.members
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return members
}

// A park pins the interrupted phase in resume_state, keeps the legacy queued
// state with the persisted overlay, bumps the execution generation through
// the ordinary CAS save, and releases the concurrency slot.
func TestParkExternalWaitPinsPhaseAndReleasesSlot(t *testing.T) {
	db := openSchedulerFixture(t)
	claimed := waitFixture(t, db, "org/wait", 1)
	failedAt := time.Now().UTC().Add(-time.Minute)
	next := time.Now().UTC().Add(time.Minute)

	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "git ls-remote timeout",
		Reason: "git ls-remote timed out", FailedAt: failedAt, NextAttempt: next,
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if parked.State != Queued || parked.ResumeState != Running {
		t.Fatalf("parked state = %s/%s, want queued pinning running", parked.State, parked.ResumeState)
	}
	if parked.ExternalWait == nil || parked.ExternalWait.Phase != Running ||
		parked.ExternalWait.Class != WaitClassWaitable || parked.ExternalWait.Attempts != 1 ||
		!parked.ExternalWait.FirstFailedAt.Equal(failedAt) || !parked.ExternalWait.NextAttemptAt.Equal(next) {
		t.Fatalf("parked overlay = %+v", parked.ExternalWait)
	}
	if parked.WaitEpisode == nil || parked.WaitEpisode.Attempts != 1 ||
		parked.WaitEpisode.CauseKey != "git ls-remote timeout" {
		t.Fatalf("parked episode = %+v", parked.WaitEpisode)
	}
	if !parked.WaitDue.Equal(next) {
		t.Fatalf("parked due = %s, want %s", parked.WaitDue, next)
	}
	if parked.ExecutionGeneration != claimed.ExecutionGeneration+1 {
		t.Fatalf("generation = %d, want %d", parked.ExecutionGeneration, claimed.ExecutionGeneration+1)
	}
	if parked.Revision != claimed.Revision+1 {
		t.Fatalf("revision = %d, want %d", parked.Revision, claimed.Revision+1)
	}
	// A parked wait holds no slot.
	if used, err := db.ActiveCount(context.Background()); err != nil || used != 0 {
		t.Fatalf("active count = %d (%v), want 0", used, err)
	}
	// The pending-effect journal and lead session are untouched by the park.
	if parked.PendingEffect != claimed.PendingEffect || parked.LeadSessionID != claimed.LeadSessionID {
		t.Fatalf("parked task lost fields: %+v", parked)
	}
	// Re-parking a waiting task is not a park: it is not active.
	if _, err := db.ParkExternalWait(context.Background(), parked, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "k", Reason: "r",
		FailedAt: failedAt, NextAttempt: next, ResumePhase: Running,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-park returned %v, want conflict", err)
	}
}

// The pending-effect journal survives a park: the next admission reconciles
// the uncertain remote write before replaying it.
func TestParkPreservesPendingEffectJournal(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/journal"
	task := seedClaimTask(t, db, repo, 1, time.Now().UTC())
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(current *Task) error {
		current.PendingEffect = "push:branch:sha"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim: %t (%v)", ok, err)
	}
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "push timeout", Reason: "push timed out",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if parked.PendingEffect != "push:branch:sha" {
		t.Fatalf("park dropped the pending effect: %q", parked.PendingEffect)
	}
}

// A persisted explicit-consent marker never rides an automatic admission:
// the park replaces it with the caller's ordinary resume action.
func TestParkReplacesExplicitConsent(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/consent"
	claimed := waitFixture(t, db, repo, 1)
	if _, err := db.UpdateTask(ctx, claimed.ID, Running, func(current *Task) error {
		current.ReconcileAction = reconcile.ResumeConfirm + ":push:1:abc"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	parked := parkWait(t, db, current, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "timeout", Reason: "operation timed out",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if parked.ReconcileAction != reconcile.Resume {
		t.Fatalf("park kept action %q, want the ordinary resume", parked.ReconcileAction)
	}
}

// The client-facing task JSON carries the overlay only while parked, with
// exactly the agreed member names.
func TestExternalWaitClientProjection(t *testing.T) {
	db := openSchedulerFixture(t)
	claimed := waitFixture(t, db, "org/json", 1)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: "gh authentication",
		Reason: "gh: authentication failed", FailedAt: time.Now().UTC().Add(-time.Second),
		NextAttempt: time.Now().UTC().Add(-time.Second), ResumePhase: Running, ResumeAction: reconcile.Resume,
	})

	data, err := json.Marshal(parked)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	raw, ok := doc["external_wait"]
	if !ok {
		t.Fatalf("parked task JSON %s carries no external_wait", data)
	}
	var overlay map[string]json.RawMessage
	if err := json.Unmarshal(raw, &overlay); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"phase", "class", "reason", "attempts", "first_failed_at", "next_attempt_at"} {
		if _, ok := overlay[name]; !ok {
			t.Fatalf("overlay %s misses %q", raw, name)
		}
	}
	for name := range overlay {
		switch name {
		case "phase", "class", "reason", "attempts", "first_failed_at", "next_attempt_at":
		default:
			t.Fatalf("overlay carries unexpected member %q", name)
		}
	}

	// Admission hides the overlay: an active attempt never looks like a wait.
	admitted, ok, err := db.Claim(context.Background(), 1, []string{"org/json"})
	if err != nil || !ok {
		t.Fatalf("admission: %t (%v)", ok, err)
	}
	data, err = json.Marshal(admitted)
	if err != nil {
		t.Fatal(err)
	}
	admittedDoc := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &admittedDoc); err != nil {
		t.Fatal(err)
	}
	if _, ok := admittedDoc["external_wait"]; ok {
		t.Fatalf("active attempt still carries external_wait: %s", data)
	}
}

// The due gate keeps a not-yet-due wait out of admission while its slot is
// reused by ordinary work; the due wait is admitted afterwards with its
// pinned phase restored.
func TestDueGateBlocksEarlyAdmissionAndReusesCapacity(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/due"
	claimed := waitFixture(t, db, repo, 1)
	// A second queued task shares the repo queue.
	seedClaimTask(t, db, repo, 2, time.Now().UTC().Add(time.Second))

	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "network timeout",
		Reason: "connection timed out", FailedAt: time.Now().UTC(),
		NextAttempt: time.Now().UTC().Add(time.Hour), ResumePhase: Running,
	})

	// Capacity 1: the not-due wait must stay parked and the fresh queued
	// task must take the slot.
	task, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok || task.ID == parked.ID {
		t.Fatalf("early admission: %+v claimed=%t err=%v", task, ok, err)
	}
	if task.IssueKey != repo+"#2" {
		t.Fatalf("capacity was not reused: %s admitted", task.IssueKey)
	}
	// With capacity 2 the wait still waits: the gate is unconditional.
	if _, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || ok {
		t.Fatalf("not-due wait admitted at free capacity: %t (%v)", ok, err)
	}
	// When due, the wait is admitted and resumes its pinned phase.
	late := parkWait(t, db, task, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "late", Reason: "late",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Reviewing,
	})
	admitted, ok, err := db.Claim(ctx, 2, []string{repo})
	if err != nil || !ok || admitted.ID != late.ID {
		t.Fatalf("due admission: %+v claimed=%t err=%v", admitted, ok, err)
	}
	if admitted.State != Reviewing || admitted.ResumeState != "" {
		t.Fatalf("admitted state = %s/%s, want reviewing restored", admitted.State, admitted.ResumeState)
	}
	if admitted.ExternalWait != nil || !admitted.WaitDue.IsZero() {
		t.Fatalf("admitted task still carries the wait overlay: %+v", admitted.ExternalWait)
	}
	if admitted.WaitEpisode == nil || admitted.WaitEpisode.CauseKey != "late" || admitted.WaitEpisode.Attempts != 1 {
		t.Fatalf("admitted episode = %+v", admitted.WaitEpisode)
	}
}

// The queued merge priority obeys the same due gate: a parked merge hand-off
// that is not yet due stays parked even when it has priority.
func TestMergePriorityHonorsDueGate(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/merge-wait"
	task := seedClaimTask(t, db, repo, 1, time.Now().UTC())
	// approve_merge parks the task for the merge phase.
	if _, err := db.UpdateTask(ctx, task.ID, Queued, func(parked *Task) error {
		parked.ResumeState = Merging
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	queued, err := db.Task(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	parked := parkWait(t, db, queued, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge fetch timeout",
		Reason: "merge queue fetch timed out", FailedAt: time.Now().UTC(),
		NextAttempt: time.Now().UTC().Add(time.Hour), ResumePhase: Merging,
	})
	if parked.State != Queued || parked.ResumeState != Merging {
		t.Fatalf("merge lane re-park changed the pinned phase: %s/%s", parked.State, parked.ResumeState)
	}
	// Merge priority exists, but the wait is not due: nothing is admitted.
	if got, ok, err := db.Claim(ctx, 2, []string{repo}); err != nil || ok {
		t.Fatalf("not-due merge hand-off admitted: %+v %t (%v)", got, ok, err)
	}
	// Retry-now makes it eligible immediately.
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db.Claim(ctx, 2, []string{repo})
	if err != nil || !ok || admitted.ID != parked.ID || admitted.State != Merging {
		t.Fatalf("retried merge hand-off: %+v %t (%v)", admitted, ok, err)
	}
}

// The transaction-level retry the Control API uses shares the Store wrapper's
// exact eligibility: only the parked overlay with its persisted due instant
// is eligible, and the mutation commits inside the caller's transaction.
func TestTxRetryExternalWaitMirrorsStoreEligibility(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/tx-retry"
	claimed := waitFixture(t, db, repo, 1)
	now := time.Now().UTC()

	// An active attempt is not waiting.
	if err := db.Change(ctx, func(tx *Tx) error {
		_, err := tx.RetryExternalWait(claimed.ID, now)
		return err
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("active attempt retry = %v, want conflict", err)
	}

	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "push timeout",
		Reason: "push timed out", FailedAt: now, NextAttempt: now.Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if err := db.Change(ctx, func(tx *Tx) error {
		retried, err := tx.RetryExternalWait(parked.ID, now)
		if err != nil {
			return err
		}
		if retried.ExternalWait == nil || !retried.ExternalWait.NextAttemptAt.Equal(now) ||
			!retried.WaitDue.Equal(now) || retried.State != Queued || retried.ResumeState != Running {
			t.Fatalf("tx retry result: %+v", retried)
		}
		return nil
	}); err != nil {
		t.Fatalf("tx retry: %v", err)
	}
	readBack, err := db.Task(ctx, parked.ID)
	if err != nil || readBack.ExternalWait == nil || !readBack.WaitDue.Equal(now) {
		t.Fatalf("tx retry read-back: %+v err=%v", readBack, err)
	}
}

// A claim is an attempt, not recovery: admission keeps the episode so the
// next failure of the same cause continues the attempt count and keeps the
// original first-failure instant.
func TestEpisodeEscalatesAcrossAdmission(t *testing.T) {
	db := openSchedulerFixture(t)
	repo := "org/episode"
	first := waitFixture(t, db, repo, 1)
	failedAt := time.Now().UTC().Add(-2 * time.Hour)

	parked := parkWait(t, db, first, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "proxy connect timeout",
		Reason: "proxy connect timed out", FailedAt: failedAt,
		NextAttempt: time.Now().UTC().Add(-time.Second), ResumePhase: Running,
	})
	reclaimed, ok, err := db.Claim(context.Background(), 1, []string{repo})
	if err != nil || !ok || reclaimed.ID != parked.ID {
		t.Fatalf("due re-admission: %t (%v)", ok, err)
	}
	again := parkWait(t, db, reclaimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "proxy connect timeout",
		Reason: "proxy connect timed out", FailedAt: time.Now().UTC(),
		NextAttempt: time.Now().UTC().Add(time.Minute), ResumePhase: Running,
	})
	if again.WaitEpisode.Attempts != 2 {
		t.Fatalf("attempts = %d, want 2", again.WaitEpisode.Attempts)
	}
	if !again.WaitEpisode.FirstFailedAt.Equal(failedAt) || !again.ExternalWait.FirstFailedAt.Equal(failedAt) {
		t.Fatalf("first_failed_at = %s/%s, want %s",
			again.WaitEpisode.FirstFailedAt, again.ExternalWait.FirstFailedAt, failedAt)
	}
}

// One durable group per normalized actionable cause: creation emits one
// task.wait_needs_human, real joins and leaves emit membership updates with
// the full persisted membership, unchanged membership emits nothing, and a
// claim keeps the membership across the attempt.
func TestNeedsHumanGroupNoticeAndMembership(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/needs-human"
	const cause = "gh: authentication failed"
	parkNeedsHuman := func(expected Task) Task {
		return parkWait(t, db, expected, ExternalWaitPark{
			Class: WaitClassNeedsHuman, CauseKey: cause, Reason: cause,
			FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
			ResumePhase: Running, ResumeAction: reconcile.Resume,
		})
	}

	// The fixture capacity is one, so each task parks before the next claims.
	// The exclusion keeps the already-parked due task out of the next claim.
	first := waitFixture(t, db, repo, 1)
	parked := parkNeedsHuman(first)
	secondSeeded := seedClaimTask(t, db, repo, 2, time.Now().UTC().Add(time.Second))
	secondClaimed, ok, err := db.ClaimExcluding(ctx, 1, []string{repo}, ClaimExclusion{Deferred: map[string]bool{parked.ID: true}})
	if err != nil || !ok || secondClaimed.ID != secondSeeded.ID {
		t.Fatalf("second fixture claim: %+v %t (%v)", secondClaimed, ok, err)
	}
	second := secondClaimed
	notices := waitEventPayloads(t, db, EventWaitNeedsHuman)
	if len(notices) != 1 {
		t.Fatalf("group creation produced %d notices, want 1", len(notices))
	}
	if members := waitGroupMembers(t, db, WaitClassNeedsHuman, cause); len(members) != 1 || members[0].TaskID != parked.ID {
		t.Fatalf("persisted membership = %+v", members)
	}

	// Same cause, second task: membership update, not a second notice.
	parked2 := parkNeedsHuman(second)
	if notices := waitEventPayloads(t, db, EventWaitNeedsHuman); len(notices) != 1 {
		t.Fatalf("second same-cause park produced a second notice")
	}
	updates := waitEventPayloads(t, db, EventWaitNeedsHumanMember)
	if len(updates) != 1 {
		t.Fatalf("join produced %d membership updates, want 1", len(updates))
	}
	var update waitNeedsHumanEvent
	if err := json.Unmarshal(updates[0], &update); err != nil {
		t.Fatal(err)
	}
	if update.Group != waitGroupKey(WaitClassNeedsHuman, cause) || len(update.Members) != 2 ||
		update.Members[0].TaskID != parked.ID || update.Members[1].TaskID != parked2.ID ||
		update.Members[1].Phase != Running || update.Members[1].Reason != cause {
		t.Fatalf("membership update = %+v", update)
	}

	// A genuinely different repair target lands in its own group. The second
	// slot freed by parking, the other repo's task can claim and park.
	other := waitFixture(t, db, "org/other-cause", 1)
	otherParked := parkWait(t, db, other, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: "ssl certificate verify failed", Reason: cause,
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if members := waitGroupMembers(t, db, WaitClassNeedsHuman, "ssl certificate verify failed"); len(members) != 1 || members[0].TaskID != otherParked.ID {
		t.Fatalf("second group membership = %+v", members)
	}
	if len(waitEventPayloads(t, db, EventWaitNeedsHuman)) != 2 {
		t.Fatalf("second group creation produced no own notice")
	}

	// The claim is an attempt: membership survives it and no leave fires.
	if _, ok, err := db.Claim(ctx, 3, []string{repo}); err != nil || !ok {
		t.Fatalf("claim parked needs-human task: %t (%v)", ok, err)
	}
	if members := waitGroupMembers(t, db, WaitClassNeedsHuman, cause); len(members) != 2 {
		t.Fatalf("membership did not survive the attempt: %+v", members)
	}
	if updates := waitEventPayloads(t, db, EventWaitNeedsHumanMember); len(updates) != 1 {
		t.Fatalf("claim fired %d membership updates, want none", len(updates))
	}
}

// The once-per-episode notice fires exactly once across evaluations,
// admission, re-parks and restarts, and a due claim at the horizon cannot
// swallow it.
func TestWaitNoticeOncePerEpisode(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	const horizon = time.Hour
	repo := "org/notice"
	first := waitFixture(t, db, repo, 1)
	failedAt := time.Now().UTC().Add(-2 * horizon)
	parked := parkWait(t, db, first, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "transfer reset", Reason: "connection was reset",
		FailedAt: failedAt, NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})

	noticed, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon)
	if err != nil || len(noticed) != 1 || noticed[0].ID != parked.ID {
		t.Fatalf("first notice: %+v (%v)", noticed, err)
	}
	payloads := waitEventPayloads(t, db, EventWaitNotice)
	if len(payloads) != 1 {
		t.Fatalf("notice events = %d, want 1", len(payloads))
	}
	var event waitNoticeEvent
	if err := json.Unmarshal(payloads[0], &event); err != nil {
		t.Fatal(err)
	}
	if event.TaskID != parked.ID || event.Phase != Running || event.Class != WaitClassWaitable ||
		event.Attempts != 1 || !event.FirstFailedAt.Equal(failedAt) || event.NextAttemptAt == nil {
		t.Fatalf("notice payload = %+v", event)
	}

	// An immediate second evaluation does not repeat.
	if again, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon); err != nil || len(again) != 0 {
		t.Fatalf("repeat notice: %+v (%v)", again, err)
	}

	// The stamp survives admission and a re-park: still no second notice.
	reclaimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("re-admission: %t (%v)", ok, err)
	}
	if _, err := db.NoticeDueExternalWaits(ctx, reclaimed.UpdatedAt.Add(time.Minute), horizon); err != nil {
		t.Fatal(err)
	}
	_ = parkWait(t, db, reclaimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "transfer reset", Reason: "connection was reset",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if again, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon); err != nil || len(again) != 0 {
		t.Fatalf("notice repeated after re-park: %+v (%v)", again, err)
	}
}

// A claim that crosses the horizon leaves the notice pending: the episode
// outlives the attempt, so the next evaluation still fires with no scheduled
// next attempt.
func TestWaitNoticeSurvivesDueClaim(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	const horizon = time.Hour
	repo := "org/notice-boundary"
	first := waitFixture(t, db, repo, 1)
	// Parked just before the horizon, due immediately after it.
	failedAt := time.Now().UTC().Add(-horizon + time.Minute)
	parked := parkWait(t, db, first, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "handshake reset", Reason: "tls handshake failed",
		FailedAt: failedAt, NextAttempt: time.Now().UTC(),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if _, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon); err != nil {
		t.Fatal(err)
	}
	// The due claim happens before any notice evaluation.
	admitted, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok || admitted.ID != parked.ID {
		t.Fatalf("boundary claim: %t (%v)", ok, err)
	}
	noticed, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC().Add(2*time.Minute), horizon)
	if err != nil || len(noticed) != 1 || noticed[0].ID != parked.ID {
		t.Fatalf("notice after boundary claim: %+v (%v)", noticed, err)
	}
	payloads := waitEventPayloads(t, db, EventWaitNotice)
	var event waitNoticeEvent
	if err := json.Unmarshal(payloads[len(payloads)-1], &event); err != nil {
		t.Fatal(err)
	}
	if event.NextAttemptAt != nil {
		t.Fatalf("mid-attempt notice reports a next attempt: %+v", event)
	}
}

// Restart safety: the notice stamp, overlay, episode and due instant are all
// durable, and a restarted daemon neither repeats the notice nor admits the
// wait early.
func TestExternalWaitSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wait.sqlite")
	ctx := context.Background()
	const horizon = time.Hour
	repo := "org/restart"

	failedAt := time.Now().UTC().Add(-2 * horizon)
	next := time.Now().UTC().Add(30 * time.Minute)

	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	claimed := waitFixture(t, db, repo, 1)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: "proxy auth", Reason: "proxy authentication failed",
		FailedAt: failedAt, NextAttempt: next, ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if noticed, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon); err != nil || len(noticed) != 1 {
		t.Fatalf("pre-restart notice: %+v (%v)", noticed, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	stored, err := reopened.Task(ctx, parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ExternalWait == nil || !stored.ExternalWait.NextAttemptAt.Equal(next) ||
		stored.WaitEpisode == nil || stored.WaitEpisode.NoticeAt.IsZero() {
		t.Fatalf("restarted wait state = %+v / %+v", stored.ExternalWait, stored.WaitEpisode)
	}
	// No repeat notice, no early admission, and the group persists.
	if again, err := reopened.NoticeDueExternalWaits(ctx, time.Now().UTC(), horizon); err != nil || len(again) != 0 {
		t.Fatalf("restart repeated the notice: %+v (%v)", again, err)
	}
	if _, ok, err := reopened.Claim(ctx, 2, []string{repo}); err != nil || ok {
		t.Fatalf("restart admitted the not-due wait: %t (%v)", ok, err)
	}
	if members := waitGroupMembers(t, reopened, WaitClassNeedsHuman, "proxy auth"); len(members) != 1 {
		t.Fatalf("restarted membership = %+v", members)
	}
}

// Retry-now advances only a currently waiting task and leaves the state,
// pinned phase and execution generation untouched.
func TestRetryExternalWaitOnlyEligibleWaitingTask(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/retry"
	claimed := waitFixture(t, db, repo, 1)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: "credentials expired", Reason: "authentication failed",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	now := time.Now().UTC()
	retried, err := db.RetryExternalWait(ctx, parked.ID, now)
	if err != nil {
		t.Fatalf("retry now: %v", err)
	}
	if !retried.WaitDue.Equal(now) || !retried.ExternalWait.NextAttemptAt.Equal(now) {
		t.Fatalf("retry due = %s/%s, want %s", retried.WaitDue, retried.ExternalWait.NextAttemptAt, now)
	}
	if retried.State != Queued || retried.ResumeState != Running || retried.ExecutionGeneration != parked.ExecutionGeneration {
		t.Fatalf("retry changed the parked identity: %+v", retried)
	}
	if _, ok, err := db.Claim(ctx, 1, []string{repo}); err != nil || !ok {
		t.Fatalf("retried wait not admitted: %t (%v)", ok, err)
	}
	// An active attempt is not waiting: retry-now conflicts.
	active, err := db.Task(ctx, parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.RetryExternalWait(ctx, active.ID, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("retry on active attempt returned %v, want conflict", err)
	}
}

// The explicit clear is owner-guarded, refuses a parked task, and ends the
// episode including its group membership.
func TestClearWaitEpisodeGuards(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/clear"
	claimed := waitFixture(t, db, repo, 1)
	const cause = "gh rate limited"
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: cause, Reason: cause,
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	// Parked tasks end their wait through admission, retry scheduling,
	// cancellation or pauses — not through the progress clear.
	if _, err := db.ClearWaitEpisode(ctx, parked); !errors.Is(err, ErrConflict) {
		t.Fatalf("clear while parked returned %v, want conflict", err)
	}
	// A stale snapshot cannot clear.
	reclaimed, ok, err := db.Claim(ctx, 1, []string{repo})
	if err != nil || !ok {
		t.Fatalf("re-admission: %t (%v)", ok, err)
	}
	stale := reclaimed
	stale.Revision--
	if _, err := db.ClearWaitEpisode(ctx, stale); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale clear returned %v, want conflict", err)
	}
	cleared, err := db.ClearWaitEpisode(ctx, reclaimed)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}
	if cleared.WaitEpisode != nil {
		t.Fatalf("episode survived the clear: %+v", cleared.WaitEpisode)
	}
	if members := waitGroupMembers(t, db, WaitClassNeedsHuman, cause); len(members) != 0 {
		t.Fatalf("membership survived the clear: %+v", members)
	}
	leaves := waitEventPayloads(t, db, EventWaitNeedsHumanMember)
	if len(leaves) != 1 {
		t.Fatalf("leave produced %d membership updates, want 1", len(leaves))
	}
	var update waitNeedsHumanEvent
	if err := json.Unmarshal(leaves[0], &update); err != nil {
		t.Fatal(err)
	}
	if len(update.Members) != 0 {
		t.Fatalf("leave update = %+v, want an empty membership", update)
	}
}

// Terminal states and deterministic reconcile pauses end the episode and its
// group membership in the same save, while needs_input waits do not.
func TestPauseAndTerminalClearEpisode(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/pause"
	const cause = "repo permission denied"

	claimed := waitFixture(t, db, repo, 1)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassNeedsHuman, CauseKey: cause, Reason: cause,
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	// A deterministic reconcile pause ends the episode.
	reconciled, err := db.UpdateTask(ctx, parked.ID, Queued, func(task *Task) error {
		task.State, task.ResumeState = Reconcile, Running
		task.ReconcileReason = "deterministic failure"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if reconciled.ExternalWait != nil || reconciled.WaitEpisode != nil || !reconciled.WaitDue.IsZero() {
		t.Fatalf("reconcile pause kept the wait: %+v %+v", reconciled.ExternalWait, reconciled.WaitEpisode)
	}
	if members := waitGroupMembers(t, db, WaitClassNeedsHuman, cause); len(members) != 0 {
		t.Fatalf("reconcile pause kept the membership: %+v", members)
	}

	// Cancellation stays in the HITL lifecycle; the storage save clears the
	// overlay when the task reaches the terminal state.
	cancelled, err := db.UpdateTask(ctx, reconciled.ID, Reconcile, func(task *Task) error {
		task.State = Cancelled
		task.ResumeState = ""
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cancelled.State != Cancelled || cancelled.ExternalWait != nil || cancelled.WaitEpisode != nil {
		t.Fatalf("cancel kept the wait: %+v", cancelled)
	}
}

// Park safety: revision/generation ownership, ordinary-only resume actions,
// class validation and the bounded single-line cause.
func TestParkExternalWaitSafety(t *testing.T) {
	db := openSchedulerFixture(t)
	repo := "org/safety"
	claimed := waitFixture(t, db, repo, 1)
	base := ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "timeout", Reason: "operation timed out",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	}

	staleGeneration := claimed
	staleGeneration.ExecutionGeneration++
	if _, err := db.ParkExternalWait(context.Background(), staleGeneration, base); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale generation park returned %v, want conflict", err)
	}
	staleRevision := claimed
	staleRevision.Revision--
	if _, err := db.ParkExternalWait(context.Background(), staleRevision, base); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale revision park returned %v, want conflict", err)
	}
	consent := base
	consent.ResumeAction = reconcile.ResumeConfirm + ":push:1:abc"
	if _, err := db.ParkExternalWait(context.Background(), claimed, consent); err == nil {
		t.Fatal("park accepted an explicit-consent resume action")
	}
	badClass := base
	badClass.Class = "transient"
	if _, err := db.ParkExternalWait(context.Background(), claimed, badClass); err == nil {
		t.Fatal("park accepted an unknown class")
	}
	badPhase := base
	badPhase.ResumePhase = Queued
	if _, err := db.ParkExternalWait(context.Background(), claimed, badPhase); err == nil {
		t.Fatal("park accepted a non-active resume phase")
	}

	// The cause is persisted bounded and single-line no matter the input.
	unbounded := base
	unbounded.Reason = "line one\nline two\ttabbed  " + strings.Repeat("x", 400)
	parked, err := db.ParkExternalWait(context.Background(), claimed, unbounded)
	if err != nil {
		t.Fatalf("bounded park: %v", err)
	}
	if strings.ContainsAny(parked.ExternalWait.Reason, "\n\r\t") {
		t.Fatalf("persisted reason kept control runes: %q", parked.ExternalWait.Reason)
	}
	if len([]rune(parked.ExternalWait.Reason)) > maxWaitCauseRunes {
		t.Fatalf("persisted reason = %d runes, want at most %d", len([]rune(parked.ExternalWait.Reason)), maxWaitCauseRunes)
	}
	if !strings.HasPrefix(parked.ExternalWait.Reason, "line one line two tabbed") {
		t.Fatalf("persisted reason folded the line: %q", parked.ExternalWait.Reason)
	}
}

// NextExternalWaitDue reports the earliest persisted due instant across the
// waiting tasks and nothing when none wait.
func TestNextExternalWaitDue(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/next-due"
	first := waitFixture(t, db, repo, 1)
	if _, ok, err := db.NextExternalWaitDue(ctx); err != nil || ok {
		t.Fatalf("empty due = %t (%v)", ok, err)
	}
	soon := time.Now().UTC().Add(time.Minute)
	later := time.Now().UTC().Add(time.Hour)
	parkWait(t, db, first, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "a", Reason: "a",
		FailedAt: time.Now().UTC(), NextAttempt: later, ResumePhase: Running,
	})
	second := waitFixture(t, db, repo, 2)
	parkWait(t, db, second, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "b", Reason: "b",
		FailedAt: time.Now().UTC(), NextAttempt: soon, ResumePhase: Running,
	})
	due, ok, err := db.NextExternalWaitDue(ctx)
	if err != nil || !ok || !due.Equal(soon) {
		t.Fatalf("earliest due = %s %t (%v), want %s", due, ok, err, soon)
	}
}

// A pre-wait database (dev v30, before the #454 substrate at v31) migrates
// additively: legacy rows keep their data, the wait columns start empty, a
// legacy queued task is claimable through the due gate, and reopening stays
// stable.
func TestExternalWaitMigrationFromLegacyDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-wait.sqlite")

	// Shape a real dev v30 database: migrate a fresh store, then drop the
	// v31 wait substrate and rewind the version stamp (dev's v29/v30 board
	// read history and Worker identity substrate stay in place).
	seeded := func() string {
		db, err := Open(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		task := seedClaimTask(t, db, "org/legacy", 1, time.Now().UTC())
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}()
	raw, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ddl := range []string{
		`ALTER TABLE tasks DROP COLUMN external_wait_json`,
		`ALTER TABLE tasks DROP COLUMN wait_episode_json`,
		`ALTER TABLE tasks DROP COLUMN wait_next_attempt_at`,
		`DROP TABLE wait_cause_groups`,
		`DROP TABLE audit_attempts`,
		`PRAGMA user_version = 30`,
	} {
		if _, err := raw.db.Exec(ddl); err != nil {
			t.Fatalf("shape dev v30: %v", err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(path, 100)
	if err != nil {
		t.Fatalf("migrate legacy database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.Change(ctx, func(tx *Tx) error {
		return tx.QueryRow("PRAGMA user_version").Scan(&version)
	}); err != nil || version != schemaVersion {
		t.Fatalf("migrated version = %d (%v), want %d", version, err, schemaVersion)
	}
	legacy, err := db.Task(ctx, seeded)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ExternalWait != nil || legacy.WaitEpisode != nil || !legacy.WaitDue.IsZero() {
		t.Fatalf("legacy row grew wait state: %+v", legacy)
	}
	// The legacy queued task admits through the gate like before.
	claimed, ok, err := db.Claim(ctx, 1, []string{"org/legacy"})
	if err != nil || !ok || claimed.ID != seeded {
		t.Fatalf("legacy claim: %+v %t (%v)", claimed, ok, err)
	}
	// And the new substrate works on the migrated database.
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "post-migration", Reason: "connection reset",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(-time.Second),
		ResumePhase: Running,
	})
	if got, ok, err := db.Claim(ctx, 1, []string{"org/legacy"}); err != nil || !ok || got.ID != parked.ID {
		t.Fatalf("post-migration due admission: %+v %t (%v)", got, ok, err)
	}
}

// The task.updated event stream carries the parked overlay so current
// clients render the wait, and the admission event drops it.
func TestExternalWaitEventProjection(t *testing.T) {
	db := openSchedulerFixture(t)
	repo := "org/events"
	claimed := waitFixture(t, db, repo, 1)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "event projection", Reason: "transfer closed",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Running,
	})
	events, _, _, err := db.Events(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	var parkedOverlay, admittedOverlay bool
	for _, event := range events {
		if event.Type != "task.updated" || event.TaskID != parked.ID {
			continue
		}
		var doc struct {
			ExternalWait *json.RawMessage `json:"external_wait"`
			State        string           `json:"state"`
		}
		if err := json.Unmarshal(event.Payload, &doc); err != nil {
			t.Fatal(err)
		}
		if doc.State == Queued && doc.ExternalWait != nil {
			parkedOverlay = true
		}
		if doc.State == Running && doc.ExternalWait == nil {
			admittedOverlay = true
		}
	}
	if !parkedOverlay || !admittedOverlay {
		t.Fatalf("overlay projection parked=%t admitted=%t", parkedOverlay, admittedOverlay)
	}
}

// The peer-wait marker records that the latest park answered a lane blockage
// caused by another task, not a new external failure of this one. It
// persists through admission with the episode and the next ordinary park
// clears it, so a genuine failure blocks the recorded batch again.
func TestWaitEpisodePeerWaitMarkerPersistence(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := context.Background()
	repo := "org/peer-wait"
	claimed := waitFixture(t, db, repo, 1)

	parked, err := db.ParkExternalWait(ctx, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge queue publish waits for the parked external wait to be claimed",
		Reason:   "merge queue publish waits for the parked external wait to be claimed: task peer-1",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Merging, PeerWait: true,
	})
	if err != nil {
		t.Fatalf("peer park: %v", err)
	}
	if parked.WaitEpisode == nil || !parked.WaitEpisode.PeerWait {
		t.Fatalf("peer park must record the marker: %+v", parked.WaitEpisode)
	}
	if parked.ExternalWait == nil || parked.State != Queued || parked.ResumeState != Merging {
		t.Fatalf("peer park shape: %+v", parked)
	}
	// the marker survives the private episode JSON round-trip
	reloaded, err := db.Task(ctx, parked.ID)
	if err != nil || reloaded.WaitEpisode == nil || !reloaded.WaitEpisode.PeerWait {
		t.Fatalf("marker must persist: %+v, %v", reloaded.WaitEpisode, err)
	}

	// admission consumes the overlay and keeps the episode with its marker
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db.Claim(ctx, 2, []string{repo})
	if err != nil || !ok || admitted.ID != parked.ID || admitted.ExternalWait != nil {
		t.Fatalf("due claim: %+v %t (%v)", admitted, ok, err)
	}
	if admitted.WaitEpisode == nil || !admitted.WaitEpisode.PeerWait {
		t.Fatalf("the marker must survive the claim: %+v", admitted.WaitEpisode)
	}

	// the next ordinary park is a genuine failure: the marker clears
	reParked, err := db.ParkExternalWait(ctx, admitted, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "merge fetch connection refused",
		Reason:   "merge queue fetch failed: connection refused",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ResumePhase: Merging,
	})
	if err != nil {
		t.Fatalf("ordinary re-park: %v", err)
	}
	if reParked.WaitEpisode == nil || reParked.WaitEpisode.PeerWait {
		t.Fatalf("an ordinary park must clear the peer marker: %+v", reParked.WaitEpisode)
	}
	if reParked.WaitEpisode.Attempts != 2 {
		t.Fatalf("the episode must continue across parks: %+v", reParked.WaitEpisode)
	}
}

// noticedWaitFixture parks a waitable failure and fires its once-per-episode
// notice at the caller's pinned first-failure instant, returning the parked
// snapshot and the episode identity the GitHub delivery guards read.
func noticedWaitFixture(t *testing.T, db *Store, repo string, failedAt time.Time) Task {
	t.Helper()
	ctx := t.Context()
	claimed := waitFixture(t, db, repo, 3)
	parked := parkWait(t, db, claimed, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "transfer reset", Reason: "connection was reset",
		FailedAt: failedAt, NextAttempt: time.Now().UTC().Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if noticed, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), time.Hour); err != nil || len(noticed) != 1 {
		t.Fatalf("notice fixture: %+v (%v)", noticed, err)
	}
	fresh, err := db.Task(ctx, parked.ID)
	if err != nil {
		t.Fatal(err)
	}
	return fresh
}

// The GitHub delivery state rides the episode: unstamped episodes stay
// unselected, the stamp selects until a terminal state lands, and the
// state survives claims and re-parks exactly like the notice stamp.
func TestGitHubWaitNoticeDueSelectsUnsettledEpisodes(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	failedAt := time.Now().UTC().Add(-2 * time.Hour)

	// Before the informational notice fires, nothing selects.
	parked := parkWait(t, db, waitFixture(t, db, "org/gh-notice", 3), ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "transfer reset", Reason: "connection was reset",
		FailedAt: failedAt, NextAttempt: time.Now().UTC().Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 0 {
		t.Fatalf("pre-notice selection: %+v (%v)", due, err)
	}
	if _, err := db.NoticeDueExternalWaits(ctx, time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	}
	due, err := db.GitHubWaitNoticeDue(ctx)
	if err != nil || len(due) != 1 || due[0].ID != parked.ID {
		t.Fatalf("noticed selection: %+v (%v)", due, err)
	}

	// An unknown-outcome attempt stays selected exactly once for
	// reconciliation.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", WaitNoticeGithubAttempted); err != nil || !ok {
		t.Fatalf("claim delivery: %t (%v)", ok, err)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 1 {
		t.Fatalf("attempted selection: %+v (%v)", due, err)
	}
	// A second claim of the same transition is refused by the state guard.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", WaitNoticeGithubAttempted); err != nil || ok {
		t.Fatalf("double claim: %t (%v)", ok, err)
	}

	// The claim is an attempt: the delivery state survives it and the
	// episode stays the same. The due gate is crossed with the production
	// retry-now primitive the scheduler and hitl share.
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	admitted, ok, err := db.Claim(ctx, 1, []string{"org/gh-notice"})
	if err != nil || !ok || admitted.ID != parked.ID {
		t.Fatalf("re-admission: %t (%v)", ok, err)
	}
	if admitted.WaitEpisode == nil || admitted.WaitEpisode.NoticeGithub != WaitNoticeGithubAttempted {
		t.Fatalf("delivery state did not survive the claim: %+v", admitted.WaitEpisode)
	}

	// A re-park keeps the state with the continuing episode.
	reParked := parkWait(t, db, admitted, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "transfer reset", Reason: "connection was reset",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Hour),
		ResumePhase: Running, ResumeAction: reconcile.Resume,
	})
	if reParked.WaitEpisode == nil || reParked.WaitEpisode.NoticeGithub != WaitNoticeGithubAttempted ||
		reParked.WaitEpisode.Attempts != 2 {
		t.Fatalf("delivery state did not survive the re-park: %+v", reParked.WaitEpisode)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 1 {
		t.Fatalf("post-re-park selection: %+v (%v)", due, err)
	}

	// A recorded comment id is terminal: selection drops the task.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubAttempted, "4242"); err != nil || !ok {
		t.Fatalf("settle delivery: %t (%v)", ok, err)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 0 {
		t.Fatalf("settled selection: %+v (%v)", due, err)
	}
	settled, err := db.Task(ctx, parked.ID)
	if err != nil || settled.WaitEpisode == nil || settled.WaitEpisode.WaitNoticeGithubCommentID() != 4242 {
		t.Fatalf("settled episode: %+v (%v)", settled.WaitEpisode, err)
	}

	// A definitive refusal is the other terminal state.
	parked2 := noticedWaitFixture(t, db, "org/gh-notice-refused", failedAt)
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked2.ID, failedAt, "", WaitNoticeGithubAttempted); err != nil || !ok {
		t.Fatalf("claim delivery 2: %t (%v)", ok, err)
	}
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked2.ID, failedAt, WaitNoticeGithubAttempted, WaitNoticeGithubRefused); err != nil || !ok {
		t.Fatalf("refuse delivery: %t (%v)", ok, err)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 0 {
		t.Fatalf("refused selection: %+v (%v)", due, err)
	}

	// Recovery ends the episode and its delivery state together: a re-park
	// after a successful attempt starts a fresh episode with none of the old
	// delivery state, and the selection only reopens when the new episode's
	// own notice fires.
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now after settle: %v", err)
	}
	admitted2, ok, err := db.Claim(ctx, 2, []string{"org/gh-notice"})
	if err != nil || !ok || admitted2.ID != parked.ID {
		t.Fatalf("admission after settle: %t (%v)", ok, err)
	}
	if _, err := db.ClearWaitEpisode(ctx, admitted2); err != nil {
		t.Fatalf("proven progress clears the episode: %v", err)
	}
	cleared, err := db.Task(ctx, parked.ID)
	if err != nil || cleared.WaitEpisode != nil {
		t.Fatalf("cleared episode: %+v (%v)", cleared.WaitEpisode, err)
	}
}

// StampWaitNoticeGithub refuses every move that does not answer the exact
// episode identity and prior state, so a concurrent park, a different
// episode or a second publisher pass can never advance the delivery twice.
func TestStampWaitNoticeGithubIdentityGuards(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	parked := noticedWaitFixture(t, db, "org/gh-guard", failedAt)

	// A different episode instant never stamps.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt.Add(time.Second), "", WaitNoticeGithubAttempted); err != nil || ok {
		t.Fatalf("foreign episode stamped: %t (%v)", ok, err)
	}
	// An unknown task never stamps and is not an error.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, "t-missing", failedAt, "", WaitNoticeGithubAttempted); err != nil || ok {
		t.Fatalf("missing task stamped: %t (%v)", ok, err)
	}
	// Invalid state vocabulary is rejected.
	if _, _, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", "maybe"); err == nil {
		t.Fatal("invalid delivery state accepted")
	}
	if _, _, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", "0"); err == nil {
		t.Fatal("non-positive comment id accepted as delivery state")
	}
	// The valid claim still lands after the refusals above.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", WaitNoticeGithubAttempted); err != nil || !ok {
		t.Fatalf("valid claim: %t (%v)", ok, err)
	}
}

// The replay lifecycle is bounded at the persistence boundary: the claimed
// replay stays selected for its read-back-only reconciliation, parking it
// after a conclusive absence closes the selection, and the transition guard
// refuses to re-arm the parked delivery or replay a settled state.
func TestGitHubWaitNoticeReplayClaimAndParkAreTerminal(t *testing.T) {
	db := openSchedulerFixture(t)
	ctx := t.Context()
	failedAt := time.Now().UTC().Add(-2 * time.Hour)
	parked := noticedWaitFixture(t, db, "org/gh-replay", failedAt)

	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, "", WaitNoticeGithubAttempted); err != nil || !ok {
		t.Fatalf("claim delivery: %t (%v)", ok, err)
	}
	// The claimed replay stays selected: its reconciliation is read-back
	// only, but the state is live.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubAttempted, WaitNoticeGithubReplaying); err != nil || !ok {
		t.Fatalf("claim replay: %t (%v)", ok, err)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 1 {
		t.Fatalf("replaying selection: %+v (%v)", due, err)
	}
	// The replaying state may never go back to the initial claim.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubReplaying, WaitNoticeGithubAttempted); err == nil || ok {
		t.Fatalf("replaying re-armed the initial claim: %t (%v)", ok, err)
	}
	// Conclusive absence parks the unresolved replay; the selection drops
	// the episode and no CAS re-arms the parked delivery.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubReplaying, WaitNoticeGithubParked); err != nil || !ok {
		t.Fatalf("park replay: %t (%v)", ok, err)
	}
	if due, err := db.GitHubWaitNoticeDue(ctx); err != nil || len(due) != 0 {
		t.Fatalf("parked selection: %+v (%v)", due, err)
	}
	for _, to := range []string{WaitNoticeGithubAttempted, WaitNoticeGithubReplaying, WaitNoticeGithubRefused} {
		if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubParked, to); err == nil || ok {
			t.Fatalf("parked delivery re-armed to %q: %t (%v)", to, ok, err)
		}
	}
	// Settling from the parked state is refused by the same guard.
	if _, ok, err := db.StampWaitNoticeGithub(ctx, parked.ID, failedAt, WaitNoticeGithubParked, "99"); err == nil || ok {
		t.Fatalf("parked delivery settled: %t (%v)", ok, err)
	}
}

// The Reviewer model-wait park persists an explicit provider retry instant,
// survives a full store reopen, and bounds retry-now: an early advance is
// refused with the typed conflict, the generic park preserves the
// deadline, and a plain model wait without a hint keeps ordinary
// retry-now. Refs #516.
func TestRetryExternalWaitModelNotBefore(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "state.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	claimed := waitFixture(t, db, "testorg/project", 51)
	reviewing, err := db.UpdateTask(ctx, claimed.ID, claimed.State, func(t *Task) error { t.State = Reviewing; return nil })
	if err != nil {
		t.Fatal(err)
	}
	hint := time.Now().UTC().Add(150 * time.Millisecond)
	parked, err := db.ParkExternalWaitReview(ctx, reviewing, ExternalWaitParkReview{
		ReviewBinding: ReviewBinding{PRNumber: claimed.PRNumber, CandidateSHA: "aaaa", BaseSHA: "bbbb", BaseBranch: "main", IssueDigest: "digest"},
		RunID:         7, Reason: "Temporary model rate limit",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(time.Minute),
		ProviderNotBefore: hint,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if parked.WaitEpisode == nil || !parked.WaitEpisode.ModelNotBefore.Equal(hint) {
		t.Fatalf("provider deadline not persisted: %+v", parked.WaitEpisode)
	}
	if _, err := db.RetryExternalWait(ctx, parked.ID, time.Now().UTC()); !errors.As(err, new(*ReviewRetryNotBeforeError)) {
		t.Fatalf("early retry-now = %v", err)
	}
	current, err := db.Task(ctx, parked.ID)
	if err != nil || !current.WaitDue.Equal(parked.WaitDue) {
		t.Fatalf("refused retry-now moved the due gate: %+v (%v)", current, err)
	}
	// A full reopen sees the same persisted deadline: restart-safe.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	current, err = reopened.Task(ctx, parked.ID)
	if err != nil || current.WaitEpisode == nil || !current.WaitEpisode.ModelNotBefore.Equal(hint) {
		t.Fatalf("reopened deadline: %+v (%v)", current, err)
	}
	// A generic waitable park on the active attempt preserves the deadline.
	if _, err := reopened.RetryExternalWait(ctx, current.ID, hint); err != nil {
		t.Fatal(err)
	}
	// The due gate is the provider instant itself; wait for it to arrive.
	time.Sleep(300 * time.Millisecond)
	active, ok, err := reopened.Claim(ctx, 1, []string{"testorg/project"})
	if err != nil || !ok {
		t.Fatalf("claim at the provider instant: %t (%v)", ok, err)
	}
	generic, err := reopened.ParkExternalWait(ctx, active, ExternalWaitPark{
		Class: WaitClassWaitable, CauseKey: "waitable", Reason: "connection reset",
		FailedAt: time.Now().UTC(), NextAttempt: time.Now().UTC().Add(5 * time.Minute),
		ResumePhase: Reviewing,
	})
	if err != nil {
		t.Fatal(err)
	}
	if generic.WaitEpisode == nil || !generic.WaitEpisode.ModelNotBefore.Equal(hint) {
		t.Fatalf("generic park lost the provider deadline: %+v", generic.WaitEpisode)
	}
	// The provider instant has passed, so retry-now works again: the guard
	// binds only while the deadline is in the future.
	if _, err := reopened.RetryExternalWait(ctx, generic.ID, time.Now().UTC()); err != nil {
		t.Fatalf("retry-now after the provider instant = %v", err)
	}
	// Hintless model waits keep ordinary retry-now (exercised end to end in
	// the runner's TestReviewerExplicitHintGuardsRetryNow).
}
