package mergequeue

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

// parkQueueTaskOnWait parks an active merge task on a durable external wait
// for its exact reviewed head: the persisted shape a lane failure leaves
// behind until the scheduler claims the task and clears the overlay.
func parkQueueTaskOnWait(t *testing.T, q *Queue, taskID string) store.Task {
	t.Helper()
	return parkQueueTask(t, q, taskID, false)
}

// parkQueueTaskOnPeerWait parks a task on the lane blockage of another
// member's external wait: the runtime wiring of a PeerBlockedReplay
// deferral, recorded so the exact publishing batch retains the member's
// authorization while every other gate still sees a parked wait.
func parkQueueTaskOnPeerWait(t *testing.T, q *Queue, taskID string) store.Task {
	t.Helper()
	return parkQueueTask(t, q, taskID, true)
}

func parkQueueTask(t *testing.T, q *Queue, taskID string, peer bool) store.Task {
	t.Helper()
	expected, err := q.store.Task(t.Context(), taskID)
	if err != nil {
		t.Fatalf("load %s: %v", taskID, err)
	}
	cause, reason := "merge fetch connection refused", "merge queue fetch failed: connection refused"
	if peer {
		cause = "merge queue publish waits for the parked external wait to be claimed"
		reason = cause
	}
	parked, err := q.store.ParkExternalWait(t.Context(), expected, store.ExternalWaitPark{
		Class: store.WaitClassWaitable, CauseKey: cause,
		Reason: reason, FailedAt: time.Now().UTC(),
		NextAttempt: time.Now().UTC().Add(time.Minute), ResumePhase: store.Merging,
		PeerWait: peer,
	})
	if err != nil {
		t.Fatalf("park %s: %v", taskID, err)
	}
	if parked.State != store.Queued || parked.ResumeState != store.Merging || parked.ExternalWait == nil {
		t.Fatalf("parked shape: %+v", parked)
	}
	if parked.WaitEpisode == nil || parked.WaitEpisode.PeerWait != peer {
		t.Fatalf("peer marker mismatch: %+v", parked.WaitEpisode)
	}
	return parked
}

