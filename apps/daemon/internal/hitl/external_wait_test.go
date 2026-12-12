package hitl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// parkTaskFixture seeds the task shape ExternalWaitPark reads: an active
// reviewing task with a PR, a pending update effect and whatever wait episode
// the caller pins.
const candidateHEAD = "0123456789abcdef0123456789abcdef01234567"

func parkTaskFixture(pendingEffect, reconcileAction string, episode *store.WaitEpisode) store.Task {
	return store.Task{
		ID: "t-park", Repo: "testorg/project", IssueNumber: 7, PRNumber: 21,
		State: store.Reviewing, PendingEffect: pendingEffect, ReconcileAction: reconcileAction,
		WaitEpisode: episode,
	}
}

// waitableCause returns a cause carrying fresh waitable evidence the way the
// Git adapter produces it: typed stderr classification rides the failure.
func waitableCause(detail string) error {
	return gitexec.WithFailureClass(errors.New(detail), gitexec.FailureWaitable)
}

// mergingTaskFixture seeds the active merging shape the queue submitter
// drives, with or without the journaled merge effect the replay gate records.
func mergingTaskFixture(pendingEffect string) store.Task {
	return store.Task{
		ID: "t-peer", Repo: "testorg/project", IssueNumber: 7, PRNumber: 21,
		State: store.Merging, ReviewedSHA: candidateHEAD, PendingEffect: pendingEffect,
	}
}

// typedPeerDeferral mirrors the queue's PeerBlockedReplay contract at the
// exact interface the policy reads: a deferral whose chain carries
// MergeQueuePeerWait. The real production type is asserted against this
// same interface by the queue's own replay tests, and the chain here wraps
// the real ErrPublishWaiting sentinel so the waitable class rides exactly
// like production.
type typedPeerDeferral struct{ cause error }

func (e *typedPeerDeferral) Error() string            { return e.cause.Error() }
func (e *typedPeerDeferral) Unwrap() error            { return e.cause }
func (e *typedPeerDeferral) MergeQueuePeerWait() bool { return true }

// peerBlockedCause builds the deferral exactly as the queue's exact-journal
// replay gate emits it: the typed peer marker wrapping the ErrPublishWaiting
// sentinel, whose waitable class must stay readable through the chain.
func peerBlockedCause(blocker, head string) error {
	return &typedPeerDeferral{fmt.Errorf(
		"%w: task %s parks on an external wait for %s; the recorded publish stays pending until the task is claimed again",
		mergequeue.ErrPublishWaiting, blocker, head)}
}

