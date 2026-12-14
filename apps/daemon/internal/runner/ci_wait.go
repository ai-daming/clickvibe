package runner

// Durable hosted-CI waiting (issue #515).
//
// While the required hosted checks of the exact frozen candidate are still
// pending, the engine keeps its existing in-slot polling window
// (Engine.CIPollInterval / CIWaitLimit). When that window expires during a
// NORMAL pending wait — not a cancellation, not a classified external
// error — the engine parks the task on the durable hosted-CI wait record
// (store.CIWait), releasing its slot. The existing admission due gate
// re-admits the task when the next poll is due; the resumed attempt
// continues the same wait episode from the record the claim carried.
//
// Escalation bounds (agreed with the Lead, docs/design/daemon.md §6.3):
//   - elapsed is measured from the first observed pending state, including
//     the initial in-slot window;
//   - missing evidence (pending with no expected failure or unfinished
//     check at all) escalates after 30m; unrelated optional results never
//     satisfy the bound;
//   - no observable check-state progress escalates after 60m;
//   - the overall cap is 4h from the first observed pending state even
//     with progress.
//
// Escalation happens only after a fresh snapshot read confirms the wait is
// still pending and the existing green/failure/identity gates had priority.
// It is the ordinary reconcile pause of the current phase; the existing
// recovery policy renders only the phase-valid actions. A deliberate
// /resume is the ordinary recovery admission: it starts a fresh wait
// episode (fresh record, fresh progress clock) and re-reads every binding.
//
// Failure evidence recorded while pending is diagnosis only: the existing
// CI failure handoff (routeReviewCIError) fires exactly once and only when
// a FRESH snapshot confirms the gate (!ChecksGreen && !ChecksPending).
// Merge keeps its own merge-error path; no review repair routes from
// merging.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Hosted-CI wait escalation bounds (issue #515, agreed with the Lead).
const (
	// CIWaitMissingEvidenceBound escalates a pending snapshot with no
	// expected check evidence at all after 30m of waiting.
	CIWaitMissingEvidenceBound = 30 * time.Minute
	// CIWaitNoProgressBound escalates a wait whose progress clock has not
	// advanced for 60m.
	CIWaitNoProgressBound = 60 * time.Minute
	// CIWaitOverallCap escalates any hosted-CI wait after 4h from the
	// first observed pending state, even with progress.
	CIWaitOverallCap = 4 * time.Hour
)

// errCIWaitParked marks a wait whose durable park committed: the task is
// now queued on the CI wait and this execution must stop without writing
// anything else for it. The task pointer carries the parked row.
var errCIWaitParked = errors.New("stage CI wait: task parked on durable hosted-CI wait")

// errCIWaitEscalated marks a wait escalated to the ordinary reconcile
// pause after a bound; the task pointer carries the reconcile row.
var errCIWaitEscalated = errors.New("stage CI wait: task escalated after hosted-CI wait bound")

// errCIWaitSuperseded marks a wait whose task row moved before the park
// (a concurrent cancel, takeover or re-park): this execution stops
// benignly and writes nothing.
var errCIWaitSuperseded = errors.New("stage CI wait: task changed before the wait park")

// ciWaitRecheckDelays spaces the durable recheck admissions of one hosted
// CI wait: one minute, two minutes, then five minutes capped. Tests pin
// the schedule through Engine.CIWaitRecheck.
var ciWaitRecheckDelays = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute}

// ciWaitOverdueRecheck is the bounded nonzero fresh-read delay when a local
// window expiry already crosses an escalation bound: prompt enough not to
// stall, large enough that repeated local timeouts cannot spin the remote.
const ciWaitOverdueRecheck = time.Minute

// ciWaitRecheckDelay resolves the durable recheck wait for the attempt
// numbered attempt (1-based; zero or negative means the first).
func ciWaitRecheckDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > len(ciWaitRecheckDelays) {
		attempt = len(ciWaitRecheckDelays)
	}
	return ciWaitRecheckDelays[attempt-1]
}

// ciWaitObservation is the bounded observation of one live pending
// snapshot. Failure evidence is diagnosis only; Unfinished carries the
// expected checks still in flight. The fingerprint orders check state so a
// fresh snapshot that changes any name/status/state/conclusion advances the
// progress clock.
type ciWaitObservation struct {
	fingerprint string
	failures    []store.CICheckState
	unfinished  []store.CICheckState
}

var ciPendingCommit = map[string]bool{
	"FAILURE": true, "ERROR": true, "CANCELLED": true, "TIMED_OUT": true,
	"ACTION_REQUIRED": true, "STARTUP_FAILURE": true, "STALE": true,
}