// A peer submitter's batch must not claim a parked external-wait entry: the
// eligible candidate lands alone, the parked row keeps its identity, and the
// parked submitter stops cleanly instead of authorizing a write.
func TestSubmitSkipsWaitingEntryAndAdvancesEligibleWork(t *testing.T) {
	q, git, _ := testQueue(t)
	waitReq, _ := seedParkedQueueTask(t, q, 0)
	waitEntry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: waitReq.Lane, TaskID: waitReq.TaskID, Ref: waitReq.Ref, Head: waitReq.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkQueueTaskOnWait(t, q, waitReq.TaskID)

	peerReq, _ := seedParkedQueueTask(t, q, 1)
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: peerReq.Lane, TaskID: peerReq.TaskID, Ref: peerReq.Ref, Head: peerReq.Head, Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	peerOnly := hexHead(git.tip + peerReq.Head)

	result, err := q.Submit(t.Context(), peerReq)
	if err != nil || result.Candidate != peerOnly {
		t.Fatalf("the eligible peer must land alone on %s: %+v, %v", peerOnly, result, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("only the peer may publish: %d", git.publishCalls)
	}

	// the parked row held its identity untouched and the task still waits
	held, err := q.store.MergeQueueEntry(t.Context(), waitReq.Lane, waitReq.TaskID)
	if err != nil || held.State != store.MergeQueued || held.Seq != waitEntry.Seq ||
		held.Head != waitReq.Head || held.Reason != "" || !held.Managed {
		t.Fatalf("parked row must keep its identity untouched: %+v vs %+v, %v", held, waitEntry, err)
	}
	waiting, err := q.store.Task(t.Context(), waitReq.TaskID)
	if err != nil || waiting.ExternalWait == nil || waiting.State != store.Queued || waiting.ResumeState != store.Merging {
		t.Fatalf("parked task must still wait: %+v, %v", waiting, err)
	}

	// the parked submitter stops cleanly on its own entry
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := q.Submit(ctx, waitReq); !errors.Is(err, ErrPublishWaiting) {
		t.Fatalf("parked submitter must stop with the wait requirement: %v", err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("the parked submitter must not publish: %d", git.publishCalls)
	}
}

// A submitter whose own entry is parked on a durable external wait returns a
// typed, waitable, single-line failure instead of spinning or publishing.
func TestSubmitStopsCleanlyOnOwnWaitingEntry(t *testing.T) {
	q, git, _ := testQueue(t)
	req, task := seedParkedQueueTask(t, q, 0)
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	}); err != nil {
		t.Fatal(err)
	}
	parkQueueTaskOnWait(t, q, task.ID)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := q.Submit(ctx, req)
	if !errors.Is(err, ErrPublishWaiting) {
		t.Fatalf("parked submitter must stop with ErrPublishWaiting: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("waiting failure class = (%s, %v), want waitable", class, ok)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("waiting diagnostic must stay single-line, got %q", err.Error())
	}
	if git.publishCalls != 0 || git.tip != hexHead("base") {
		t.Fatalf("a parked entry must not authorize a write: calls=%d tip=%s", git.publishCalls, git.tip)
	}
	held, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || held.State != store.MergeQueued || held.Reason != "" || !held.Managed {
		t.Fatalf("parked entry must stay queued untouched: %+v, %v", held, err)
	}
}

// A recorded publish intent whose batch entry parks on an external wait
// defers the replay as a typed waitable failure while the intent stays
// pending; after the scheduler claims the task from the wait, the same
// recorded intent continues on its original sequence and lands exactly once.
func TestReplayWaitsForParkedBatchUntilReclaim(t *testing.T) {
	q, git, _ := testQueue(t)
	req, _ := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// record the durable intent exactly like a crash between claim and push
	base, head := git.tip, hexHead(git.tip+req.Head)
	if err := q.store.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
		t.Fatal(err)
	}
	parkQueueTaskOnWait(t, q, req.TaskID)

	// a peer's submitter finds the parked batch: the replay defers without
	// writing, the lane stays protected, and no runtime lock is held across
	// the wait — the failure carries the shared waitable class instead of a
	// reconcile pause
	peer := testRequest(1)
	peer.Managed = false
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: peer.Lane, TaskID: peer.TaskID, Ref: peer.Ref, Head: peer.Head,
	}); err != nil {
		t.Fatal(err)
	}
	_, err = q.Submit(t.Context(), peer)
	if !errors.Is(err, ErrPublishWaiting) {
		t.Fatalf("parked batch must defer the replay: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("replay waiting class = (%s, %v), want waitable", class, ok)
	}
	if git.publishCalls != 0 || git.tip != base {
		t.Fatalf("a parked batch must protect the lane without a write: calls=%d tip=%s", git.publishCalls, git.tip)
	}
	pending, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || pending.State != store.MergePublishing || pending.Candidate != head || pending.Seq != entry.Seq {
		t.Fatalf("the recorded intent must stay pending untouched: %+v vs %+v, %v", pending, entry, err)
	}

	// retry-now makes the wait due and the scheduler claim consumes the
	// overlay and the due stamp; the replay then continues on the original
	// entry with the journaled candidate
	if _, err := q.store.RetryExternalWait(t.Context(), req.TaskID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	claimed, ok, err := q.store.Claim(t.Context(), 4, []string{"local/project"})
	if err != nil || !ok || claimed.ID != req.TaskID {
		t.Fatalf("due wait claim: %+v %t (%v)", claimed, ok, err)
	}
	if claimed.State != store.Merging || claimed.ExternalWait != nil {
		t.Fatalf("claimed task must be active without the overlay: %+v", claimed)
	}
	result, err := q.Submit(t.Context(), req)
	if err != nil || result.Candidate != git.tip {
		t.Fatalf("reclaimed replay must land: %+v, %v", result, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("the journaled candidate must land exactly once: %d", git.publishCalls)
	}
	merged, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || merged.State != store.MergeMerged || merged.Seq != entry.Seq || merged.Candidate != head {
		t.Fatalf("settled entry must keep its identity and proof: %+v vs %+v, %v", merged, entry, err)
	}
}

// A parked batch whose recorded candidate is provably absent returns to the
// queue with its retained identity, and an unrelated peer then uses the lane
// without the parked change.
func TestProvenAbsentWaitingBatchReturnsToQueueKeepsIdentity(t *testing.T) {
	q, git, _ := testQueue(t)
	req, _ := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	base, head := git.tip, hexHead(git.tip+req.Head)
	if err := q.store.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
		t.Fatal(err)
	}
	parkQueueTaskOnWait(t, q, req.TaskID)
	// an unrelated remote push moved the target: the recorded candidate is
	// provably absent, so the batch returns to the queue without a write
	git.tip = hexHead("unrelated")

	peer := testRequest(1)
	peer.Managed = false
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: peer.Lane, TaskID: peer.TaskID, Ref: peer.Ref, Head: peer.Head,
	}); err != nil {
		t.Fatal(err)
	}
	peerOnly := hexHead(git.tip + peer.Head)
	result, err := q.Submit(t.Context(), peer)
	if err != nil || result.Candidate != peerOnly {
		t.Fatalf("the unrelated peer must land alone on %s: %+v, %v", peerOnly, result, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("only the peer may publish: %d", git.publishCalls)
	}

	returned, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || returned.State != store.MergeQueued || returned.Seq != entry.Seq ||
		returned.Base != "" || returned.Candidate != "" || returned.Reason != "" || !returned.Managed {
		t.Fatalf("proven-absent return must keep the retained identity: %+v vs %+v, %v", returned, entry, err)
	}
	waiting, err := q.store.Task(t.Context(), req.TaskID)
	if err != nil || waiting.ExternalWait == nil || waiting.ReviewedSHA != req.Head {
		t.Fatalf("the parked task must still wait on its exact head: %+v, %v", waiting, err)
	}
}