// TestExternalWaitParkPeerWaitRequiresTheTypedSignalOnTheMergePhase pins the
// shared peer-wait policy both gates (the runner's Engine.fail and the
// scheduler's reclaim) drive: only the queue's typed peer-blocked replay
// deferral, read by errors.As through MergeQueuePeerWait, records the
// marker — and only when the admission restores the merging phase, the only
// phase whose recorded publish intent the marker could ever authorize. A
// plain ErrPublishWaiting, the submitter's own waitable transport cause, and
// a typed deferral observed off the merge phase all park as ordinary waits
// that block the recorded batch, and no park ever carries an
// explicit-consent action.
func TestExternalWaitParkPeerWaitRequiresTheTypedSignalOnTheMergePhase(t *testing.T) {
	now := time.Now().UTC()
	reason := "merge queue publish waits for the parked external wait to be claimed: task t-blocker"

	t.Run("wrapped peer deferral parks as a peer wait on the merging phase", func(t *testing.T) {
		for name, task := range map[string]store.Task{
			"journaled merge effect":  mergingTaskFixture("merge:" + candidateHEAD),
			"merging without journal": mergingTaskFixture(""),
		} {
			park, ok := ExternalWaitPark(task, peerBlockedCause("t-blocker", candidateHEAD),
				reason, FailureScope{Repo: task.Repo}, nil, now)
			if !ok {
				t.Fatalf("%s: the typed deferral keeps the waitable class and must park", name)
			}
			if !park.PeerWait {
				t.Fatalf("%s: the typed deferral on the merging phase must record the peer-wait marker: %+v", name, park)
			}
			if park.Class != store.WaitClassWaitable {
				t.Fatalf("%s: class = %s, want waitable", name, park.Class)
			}
			if park.ResumePhase != store.Merging {
				t.Fatalf("%s: resume phase = %s, want merging", name, park.ResumePhase)
			}
		}
	})

	t.Run("a plain ErrPublishWaiting never widens into the marker", func(t *testing.T) {
		task := mergingTaskFixture("merge:" + candidateHEAD)
		cause := fmt.Errorf("%w: task t-blocker parks on an external wait for %s",
			mergequeue.ErrPublishWaiting, candidateHEAD)
		park, ok := ExternalWaitPark(task, cause, cause.Error(), FailureScope{Repo: task.Repo}, nil, now)
		if !ok {
			t.Fatal("the sentinel carries the waitable class and must park")
		}
		if park.PeerWait {
			t.Fatalf("a plain ErrPublishWaiting is not a typed peer deferral: %+v", park)
		}
	})

	t.Run("the submitter's own waitable cause never records the marker", func(t *testing.T) {
		task := mergingTaskFixture("merge:" + candidateHEAD)
		park, ok := ExternalWaitPark(task, waitableCause("merge push: connection reset by peer"),
			"merge push: connection reset by peer", FailureScope{Repo: task.Repo}, nil, now)
		if !ok {
			t.Fatal("the submitter's own waitable failure must park")
		}
		if park.PeerWait {
			t.Fatalf("a new external failure of this task must stay an ordinary wait: %+v", park)
		}
		if park.CauseKey != waitableCauseKey {
			t.Fatalf("cause key = %q, want %q", park.CauseKey, waitableCauseKey)
		}
	})

	t.Run("a typed deferral off the merge phase parks as an ordinary wait", func(t *testing.T) {
		// State/phase mismatch: a caller observed the queue's typed deferral
		// for a task whose admission restores another phase — here the
		// running phase of a pending update effect. The marker is withheld,
		// so the recorded batch keeps seeing the member as blocking until it
		// is claimed; the park itself and its waitable class are unchanged,
		// and no gate is widened.
		task := parkTaskFixture("update_pr_body:"+candidateHEAD, "resume", nil)
		park, ok := ExternalWaitPark(task, peerBlockedCause("t-blocker", candidateHEAD),
			reason, FailureScope{Repo: task.Repo}, nil, now)
		if !ok {
			t.Fatal("the deferral carries the waitable class and must park")
		}
		if park.PeerWait || park.ResumePhase != store.Running {
			t.Fatalf("off-phase typed deferral must park ordinarily: %+v", park)
		}
	})

	t.Run("a peer-wait park never carries an explicit-consent action", func(t *testing.T) {
		// A persisted explicit-consent marker is replaced on park: the
		// derived action is only ever the ordinary resume, so a recorded
		// merge stays inspectable by the automatic admission and never
		// replayed by the marker itself.
		task := mergingTaskFixture("merge:" + candidateHEAD)
		task.ReconcileAction = reconcile.ResumeConfirm + ":merge:" + candidateHEAD
		park, ok := ExternalWaitPark(task, peerBlockedCause("t-blocker", candidateHEAD),
			reason, FailureScope{Repo: task.Repo}, nil, now)
		if !ok || !park.PeerWait {
			t.Fatalf("peer park: ok=%v marker=%v", ok, park.PeerWait)
		}
		if park.ResumeAction != reconcile.Resume {
			t.Fatalf("resume action = %q, want only the ordinary resume", park.ResumeAction)
		}
	})
}

func needsHumanCause(detail string) error {
	return gitexec.WithFailureClass(errors.New(detail), gitexec.FailureNeedsHuman)
}

