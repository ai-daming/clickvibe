package hitl

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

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