// A publish whose acknowledgement and first readback were lost, parked on an
// external wait before reconciliation, settles from the read-only readback
// exactly once: the landed candidate is never republished and a parked task
// never rolls back a push that was already admitted.
func TestWaitingLateLandingConfirmsOnceWithoutRepublish(t *testing.T) {
	q, git, _ := testQueue(t)
	req, _ := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// the push lands but its acknowledgement and first readback are lost
	git.lostResponse, git.lostReadback = true, true
	landed := hexHead(hexHead("base") + req.Head)
	if _, err := q.Submit(t.Context(), req); !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("expected uncertain publish: %v", err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("the push must have landed once: %d", git.publishCalls)
	}
	parkQueueTaskOnWait(t, q, req.TaskID)

	// a peer's submitter reconciles the journaled intent: the read-only
	// confirmation settles the landed candidate without a second write
	peer := testRequest(1)
	peer.Managed = false
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: peer.Lane, TaskID: peer.TaskID, Ref: peer.Ref, Head: peer.Head,
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := q.Submit(t.Context(), peer); err != nil || result.Candidate != git.tip {
		t.Fatalf("the peer must advance past the settled batch: %+v, %v", result, err)
	}
	if git.publishCalls != 2 {
		t.Fatalf("the landed candidate must confirm without republish: %d", git.publishCalls)
	}
	merged, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || merged.State != store.MergeMerged || merged.Seq != entry.Seq || merged.Candidate != landed {
		t.Fatalf("the parked task's push must settle with its original proof: %+v want candidate %s, %v", merged, landed, err)
	}
}