// ciWaitCheckEvidence bounds one check observation from a live snapshot.
func ciWaitCheckEvidence(check merge.CheckEvidence) store.CICheckState {
	name := github.SummarizeDiagnostic(check.Name)
	if name == "" {
		name = github.SummarizeDiagnostic(check.Context)
	}
	state := store.CICheckState{Name: name}
	conclusion := strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.Conclusion)))
	status := strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.Status)))
	state.Conclusion = conclusion
	if state.Conclusion == "" {
		state.Conclusion = strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.State)))
	}
	if state.Conclusion == "" {
		state.Conclusion = status
	}
	state.Status = status
	return state
}

// observeCIWait classifies one pending snapshot. Required-failure evidence
// outranks the rollup-derived diagnosis list, matching the failure handoff
// summary. An optional completed success never satisfies missing expected
// evidence: only failures and unfinished expected checks do.
func observeCIWait(pr merge.PullRequest) ciWaitObservation {
	obs := ciWaitObservation{}
	fingerprintParts := make([]string, 0, len(pr.Checks)+len(pr.RequiredFailedChecks)+2)
	fingerprintParts = append(fingerprintParts,
		"green="+boolString(pr.ChecksGreen), "pending="+boolString(pr.ChecksPending),
		"status="+github.SummarizeDiagnostic(pr.MergeStatus))
	for _, check := range pr.Checks {
		state := ciWaitCheckEvidence(check)
		if state.Name == "" {
			continue
		}
		rawState := strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.State)))
		status := strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.Status)))
		conclusion := strings.ToUpper(strings.TrimSpace(github.SummarizeDiagnostic(check.Conclusion)))
		fingerprintParts = append(fingerprintParts,
			"check:"+state.Name+":"+status+":"+rawState+":"+conclusion)
		switch {
		case rawState == "PENDING" || rawState == "EXPECTED",
			status == "QUEUED" || status == "IN_PROGRESS" || status == "WAITING" ||
				status == "PENDING" || status == "REQUESTED",
			conclusion == "PENDING" || conclusion == "EXPECTED":
			obs.unfinished = append(obs.unfinished, state)
		case ciPendingCommit[conclusion], rawState == "FAILURE" || rawState == "ERROR":
			obs.failures = append(obs.failures, state)
		}
	}
	if len(pr.RequiredFailedChecks) > 0 {
		obs.failures = obs.failures[:0]
		for _, check := range pr.RequiredFailedChecks {
			state := ciWaitCheckEvidence(check)
			if state.Name != "" {
				if state.Conclusion == "" {
					state.Conclusion = "FAILURE"
				}
				obs.failures = append(obs.failures, state)
				fingerprintParts = append(fingerprintParts, "required-fail:"+state.Name+":"+state.Conclusion)
			}
		}
	}
	sort.Strings(fingerprintParts)
	obs.fingerprint = strings.Join(fingerprintParts, "|")
	return obs
}

func boolString(value bool) string {
	if value {
		return "1"
	}
	return "0"
}

// ciWaitTracker carries the wait episode clock and latest observation for
// one active attempt. It starts from the claim's parked record (when the
// binding still matches) or from the first observed pending snapshot.
type ciWaitTracker struct {
	prior        *store.CIWait
	firstPending time.Time
	lastProgress time.Time
	fingerprint  string
	failures     []store.CICheckState
	unfinished   []store.CICheckState
	// hasCurrentEvidence reports whether the LATEST fresh pending snapshot
	// carried qualifying evidence (expected failures or unfinished checks).
	// Carried names are display diagnosis only and never satisfy the
	// missing-evidence bound.
	hasCurrentEvidence bool
}

func newCIWaitTracker(prior *store.CIWait, now time.Time, pr merge.PullRequest) *ciWaitTracker {
	tracker := &ciWaitTracker{prior: prior, firstPending: now, lastProgress: now}
	if prior != nil {
		tracker.firstPending = prior.FirstPendingAt
		tracker.lastProgress = prior.LastProgressAt
		tracker.fingerprint = prior.Observation
	}
	return tracker.observe(pr, now)
}

func (t *ciWaitTracker) observe(pr merge.PullRequest, now time.Time) *ciWaitTracker {
	obs := observeCIWait(pr)
	t.hasCurrentEvidence = len(obs.failures) > 0 || len(obs.unfinished) > 0
	if len(obs.failures) == 0 && len(obs.unfinished) == 0 {
		// A pending snapshot whose rollup temporarily carries no items does
		// not erase the names this episode already saw — from the previous
		// in-run observation or from the claim's record: keep them as carried
		// diagnosis so escalation prompts and the failure handoff still name
		// them. Retained names stay diagnosis only — the gate is always
		// confirmed from a fresh snapshot, never from retained evidence.
		if (len(t.failures) == 0 && len(t.unfinished) == 0) && t.prior != nil {
			t.failures, t.unfinished = t.prior.KnownFailures, t.prior.Unfinished
		}
	} else {
		t.failures, t.unfinished = obs.failures, obs.unfinished
	}
	switch {
	case t.fingerprint == "":
		t.fingerprint = obs.fingerprint
	case t.fingerprint != obs.fingerprint:
		t.fingerprint = obs.fingerprint
		if now.After(t.lastProgress) {
			t.lastProgress = now
		}
	}
	return t
}