func TestExternalWaitParkParksClassedFailures(t *testing.T) {
	now := time.Now().UTC().Round(time.Second)
	schedule := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute}
	attempt := 0
	backoff := func(n int) time.Duration {
		attempt = n
		return schedule[n-1]
	}

	t.Run("waitable failure parks waitable and continues the episode", func(t *testing.T) {
		task := parkTaskFixture("update_pr_body:"+candidateHEAD, "resume",
			&store.WaitEpisode{Class: store.WaitClassWaitable, CauseKey: waitableCauseKey,
				Attempts: 2, FirstFailedAt: now.Add(-2 * time.Hour)})
		park, ok := ExternalWaitPark(task, waitableCause("push: connection reset by peer"),
			"push: connection reset by peer", FailureScope{Repo: task.Repo}, backoff, now)
		if !ok {
			t.Fatal("waitable failure must park")
		}
		if park.Class != store.WaitClassWaitable || park.CauseKey != waitableCauseKey {
			t.Fatalf("class/key = %s/%s", park.Class, park.CauseKey)
		}
		if park.Reason != "push: connection reset by peer" {
			t.Fatalf("reason = %q", park.Reason)
		}
		if !park.FailedAt.Equal(now) || park.NextAttempt.Sub(now) != 15*time.Minute {
			t.Fatalf("attempt clock: failed=%s next=%s, want the third interval on the third attempt", park.FailedAt, park.NextAttempt)
		}
		if attempt != 3 {
			t.Fatalf("backoff attempt = %d, want 3", attempt)
		}
		// The interrupted phase is exactly the ordinary resume derivation; the
		// pending update effect recovers in the running phase.
		if park.ResumePhase != EffectPhase(reconcile.UpdatePRBody) {
			t.Fatalf("resume phase = %s, want the pending effect's phase", park.ResumePhase)
		}
		if park.ResumeAction != reconcile.Resume {
			t.Fatalf("resume action = %q, want the ordinary resume", park.ResumeAction)
		}
	})

	t.Run("needs-human failure parks needs_human and normalizes the repair target", func(t *testing.T) {
		task := parkTaskFixture("", "", nil)
		park, ok := ExternalWaitPark(task, needsHumanCause("remote: HTTP 401: authentication required"),
			"remote: HTTP 401: authentication required", FailureScope{Repo: task.Repo}, backoff, now)
		if !ok {
			t.Fatal("needs-human failure must park")
		}
		if park.Class != store.WaitClassNeedsHuman || park.CauseKey != "credential" {
			t.Fatalf("class/key = %s/%s, want needs_human/credential", park.Class, park.CauseKey)
		}
		if park.NextAttempt.Sub(now) != time.Minute {
			t.Fatalf("first attempt wait = %s, want the first interval", park.NextAttempt.Sub(now))
		}
		// No pending effect and no pinned resume state: the reviewing task
		// resumes its own active phase.
		if park.ResumePhase != store.Reviewing {
			t.Fatalf("resume phase = %s, want reviewing", park.ResumePhase)
		}
	})

	t.Run("a distinct repo credential configuration owns the repair target", func(t *testing.T) {
		task := parkTaskFixture("", "", nil)
		park, ok := ExternalWaitPark(task, needsHumanCause("remote: HTTP 401: authentication required"),
			"remote: HTTP 401: authentication required", FailureScope{Repo: task.Repo, DistinctCredentials: true}, backoff, now)
		if !ok || park.CauseKey != "credential:"+task.Repo {
			t.Fatalf("distinct credentials key = %q ok=%v, want the repo-scoped credential", park.CauseKey, ok)
		}
	})

	t.Run("every repair category normalizes to its own group", func(t *testing.T) {
		task := parkTaskFixture("", "", nil)
		cases := []struct {
			detail string
			scope  FailureScope
			want   string
		}{
			{"connect tunnel failed, response 407", FailureScope{Repo: "a/b"}, "proxy-auth"},
			{"user was rejected by the socks5 server (1.2.3.4 1080).", FailureScope{Repo: "a/b"}, "proxy-auth"},
			{"ssl certificate problem: unable to get local issuer certificate", FailureScope{Repo: "a/b"}, "certificate"},
			{"gh: x509: certificate signed by unknown authority", FailureScope{}, "certificate"},
			{"remote: permission denied to owner/repo", FailureScope{Repo: "a/b"}, "permission:a/b"},
			{"gh: HTTP 403: resource not accessible by personal access token (authorization)", FailureScope{Repo: "a/b"}, "permission:a/b"},
			{"fatal: could not read Username for URL: terminal prompts disabled", FailureScope{Repo: "a/b", DistinctCredentials: true}, "credential:a/b"},
			{"some unrecognized needs-human wording", FailureScope{Repo: "a/b"}, "needs-human:a/b"},
			{"some unrecognized needs-human wording", FailureScope{}, "needs-human"},
		}
		for i, tc := range cases {
			park, ok := ExternalWaitPark(task, needsHumanCause(tc.detail), tc.detail, tc.scope, backoff, now)
			if !ok {
				t.Fatalf("case %d: %q must park", i, tc.detail)
			}
			if park.CauseKey != tc.want {
				t.Fatalf("case %d: cause key = %q, want %q", i, park.CauseKey, tc.want)
			}
		}
	})
}

func TestExternalWaitParkLeavesOtherFailuresAlone(t *testing.T) {
	now := time.Now().UTC()
	task := parkTaskFixture("", "", nil)
	for name, cause := range map[string]error{
		"deterministic class":    gitexec.WithFailureClass(errors.New("couldn't find remote ref"), gitexec.FailureDeterministic),
		"unclassified failure":   errors.New("something else went wrong"),
		"plain cancellation":     context.Canceled,
		"human-rejected request": fmt.Errorf("gh: HTTP 422: approval rejected"),
	} {
		if park, ok := ExternalWaitPark(task, cause, "fixture cause line", FailureScope{Repo: task.Repo}, nil, now); ok {
			t.Fatalf("%s parked: %+v", name, park)
		}
	}
}

// TestExternalWaitParkDefaultsToTheSharedSchedule pins the nil-backoff
// fallback: the built-in 1m/5m/15m/30m schedule serves a gate without
// hot-baseline wiring.
func TestExternalWaitParkDefaultsToTheSharedSchedule(t *testing.T) {
	now := time.Now().UTC()
	task := parkTaskFixture("", "", nil)
	park, ok := ExternalWaitPark(task, waitableCause("fetch: connection timed out"),
		"fetch: connection timed out", FailureScope{}, nil, now)
	if !ok {
		t.Fatal("waitable failure must park")
	}
	if park.NextAttempt.Sub(now) != time.Minute {
		t.Fatalf("first default wait = %s, want 1m", park.NextAttempt.Sub(now))
	}
	task.WaitEpisode = &store.WaitEpisode{Attempts: 4, FirstFailedAt: now.Add(-time.Hour)}
	park, ok = ExternalWaitPark(task, waitableCause("fetch: connection timed out"),
		"fetch: connection timed out", FailureScope{}, nil, now)
	if !ok || park.NextAttempt.Sub(now) != 30*time.Minute {
		t.Fatalf("capped default wait = %s ok=%v, want the 30m cap", park.NextAttempt.Sub(now), ok)
	}
}
