package hitl

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// FailureScope names the configuration a needs-human repair has to touch, so
// genuinely different repair targets land in different durable cause groups.
// Repo is the task's configured repository ("owner/name"); DistinctCredentials
// reports that the repo carries its own credential configuration
// (gh_config_dir), which makes that repo — not the shared host credential —
// the responsible configuration for an authentication failure.
type FailureScope struct {
	Repo                string
	DistinctCredentials bool
}

// waitableCauseKey is the stable cause key of every waitable failure: the
// network episode has no repair target, so whatever the concrete flavor
// (reset, timeout, 5xx) the episode and its notice clock continue.
const waitableCauseKey = "waitable"

// The repair-category evidence below is matched against the same redacted,
// folded cause text the pause prompt persists. The categories only pick the
// group identity, never widen a classification: the class itself always comes
// from gitexec.FailureClassOf.
var (
	waitProxyAuthRe  = regexp.MustCompile(`(?i)(response 407|http code 407|socks5 server|proxy authentication)`)
	waitCertRe       = regexp.MustCompile(`(?i)(ssl certificate|x509|certificate verify|certificate problem|certificate verification failed|tls: failed to verify)`)
	waitPermissionRe = regexp.MustCompile(`(?i)(permission denied|authorization|\bhttp 403\b|returned error: 403)`)
	waitAuthRe       = regexp.MustCompile(`(?i)(authentication|could not read username|\bhttp 401\b|returned error: 401)`)
)

// waitCauseKey normalizes the actionable cause: the repair category plus the
// responsible configuration or repository when that target is distinct. The
// key excludes per-task paths, timestamps and request ids, so the same
// underlying repair groups tasks across repos while a repo-specific target
// stays its own group.
func waitCauseKey(class gitexec.FailureClass, reason string, scope FailureScope) string {
	if class != gitexec.FailureNeedsHuman {
		return waitableCauseKey
	}
	switch {
	case waitProxyAuthRe.MatchString(reason):
		return "proxy-auth"
	case waitCertRe.MatchString(reason):
		return "certificate"
	case waitPermissionRe.MatchString(reason):
		if scope.Repo != "" {
			return "permission:" + scope.Repo
		}
		return "permission"
	case waitAuthRe.MatchString(reason):
		if scope.DistinctCredentials && scope.Repo != "" {
			return "credential:" + scope.Repo
		}
		return "credential"
	}
	if scope.Repo != "" {
		return "needs-human:" + scope.Repo
	}
	return "needs-human"
}

// peerBlockedReplay reports that the cause is the merge queue's typed
// peer-blocked replay deferral: the exact-journal replay gate found another
// batch member parked on a durable external wait, so this submitter observed
// no new external failure of its own. The signal is read only through
// errors.As into the carrier's MergeQueuePeerWait method, so neither the
// wrapped ErrPublishWaiting sentinel nor any general waitable transport
// cause widens into the marker, and no message text is interpreted.
func peerBlockedReplay(cause error) bool {
	var peer interface{ MergeQueuePeerWait() bool }
	return errors.As(cause, &peer) && peer.MergeQueuePeerWait()
}

// ExternalBackoffDelay resolves the wait before one attempt through the
// configured schedule; a nil accessor applies the built-in default so a gate
// without hot-baseline wiring keeps the shared schedule.
func ExternalBackoffDelay(backoff func(attempt int) time.Duration, attempt int) time.Duration {
	if backoff == nil {
		return config.DefaultExternalRetryBackoff.Delay(attempt)
	}
	return backoff(attempt)
}

// reviewerRetryBackoff is the modest bounded schedule for the detached
// independent Reviewer's temporary model-limit waits (issue #516): 30s,
// 2m, 5m — at most three reattempts inside a finite total deadline of
// 15m from the episode's first failure. It is deliberately separate from
// external_retry_backoff (which spaces whole-task parks) and from the
// review and CI repair round budgets.
var reviewerRetryBackoff = []time.Duration{30 * time.Second, 2 * time.Minute, 5 * time.Minute}

// ReviewerRetrySchedule reports the bounded schedule and the total wait
// deadline the review wait must respect.
type ReviewerRetrySchedule struct {
	Delays []time.Duration
	Total  time.Duration
}

// ReviewerWaitSchedule names the review model-wait schedule: at most
// three reattempts at 30s/2m/5m inside a 15m total deadline.
func ReviewerWaitSchedule() ReviewerRetrySchedule {
	delays := make([]time.Duration, len(reviewerRetryBackoff))
	copy(delays, reviewerRetryBackoff)
	return ReviewerRetrySchedule{Delays: delays, Total: 15 * time.Minute}
}