// snapshot builds the record for a park or escalation. ParkCIWait advances
// the attempt count from the prior record; the tracker owns the clocks and
// latest observation.
func (t *ciWaitTracker) snapshot(phase string, task *store.Task, head, baseBranch, prDigest, issueDigest string,
	now time.Time, deferred *store.DeferredReview,
) *store.CIWait {
	record := &store.CIWait{
		Phase: phase, PRNumber: task.PRNumber, HeadSHA: head,
		BaseSHA: task.ReviewedBaseSHA, BaseBranch: baseBranch,
		IssueDigest: issueDigest, PRDigest: prDigest,
		Attempts: 1, FirstPendingAt: t.firstPending, LastProgressAt: t.lastProgress,
		Observation: t.fingerprint, KnownFailures: t.failures, Unfinished: t.unfinished,
		DeferredReview: deferred,
	}
	if t.prior != nil && deferred == nil {
		record.DeferredReview = t.prior.DeferredReview
	}
	record.Reason = store.CIWaitReason(record, now)
	return record
}

// escalation returns the bound reason once any policy bound is reached.
// The bounds read CURRENT evidence only: carried display names never
// suppress the missing-evidence limit.
func (t *ciWaitTracker) escalation(now time.Time) (head, cause string) {
	var known, unfinished []store.CICheckState
	if t.hasCurrentEvidence {
		known, unfinished = t.failures, t.unfinished
	}
	record := &store.CIWait{
		Phase: store.CIWaitReviewing, FirstPendingAt: t.firstPending,
		LastProgressAt: t.lastProgress, KnownFailures: known, Unfinished: unfinished,
	}
	switch {
	case record.OverCap(now, CIWaitOverallCap):
		return "托管 GitHub CI 等待超上限", fmt.Sprintf("总等待已达 %s", CIWaitOverallCap)
	case record.Stalled(now, CIWaitNoProgressBound):
		return "托管 GitHub CI 等待停滞", fmt.Sprintf("%s 内无新的检查状态观察", CIWaitNoProgressBound)
	case record.NoEvidence(now, CIWaitMissingEvidenceBound):
		return "托管 GitHub CI 等待缺少证据", fmt.Sprintf("%s 内未观察到任何预期检查结果", CIWaitMissingEvidenceBound)
	}
	return "", ""
}

// earliestDeadline returns the soonest escalation bound, INCLUDING one
// already crossed at the moment of a local expiry: the caller schedules a
// prompt bounded fresh read for crossed bounds so the bound is re-evaluated
// on a fresh snapshot instead of being silently dropped (which would let a
// repeated local timeout defer the escalation indefinitely).
func (t *ciWaitTracker) earliestDeadline(now time.Time) time.Time {
	deadlines := []time.Time{t.firstPending.Add(CIWaitOverallCap)}
	if !t.hasCurrentEvidence {
		deadlines = append(deadlines, t.firstPending.Add(CIWaitMissingEvidenceBound))
	}
	deadlines = append(deadlines, t.lastProgress.Add(CIWaitNoProgressBound))
	var earliest time.Time
	for _, deadline := range deadlines {
		if earliest.IsZero() || deadline.Before(earliest) {
			earliest = deadline
		}
	}
	return earliest
}

func (e *Engine) ciNow() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

func (e *Engine) ciWaitRecheck(attempt int) time.Duration {
	if e.CIWaitRecheck != nil {
		return e.CIWaitRecheck(attempt)
	}
	return ciWaitRecheckDelay(attempt)
}

// parkCIWait commits the durable hosted-CI wait park for one observed
// pending snapshot. The park is the ONLY effect: no verdict write, no
// failure route, no merge write happens on expiry.
func (e *Engine) parkCIWait(ctx context.Context, task *store.Task, phase string, tracker *ciWaitTracker,
	head, baseBranch, prDigest, issueDigest string, deferred *store.DeferredReview, now time.Time,
) error {
	if deferred == nil && tracker.prior != nil {
		deferred = tracker.prior.DeferredReview
	}
	record := tracker.snapshot(phase, task, head, baseBranch, prDigest, issueDigest, now, deferred)
	attempts := record.Attempts
	if tracker.prior != nil {
		attempts = tracker.prior.Attempts + 1
	}
	due := now.Add(e.ciWaitRecheck(attempts))
	// The next due poll is bounded by the earliest escalation deadline so a
	// wait approaching a bound rechecks at the bound instead of overshooting.
	// A bound already crossed at this local expiry schedules the bounded
	// overdue recheck instead: the bound is then re-evaluated — and any
	// escalation taken — on the next fresh snapshot.
	if deadline := tracker.earliestDeadline(now); !deadline.IsZero() {
		switch {
		case deadline.After(now):
			if deadline.Before(due) {
				due = deadline
			}
		default:
			due = now.Add(ciWaitOverdueRecheck)
		}
	}
	parked, err := e.Store.ParkCIWait(ctx, *task, phase, tracker.prior, record, due)
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return errCIWaitSuperseded
		}
		return err
	}
	*task = parked
	return errCIWaitParked
}