// Cancelling a parked task ends its hold: pruning repairs the entry as a
// revocation, the lane advances for others, and the cancelled submitter
// refuses with the authorization error.
func TestCancelledWaitingTaskRefusesDelivery(t *testing.T) {
	q, git, _ := testQueue(t)
	req, _ := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	parkQueueTaskOnWait(t, q, req.TaskID)
	if _, err := q.store.UpdateTask(t.Context(), req.TaskID, store.Queued, func(task *store.Task) error {
		task.State = store.Cancelled
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	peer := testRequest(1)
	peer.Managed = false
	if _, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: peer.Lane, TaskID: peer.TaskID, Ref: peer.Ref, Head: peer.Head,
	}); err != nil {
		t.Fatal(err)
	}
	if result, err := q.Submit(t.Context(), peer); err != nil || result.Candidate != git.tip {
		t.Fatalf("the lane must advance past the cancelled entry: %+v, %v", result, err)
	}
	repair, err := q.store.MergeQueueEntry(t.Context(), req.Lane, req.TaskID)
	if err != nil || repair.State != store.MergeRepair || !repair.AuthorizationRevoked() || repair.Seq != entry.Seq {
		t.Fatalf("the cancelled entry must prune to a revocation: %+v vs %+v, %v", repair, entry, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := q.Submit(ctx, req); !errors.Is(err, ErrAuthorizationRevoked) {
		t.Fatalf("the cancelled submitter must refuse: %v", err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("only the peer may publish: %d", git.publishCalls)
	}
}

// A replay whose managed review hook fails must keep the hook failure's
// chain: the typed external class stays readable through the wrapped
// unknown-publish error, so the caller's wait policy still classifies it.
func TestReplayHookFailurePreservesTypedEvidence(t *testing.T) {
	q, git, _ := testQueue(t)
	req, _ := seedParkedQueueTask(t, q, 0)
	entry, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: req.Lane, TaskID: req.TaskID, Ref: req.Ref, Head: req.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	base, head := git.tip, hexHead(git.tip+req.Head)
	if err := q.store.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entry},
		store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
		t.Fatal(err)
	}
	hookErr := gitexec.WithFailureClass(errors.New("review probe failed: connection reset"), gitexec.FailureWaitable)
	q.BeforeManagedPublish = func(context.Context, store.MergeQueueEntry) error { return hookErr }

	_, err = q.Submit(t.Context(), req)
	if !errors.Is(err, ErrPublishUnknown) {
		t.Fatalf("hook failure must surface as an unknown publish: %v", err)
	}
	if !errors.Is(err, hookErr) {
		t.Fatalf("hook failure chain dropped: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("typed evidence lost on the unsettled replay path: class=(%s, %v)", class, ok)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("diagnostic must stay single-line, got %q", err.Error())
	}
	if git.publishCalls != 0 {
		t.Fatalf("nothing may be written on an unsettled replay: %d", git.publishCalls)
	}
}

// The liveness regression for the exact recorded batch: one member waits
// after its own remote error, the peer's engine parks itself on the typed
// peer-blocked deferral, and a single real reclaim of the external waiter
// converges — the replay runs over the peer overlay, lands the journaled
// candidate once, and the peer's next submit observes the settled result
// without a second write.
func TestReplayConvergesOverPeerWaitAfterOneReclaim(t *testing.T) {
	q, git, _ := testQueue(t)
	reqA, _ := seedParkedQueueTask(t, q, 0)
	entryA, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: reqA.Lane, TaskID: reqA.TaskID, Ref: reqA.Ref, Head: reqA.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	reqB, _ := seedParkedQueueTask(t, q, 1)
	entryB, err := q.store.EnqueueMerge(t.Context(), store.MergeQueueEntry{
		Lane: reqB.Lane, TaskID: reqB.TaskID, Ref: reqB.Ref, Head: reqB.Head, Managed: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	// one journaled candidate for both members, chained like Prepare builds it
	base, head := git.tip, hexHead(hexHead(git.tip+reqA.Head)+reqB.Head)
	if err := q.store.SetMergeQueueState(t.Context(), []store.MergeQueueEntry{entryA, entryB},
		store.MergeQueued, store.MergePublishing, base, head, ""); err != nil {
		t.Fatal(err)
	}
	// A parks after its own remote error; B's engine parks itself on the
	// typed peer-blocked deferral before any replay runs.
	parkQueueTaskOnWait(t, q, reqA.TaskID)
	_, err = q.Submit(t.Context(), reqB)
	if !errors.Is(err, ErrPublishWaiting) {
		t.Fatalf("B expected the peer-blocked deferral: %v", err)
	}
	if class, ok := gitexec.FailureClassOf(err); !ok || class != gitexec.FailureWaitable {
		t.Fatalf("peer-blocked deferral class = (%s, %v), want waitable", class, ok)
	}
	var peerSignal interface{ MergeQueuePeerWait() bool }
	if !errors.As(err, &peerSignal) || !peerSignal.MergeQueuePeerWait() {
		t.Fatalf("deferral must be readable as a peer-blocked replay: %v", err)
	}
	if strings.Contains(err.Error(), "\n") {
		t.Fatalf("deferral diagnostic must stay single-line, got %q", err.Error())
	}
	parkQueueTaskOnPeerWait(t, q, reqB.TaskID)
	if git.publishCalls != 0 || git.tip != base {
		t.Fatalf("the parked batch must protect the lane without a write: calls=%d tip=%s", git.publishCalls, git.tip)
	}

	// the one real reclaim: the scheduler claims the external waiter; the
	// replay then runs over the peer's still-parked overlay
	if _, err := q.store.RetryExternalWait(t.Context(), reqA.TaskID, time.Now().UTC()); err != nil {
		t.Fatalf("retry now: %v", err)
	}
	claimed, ok, err := q.store.Claim(t.Context(), 4, []string{"local/project"})
	if err != nil || !ok || claimed.ID != reqA.TaskID || claimed.ExternalWait != nil {
		t.Fatalf("due wait claim: %+v %t (%v)", claimed, ok, err)
	}
	result, err := q.Submit(t.Context(), reqA)
	if err != nil || result.Candidate != git.tip {
		t.Fatalf("the replay must converge over the peer overlay: %+v, %v", result, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("the journaled candidate must land exactly once: %d", git.publishCalls)
	}
	for _, entry := range []struct {
		req  Request
		want store.MergeQueueEntry
	}{
		{reqA, entryA}, {reqB, entryB},
	} {
		merged, err := q.store.MergeQueueEntry(t.Context(), entry.req.Lane, entry.req.TaskID)
		if err != nil || merged.State != store.MergeMerged || merged.Candidate != head || merged.Seq != entry.want.Seq {
			t.Fatalf("batch member %s must settle with its identity and proof: %+v vs %+v, %v", entry.req.TaskID, merged, entry.want, err)
		}
	}

	// the peer is still parked on its own backoff; its next submit observes
	// the settled result without any second write
	stillWaiting, err := q.store.Task(t.Context(), reqB.TaskID)
	if err != nil || stillWaiting.ExternalWait == nil || stillWaiting.WaitEpisode == nil || !stillWaiting.WaitEpisode.PeerWait {
		t.Fatalf("the peer must still wait with its marker: %+v, %v", stillWaiting, err)
	}
	if _, err := q.store.RetryExternalWait(t.Context(), reqB.TaskID, time.Now().UTC()); err != nil {
		t.Fatalf("peer retry now: %v", err)
	}
	claimed, ok, err = q.store.Claim(t.Context(), 4, []string{"local/project"})
	if err != nil || !ok || claimed.ID != reqB.TaskID {
		t.Fatalf("peer claim: %+v %t (%v)", claimed, ok, err)
	}
	if result, err := q.Submit(t.Context(), reqB); err != nil || result.Candidate != git.tip {
		t.Fatalf("the peer must observe the settled landing: %+v, %v", result, err)
	}
	if git.publishCalls != 1 {
		t.Fatalf("convergence must not republish: %d", git.publishCalls)
	}
}

func TestHostedCIBlocksOnlyAffectedBatchEntry(t *testing.T) {
	for _, replay := range []bool{false, true} {
		name := "fresh"
		if replay {
			name = "proven absent"
		}
		t.Run(name, func(t *testing.T) {
			q, git, _ := testQueue(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			blocked, _ := seedParkedQueueTask(t, q, 0)
			entry, err := q.store.EnqueueMerge(ctx, store.MergeQueueEntry{Lane: blocked.Lane, TaskID: blocked.TaskID, Ref: blocked.Ref, Head: blocked.Head, Managed: true})
			if err != nil {
				t.Fatal(err)
			}
			if replay {
				if err := q.store.SetMergeQueueState(ctx, []store.MergeQueueEntry{entry}, store.MergeQueued, store.MergePublishing, git.tip, hexHead(git.tip+blocked.Head), ""); err != nil {
					t.Fatal(err)
				}
			}
			q.BeforeManagedPublish = func(_ context.Context, e store.MergeQueueEntry) error {
				if e.TaskID == blocked.TaskID {
					return ErrHostedChecksNotGreen
				}
				return nil
			}
			peer := testRequest(1)
			want := hexHead(git.tip + peer.Head)
			result, err := q.Submit(ctx, peer)
			if err != nil || result.Candidate != want || git.publishCalls != 1 {
				t.Fatalf("peer delivery: %+v writes=%d err=%v", result, git.publishCalls, err)
			}
			task, err := q.store.Task(ctx, blocked.TaskID)
			if err != nil || task.State != store.Queued || task.ResumeState != store.Reviewing || task.ReviewedSHA != blocked.Head || task.CIRepairRounds != 0 {
				t.Fatalf("lost CI handoff: %+v err=%v", task, err)
			}
			retired, err := q.store.MergeQueueEntry(ctx, blocked.Lane, blocked.TaskID)
			if err != nil || !retired.AuthorizationRevoked() || retired.Candidate != "" {
				t.Fatalf("stale admission: %+v err=%v", retired, err)
			}
		})
	}
}