// ReviewWaitUntil resolves the park instant for one review model-limit
// failure. now is the caller's instant; hint is the trusted provider
// schedule from the terminal error; firstFailedAt and attempts carry the
// durable budget frozen beside the run. An explicit hint is respected
// within the finite total deadline; past the deadline — or with the
// attempt budget spent — the wait is exhausted and the caller upgrades
// once to the human takeover. A hint beyond the total deadline is a
// handoff, never a shorter retry.
func ReviewWaitUntil(now, hint, firstFailedAt time.Time, attempts int, schedule ReviewerRetrySchedule) (time.Time, bool) {
	deadline := firstFailedAt.Add(schedule.Total)
	if attempts >= len(schedule.Delays) || now.After(deadline) {
		return time.Time{}, true
	}
	wait := schedule.Delays[attempts]
	until := now.Add(wait)
	if !hint.IsZero() && hint.After(until) {
		until = hint
	}
	if until.After(deadline) {
		return time.Time{}, true
	}
	return until, false
}

// ReviewWaitReason renders the bounded single-line park reason: the wait
// phase, the redacted cause and the explicit resume instant, so the wait
// overlay and notices never invite a human takeover for a temporary wait.
func ReviewWaitReason(cause error, waitUntil time.Time, attempt int) string {
	return fmt.Sprintf("独立审查遭遇临时模型限流（第 %d 次尝试），%s 自动重审：%s", attempt,
		waitUntil.UTC().Format("15:04 UTC"), github.SummarizeDiagnostic(cause.Error()))
}

// waitResumePhase pins the phase the automatic admission restores. For the
// parked merge-handoff shape it mirrors the ordinary resume derivation
// (recoveryStage). For an active attempt it keeps the pending effect's
// recovery phase first — the same precedence the ordinary derivation applies
// — and otherwise pins the phase the park actually interrupts: an active
// snapshot carries no resume_state yet, so the derivation's paused-row
// heuristics (a PR implies reviewing) would misplace a merging attempt.
func waitResumePhase(task store.Task) string {
	if store.IsActive(task.State) {
		if phase := EffectPhase(reconcile.Parse(task.PendingEffect).Kind); phase != "" {
			return phase
		}
		return task.State
	}
	return recoveryStage(task)
}

// ExternalWaitPark derives the durable external-wait park for one external
// failure observed by an owning gate (the runner's Engine.fail and the
// scheduler's finishTask). A cause that carries waitable or needs-human
// evidence parks: the task leaves the active phase for the queued state, the
// interrupted phase is pinned for the automatic admission to restore exactly
// like an ordinary resume (recoveryStage), and the attempt counter continues
// the task's wait episode so consecutive failures escalate the configured
// schedule. Any other cause — deterministic, or carrying no external-failure
// evidence at all, such as a cancellation — reports ok=false and the caller
// keeps the existing reconcile pause with its recovery instructions.
//
// reason is the caller's bounded, redacted, single-line cause for this task:
// each gate keeps its established summarizer, so the persisted overlay
// reason never widens what the gate already renders elsewhere. The same text
// normalizes into the actionable cause key. The park never widens
// authorization: the resume action is the ordinary one, so any persisted
// explicit-consent marker is replaced and a recorded merge can only be
// inspected by the automatic admission, never replayed. The pending-effect
// journal is untouched, so the admission reconciles an uncertain remote
// write through the existing read-back before anything replays. A park that
// answers the queue's typed peer-blocked replay deferral
// (mergequeue.PeerBlockedReplay, read by its MergeQueuePeerWait method)
// while resuming into the merging phase records itself as a peer wait: the
// submitter observed another batch member's wait, not a new external
// failure, so the exact recorded publishing batch retains this member's
// authorization while every other gate still sees a parked wait. A plain
// ErrPublishWaiting or any general waitable cause never sets the marker.
// FailedAt and NextAttempt carry the caller's instant and the schedule's wait
// for the resulting attempt; now must be the caller's UTC instant so tests
// can pin the clock.
func ExternalWaitPark(task store.Task, cause error, reason string, scope FailureScope,
	backoff func(attempt int) time.Duration, now time.Time) (store.ExternalWaitPark, bool) {
	class, ok := gitexec.FailureClassOf(cause)
	if !ok || class == gitexec.FailureDeterministic {
		return store.ExternalWaitPark{}, false
	}
	waitClass := store.WaitClassWaitable
	if class == gitexec.FailureNeedsHuman {
		waitClass = store.WaitClassNeedsHuman
	}
	// The next attempt number: a claim is an attempt, not recovery, so the
	// episode's stored count is exactly the attempts already spent.
	attempts := 1
	if task.WaitEpisode != nil {
		attempts = task.WaitEpisode.Attempts + 1
	}
	// The peer-wait marker needs the typed replay deferral of a task the
	// admission restores into the merging phase — the only phase whose
	// recorded publish intent the marker could ever authorize. Any other
	// phase is a state mismatch: the park stays an ordinary wait, so the
	// recorded batch keeps seeing the member as blocking until it is
	// claimed, and no gate is widened.
	resumePhase := waitResumePhase(task)
	return store.ExternalWaitPark{
		Class:        waitClass,
		CauseKey:     waitCauseKey(class, reason, scope),
		Reason:       reason,
		FailedAt:     now,
		NextAttempt:  now.Add(ExternalBackoffDelay(backoff, attempts)),
		ResumePhase:  resumePhase,
		ResumeAction: reconcile.Resume,
		PeerWait:     resumePhase == store.Merging && peerBlockedReplay(cause),
	}, true
}