// checkCIWaitBound escalates the wait when a bound passed after a fresh
// pending observation. The caller already confirmed the fresh snapshot is
// still pending and the existing green/failure/identity gates had priority.
func (e *Engine) checkCIWaitBound(ctx context.Context, task *store.Task, phase string, tracker *ciWaitTracker,
	head, baseBranch, prDigest, issueDigest string, deferred *store.DeferredReview, now time.Time,
) error {
	headLabel, cause := tracker.escalation(now)
	if headLabel == "" {
		return nil
	}
	if deferred == nil && tracker.prior != nil {
		deferred = tracker.prior.DeferredReview
	}
	record := tracker.snapshot(phase, task, head, baseBranch, prDigest, issueDigest, now, deferred)
	escalated, _, err := e.Store.EscalateCIWait(ctx, *task, record, now, headLabel, cause)
	if err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return errCIWaitSuperseded
		}
		return err
	}
	*task = escalated
	return errCIWaitEscalated
}

// ciWaitPriorFor returns the claim's parked record when it still matches
// the fresh binding; a stale record is cleared on the in-memory task (the
// next save persists the clear) and reported as nil so the attempt starts
// a fresh episode. The phase and head are read by the caller from the
// fresh snapshot.
func (e *Engine) ciWaitPriorFor(task *store.Task, phase, head, baseBranch, prDigest, issueDigest string) *store.CIWait {
	return e.ciWaitPriorForBase(task, phase, head, task.ReviewedBaseSHA, baseBranch, prDigest, issueDigest)
}

// ciWaitPriorForBase matches against explicit frozen values: a park taken
// before the verdict commit cannot rely on the task row carrying the base.
func (e *Engine) ciWaitPriorForBase(task *store.Task, phase, head, baseSHA, baseBranch, prDigest, issueDigest string) *store.CIWait {
	prior := task.CIWait
	if prior == nil {
		return nil
	}
	if !prior.MatchesBinding(phase, *task, head, baseSHA, baseBranch, prDigest, issueDigest) {
		task.CIWait = nil
		return nil
	}
	return prior
}

// ciPendingSinceKey carries the first observed pending instant through an
// in-slot wait (including the parallel Reviewer turn under #380) so the
// durable wait's elapsed clock starts at that observation rather than at
// the first park.
type ciPendingSinceKey struct{}

func withCIPendingSince(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, ciPendingSinceKey{}, at)
}

func ciPendingSince(ctx context.Context, fallback time.Time) time.Time {
	if at, ok := ctx.Value(ciPendingSinceKey{}).(time.Time); ok && !at.IsZero() {
		return at
	}
	return fallback
}

// pollWindowExpired distinguishes the engine's own local poll-window
// deadline expiring during a normal pending wait from a parent
// cancellation and from a classified GitHub/I/O read error (including the
// close race where a process already exited with stderr evidence as the
// context died). Only a pure deadline cancellation of the local window
// qualifies: the parent still live, the deadline ours, and the diagnostic
// not carrying a completed remote attempt's exit status.
func pollWindowExpired(waitCtx, parent context.Context, err error) bool {
	if parent.Err() != nil || waitCtx.Err() != context.DeadlineExceeded {
		return false
	}
	if err == nil {
		return true
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var exited interface{ ExitCode() (int, bool) }
	if errors.As(err, &exited) {
		if _, ok := exited.ExitCode(); ok {
			return false
		}
	}
	return true
}

// newCIWaitTracker starts the episode clock from the claim's record when
// one still matches, otherwise from the first observed pending instant
// (including an in-slot Reviewer turn that began while checks were pending).
func (e *Engine) newCIWaitTracker(ctx context.Context, prior *store.CIWait, now time.Time,
	pr merge.PullRequest,
) *ciWaitTracker {
	tracker := newCIWaitTracker(prior, now, pr)
	if prior == nil {
		first := ciPendingSince(ctx, now)
		tracker.firstPending = first
		tracker.lastProgress = first
	}
	return tracker
}
