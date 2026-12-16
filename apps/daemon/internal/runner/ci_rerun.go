package runner

// Review-phase CI rerun orchestration (issue #517).
//
// Explicit, small state machine over the durable journal in
// Task.CIRerunJSON (store v39, opaque to every other stage):
//
//	load journal (BEFORE any evaluation)
//	  ├─ outstanding unproven send → one pure Observe per admission:
//	  │     strictly newer exact fresh attempt success + candidate green
//	  │       → resolved: clear journal, keep the last approved review
//	  │     strictly newer attempt failure
//	  │       → red: send slot proven, full NEW infrastructure eligibility
//	  │           gate before any second fresh claim (distinct newer
//	  │           attempt, matching run/job, current candidate); budget
//	  │           bounds total sends per candidate
//	  │     candidate mismatch / same-attempt cancelled or changed status
//	  │       → stop: clear journal, never route the stale failure to Lead
//	  │     anything else (old attempt visible, unknown, read error)
//	  │       → unproven: within the absolute persisted observation
//	  │           deadline park durably (Queued + ResumeState=Reviewing +
//	  │           WaitDue); at the deadline pause with one transactional
//	  │           escalation and NEVER a second POST on the same attempt
//	  ├─ armed inter-send delay → durable park until NextSendAt
//	  └─ no outstanding send → fresh eligibility (Evaluate) → single-winner
//	        CAS claim → pre-POST generation/state/ctx fence → one POST
//
// Invariants: the journal is loaded before any evaluation, so outstanding
// recovery is never discarded by an ineligible or pending classification;
// initial zero/unknown outcomes are fail-closed; observation success is
// only adopted from a strictly newer exact attempt with run-ID-bound
// evidence and fresh candidate checks; a concurrent losing local path
// parks instead of falling through to repair; effect uncertainty,
// definitive rejection and exhaustion each get exactly one transactional
// escalation per episode with valid existing recovery actions only; an
// infrastructure retry never charges CIRepairRounds. The gateway is the
// typed boundary in front of the real GitHub adapter; the production
// daemon constructor (cmd/clickvibe-daemon serve → wireCIRerun) wires it
// with the shared client and repo resolver, and it stays inert until a
// repository carries an enabled ci_rerun policy. No live GitHub code
// lives here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	// ciRerunMaxSends bounds the daemon-issued rerun POSTs per candidate,
	// across episodes (a second send needs a genuinely newer completed
	// attempt plus fresh infrastructure eligibility). Shared with the Lead
	// and the Actions adapter.
	ciRerunMaxSends = 2
	// ciRerunSendDelay is the fixed delay between two rerun sends of one
	// candidate, persisted as the durable queue gate (WaitDue). Shared with
	// the Lead and the Actions adapter.
	ciRerunSendDelay = 30 * time.Second
	// ciRerunJournalVersion guards the opaque journal encoding.
	ciRerunJournalVersion = 1
)

// cirerunSendDelay is the fixed inter-send delay; the engine field only
// exists so failure-path tests can bound the wall clock. Production always
// uses ciRerunSendDelay.
func (e *Engine) cirerunSendDelay() time.Duration {
	if e.CIRerunSendDelay > 0 {
		return e.CIRerunSendDelay
	}
	return ciRerunSendDelay
}

func (e *Engine) cirerunPollInterval() time.Duration {
	if e.CIPollInterval > 0 {
		return e.CIPollInterval
	}
	return 15 * time.Second
}

func (e *Engine) cirerunWaitLimit() time.Duration {
	if e.CIWaitLimit > 0 {
		return e.CIWaitLimit
	}
	return 15 * time.Minute
}

// ciRerunTarget is the admitted immutable rerun identity the gateway
// evaluated from live evidence. Every field participates in the journal's
// single-winner identity.
type ciRerunTarget struct {
	Repo       string
	PRNumber   int
	HeadSHA    string
	BaseBranch string
	// Branch is the candidate head branch name the adapter's PR identity
	// and run listing verify against.
	Branch          string
	RunID           int64
	OriginalAttempt int
	FailedJobID     int64
	WorkflowPath    string
	Step            string
	RunURL          string
	// JobKey is the verified stable workflow/job key identifying the one
	// logical failed job across attempts. The exact FailedJobID stays
	// bound to the single POST; attempts correlate by this key.
	JobKey string
	// SkippedEvidence marks a sanitized #636-shaped failure: tests were
	// skipped or the runner timed out, parallel browser jobs succeeded and
	// only the aggregate went red. It selects the escalation wording.
	SkippedEvidence bool
}

// ciRerunObservation is one pure read of the exact target run's latest
// attempt plus the live candidate's required checks. Zero values are
// unknown and fail closed. RunID binds the evidence to the exact target
// run: any other run ID is foreign evidence and never proves an outcome.
type ciRerunObservation struct {
	// RunID is the run the evidence belongs to; zero means unbound.
	RunID int64
	// Attempt is the exact target run's latest attempt number; zero means
	// the read could not correlate an attempt.
	Attempt int
	// Status is "pending", "success", "failure" or "cancelled"; empty is
	// indeterminate.
	Status string
	// CandidateGreen reports the live required checks of the candidate head.
	CandidateGreen bool
	// Mismatch reports that the recorded candidate (PR/head/base) no longer
	// matches the admitted target: stale recovery must stop.
	Mismatch bool
}

// ciRerunPostResult is the outcome of the single rerun POST.
type ciRerunPostResult struct {
	// Outcome is "started", "advanced", "refused" or "unknown". Anything
	// other than refused is reconciled through Observe; a refused POST is a
	// definitive rejection and never retries.
	Outcome string
	// Detail is the bounded, redacted cause for diagnostics and escalation.
	Detail string
}

// ciRerunGateway is the runner-side private boundary in front of the typed
// read-only GitHub adapter. Evaluate and Observe are pure reads scoped to
// the review lifecycle; RequestRerun is the exact failed-job single POST.
type ciRerunGateway interface {
	// Evaluate classifies one review CI failure. It returns the admitted
	// target for an eligible infrastructure failure and eligible=false for
	// an ineligible failure or unavailable evidence (both fall through to
	// the original repair flow). branch is the candidate head branch name.
	Evaluate(ctx context.Context, repo config.Repo, prNumber int, branch, head, summary string) (*ciRerunTarget, bool, error)
	// Observe reads the exact target's latest attempt and the live
	// candidate's checks. Transient read failures are the caller's bounded
	// retry concern; a definitive read verdict is returned without error.
	Observe(ctx context.Context, target *ciRerunTarget) (ciRerunObservation, error)
	// RequestRerun sends the exact failed-job rerun POST once. It re-verifies
	// the live PR and latest attempt and reports started, advanced,
	// refused, or unknown; the caller reconciles unknown through Observe.
	RequestRerun(ctx context.Context, target *ciRerunTarget) (ciRerunPostResult, error)
}

// ciRerunJournal is the durable, opaque journal persisted in
// Task.CIRerunJSON for the rerun recovery of one candidate. Sends counts
// every POST for the candidate across episodes; ObservedSends counts only
// sends with a proven observation outcome, so an unconfirmed send is never
// marked observed and never silently reissued.
type ciRerunJournal struct {
	V               int       `json:"v"`
	Repo            string    `json:"repo"`
	PRNumber        int       `json:"pr_number"`
	HeadSHA         string    `json:"head_sha"`
	BaseBranch      string    `json:"base_branch,omitempty"`
	Branch          string    `json:"branch,omitempty"`
	RunID           int64     `json:"run_id,omitempty"`
	OriginalAttempt int       `json:"original_attempt,omitempty"`
	FailedJobID     int64     `json:"failed_job_id,omitempty"`
	WorkflowPath    string    `json:"workflow_path,omitempty"`
	Step            string    `json:"step,omitempty"`
	RunURL          string    `json:"run_url,omitempty"`
	JobKey          string    `json:"job_key,omitempty"`
	SkippedEvidence bool      `json:"skipped_evidence,omitempty"`
	Cause           string    `json:"cause,omitempty"`
	Sends           int       `json:"sends"`
	ObservedSends   int       `json:"observed_sends"`
	NextSendAt      time.Time `json:"next_send_at,omitempty"`
	ObsDeadline     time.Time `json:"obs_deadline,omitempty"`
	NextDue         time.Time `json:"next_due,omitempty"`
	// Adopted marks that a red observation proved this send slot and a
	// fresh eligibility evaluation admitted the strictly newer attempt
	// recorded in the target fields; PrevAttempt/PrevRunID keep the
	// previous exact attempt so the newer-attempt proof survives a restart.
	Adopted         bool  `json:"adopted,omitempty"`
	PrevAttempt     int   `json:"prev_attempt,omitempty"`
	PrevRunID       int64 `json:"prev_run_id,omitempty"`
	PrevFailedJobID int64 `json:"prev_failed_job_id,omitempty"`
	Escalated       bool  `json:"escalated,omitempty"`
	// Generation is the task execution generation the send was claimed
	// under, so a stale callback cannot POST for a superseded execution.
	Generation int64 `json:"generation,omitempty"`
}

// identity fingerprints the exact attempt the journal currently owns. Any
// field change means the journal moved to another exact attempt.
func (j *ciRerunJournal) identity() string {
	return fmt.Sprintf("%s#%d@%s/run%d/attempt%d/job%d", j.Repo, j.PRNumber, j.HeadSHA,
		j.RunID, j.OriginalAttempt, j.FailedJobID)
}

func (j *ciRerunJournal) matchesTarget(t *ciRerunTarget) bool {
	return t != nil && j.Repo == t.Repo && j.PRNumber == t.PRNumber && j.HeadSHA == t.HeadSHA &&
		j.RunID == t.RunID && j.OriginalAttempt == t.OriginalAttempt && j.FailedJobID == t.FailedJobID
}

// prevIdentity is the identity the journal had before a durable adoption
// of the strictly newer attempt. A CAS save during an adoption accepts
// either the current or this previous identity.
func (j *ciRerunJournal) prevIdentity() string {
	return fmt.Sprintf("%s#%d@%s/run%d/attempt%d/job%d", j.Repo, j.PRNumber, j.HeadSHA,
		j.PrevRunID, j.PrevAttempt, j.PrevFailedJobID)
}

// identityAccepted accepts the journal's own identity or, while an adoption
// is pending persistence, its previous identity.
func (j *ciRerunJournal) identityAccepted(latest *ciRerunJournal) bool {
	if latest.identity() == j.identity() {
		return true
	}
	return j.Adopted && latest.identity() == j.prevIdentity()
}

func (j *ciRerunJournal) target() *ciRerunTarget {
	return &ciRerunTarget{Repo: j.Repo, PRNumber: j.PRNumber, HeadSHA: j.HeadSHA,
		BaseBranch: j.BaseBranch, Branch: j.Branch, RunID: j.RunID, OriginalAttempt: j.OriginalAttempt,
		FailedJobID: j.FailedJobID, WorkflowPath: j.WorkflowPath, Step: j.Step,
		RunURL: j.RunURL, JobKey: j.JobKey, SkippedEvidence: j.SkippedEvidence}
}

func (j *ciRerunJournal) adoptTarget(t *ciRerunTarget) {
	j.Repo, j.PRNumber, j.HeadSHA, j.BaseBranch, j.Branch = t.Repo, t.PRNumber, t.HeadSHA, t.BaseBranch, t.Branch
	j.RunID, j.OriginalAttempt, j.FailedJobID = t.RunID, t.OriginalAttempt, t.FailedJobID
	j.WorkflowPath, j.Step, j.RunURL, j.SkippedEvidence = t.WorkflowPath, t.Step, t.RunURL, t.SkippedEvidence
	j.JobKey = t.JobKey
}

func encodeCIRerunJournal(j *ciRerunJournal) string {
	data, err := json.Marshal(j)
	if err != nil {
		return ""
	}
	return string(data)
}

// decodeCIRerunJournal returns nil for an absent, corrupt or foreign
// journal: a journal that cannot be proven is never trusted.
func decodeCIRerunJournal(raw string) *ciRerunJournal {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var j ciRerunJournal
	if err := json.Unmarshal([]byte(raw), &j); err != nil || j.V != ciRerunJournalVersion {
		return nil
	}
	return &j
}

// errCIRerunFenced marks a send claim whose pre-POST admission fence found
// a moved row or a superseded execution generation: the POST is blocked,
// the unsent claim released, and the outcome handled without repair.
var errCIRerunFenced = errors.New("ci rerun: local admission moved before POST")

// errCIRerunDelegated marks a send slot another admission already claimed:
// this callback must not send and must not escalate.
var errCIRerunDelegated = errors.New("ci rerun: another admission owns this send slot")

// ciRerunLiveDrives is the process-local live-driver registry: within one
// daemon process only one goroutine drives a candidate episode, so a
// concurrent callback delegates instead of racing the owner's send claim.
// After a restart the registry is empty and the resumed intent adopts the
// episode through the ordinary durable claims.
var ciRerunLiveDrives = &ciRerunDrives{}

type ciRerunDrives struct {
	mu   sync.Mutex
	live map[string]struct{}
}

// enterDrive registers the caller as the sole driver of the identity. It
// returns a release function and delegated=true when another goroutine in
// this process already drives the episode.
func (d *ciRerunDrives) enterDrive(identity string) (func(), bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.live == nil {
		d.live = map[string]struct{}{}
	}
	if _, busy := d.live[identity]; busy {
		return nil, true
	}
	d.live[identity] = struct{}{}
	var once sync.Once
	release := func() {
		once.Do(func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			delete(d.live, identity)
		})
	}
	return release, false
}

// rerunReviewCI reports whether the review CI failure was handled by the
// rerun orchestration. handled=true leaves the task row in its next durable
// state (Reviewing after a resolved rerun, parked Queued behind its due
// gate while observing, NeedsInput after an escalation) and the caller
// continues from it; handled=false preserves the original repair flow byte
// for byte. cause==nil is never handled.
// rerunReviewCIHandled wraps rerunReviewCI for the detached paths: a
// durable park is a handled outcome (the row is queued behind its due gate
// and the scheduler re-admits it), so no error escapes to the settle path.
func (e *Engine) rerunReviewCIHandled(ctx context.Context, task *store.Task, repo config.Repo, cause error) (bool, error) {
	handled, err := e.rerunReviewCI(ctx, task, repo, cause)
	if errors.Is(err, errTaskParked) {
		return true, nil
	}
	return handled, err
}

func (e *Engine) rerunReviewCI(ctx context.Context, task *store.Task, repo config.Repo, cause error) (bool, error) {
	if e.CIRerun == nil || task == nil || cause == nil ||
		task.State != store.Reviewing || task.PendingEffect != "" {
		return false, nil
	}
	var failure *ciFailure
	if !errors.As(cause, &failure) {
		return false, nil
	}
	if errors.Is(cause, ErrHotDetach) || hotDetach(ctx, nil) {
		return false, ErrHotDetach
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	// Journal first: a slow remote evaluation must never discard
	// outstanding recovery. The journal is read from a fresh local row;
	// the candidate fence below still compares the caller's frozen
	// snapshot through every transaction.
	journalSource := task.CIRerunJSON
	if row, rowErr := e.Store.Task(ctx, task.ID); rowErr == nil {
		journalSource = row.CIRerunJSON
	}
	journal := decodeCIRerunJournal(journalSource)
	if journal != nil {
		if journal.Repo == repo.Repo && journal.PRNumber == failure.prNumber &&
			journal.HeadSHA == failure.head {
			// Outstanding recovery for this exact candidate: continue the
			// state machine without any evaluation call.
			return e.driveCIRerun(ctx, task, repo, journal, failure)
		}
		// The journal belongs to another candidate: stale recovery stops.
		e.clearCIRerunJournal(ctx, task, journal)
		journal = nil
	}

	// Fresh episode: evaluate the current failure's eligibility.
	target, eligible, err := e.CIRerun.Evaluate(ctx, repo, failure.prNumber, task.Branch, failure.head, failure.summary)
	if err != nil || !eligible {
		// Evidence-unavailable or ineligible: fail closed to the original flow.
		return false, nil
	}
	journal = &ciRerunJournal{V: ciRerunJournalVersion, Cause: failure.summary}
	journal.adoptTarget(target)
	return e.driveCIRerun(ctx, task, repo, journal, failure)
}

// driveCIRerun is the journal state machine. Every iteration performs
// exactly one durable step (observe, park, claim+POST, clear, escalate)
// and returns; waiting happens behind the durable WaitDue queue gate,
// never on inline timers.
func (e *Engine) driveCIRerun(ctx context.Context, task *store.Task, repo config.Repo, j *ciRerunJournal, failure *ciFailure) (bool, error) {
	release, delegated := ciRerunLiveDrives.enterDrive(j.identity())
	if delegated {
		// A concurrent callback: the live driver owns the sends and the
		// escalation; this callback must not fall through to repair — the
		// durable row already carries the episode.
		return true, nil
	}
	defer release()
	for hop := 0; hop < 8; hop++ {
		if j.Sends > j.ObservedSends {
			// Reconcile the outstanding send by reading the exact run; the
			// POST is never reissued while the original attempt is visible.
			obs, err := e.CIRerun.Observe(ctx, j.target())
			_ = err // a read error is unproven evidence, never a retry trigger
			switch classifyCIRerun(obs, j.target()) {
			case ciVerdictResolved:
				e.clearCIRerunJournal(ctx, task, j)
				return true, nil
			case ciVerdictStopped, ciVerdictStale:
				// Candidate mismatch or same-attempt changed status: stop
				// stale recovery without routing the stale failure to Lead.
				e.clearCIRerunJournal(ctx, task, j)
				return true, nil
			case ciVerdictRed:
				// The send slot is now proven; a second send needs full new
				// infrastructure eligibility for a strictly newer attempt.
				j.ObservedSends = j.Sends
				j.Adopted = false
				if err := e.saveCIRerunJournal(ctx, task, j); err != nil {
					return true, nil
				}
				if j.Sends >= ciRerunMaxSends {
					return e.escalateCIRerun(ctx, task, j, failure,
						fmt.Sprintf("已发起 %d 次 CI 重跑，最新一次重跑仍然失败", j.Sends))
				}
				next, eligible, err := e.CIRerun.Evaluate(ctx, repo, failure.prNumber, task.Branch, failure.head, failure.summary)
				if err != nil || !eligible || !j.adoptNext(next) {
					// No fresh infrastructure eligibility: the genuine red
					// is a true code failure for the original repair flow.
					e.clearCIRerunJournal(ctx, task, j)
					return false, nil
				}
				// The newer exact attempt is adopted durably; the send slot
				// below performs the fresh, distinct claim.
				continue
			default: // unproven: old attempt visible, pending, unknown, read error
				if !j.ObsDeadline.IsZero() && !time.Now().Before(j.ObsDeadline) {
					if j.Escalated {
						// The episode already escalated once. A human resumed
						// the task and the exact write is still unprovable:
						// durably stop through the ordinary reconcile pause —
						// never a second notice, another POST or the repair
						// flow, and never an ungated reviewing row that would
						// re-admit hot.
						return e.stopResumedCIRerun(ctx, task, j, failure)
					}
					// Observation window exhausted without proof: pause with
					// one escalation, never a second POST on this attempt.
					return e.escalateCIRerun(ctx, task, j, failure,
						fmt.Sprintf("已尝试 %d 次 CI 重跑恢复，最近一次结果仍无法确认", j.Sends))
				}
				due := time.Now().Add(e.cirerunPollInterval())
				if !j.ObsDeadline.IsZero() && j.ObsDeadline.Before(due) {
					due = j.ObsDeadline
				}
				if err := e.parkCIRerun(ctx, task, j, due); err != nil {
					// The durable journal owns this episode: never charge the
					// code-repair budget for an infrastructure retry.
					return true, nil
				}
				return true, errTaskParked
			}
		}
		// No outstanding send.
		if j.Escalated {
			// Explicit human continuation admitted the task back to
			// Reviewing: open a fresh episode with its own claims.
			*j = ciRerunJournal{V: ciRerunJournalVersion, Cause: failure.summary}
		}
		if !j.NextSendAt.IsZero() && time.Now().Before(j.NextSendAt) {
			if err := e.parkCIRerun(ctx, task, j, j.NextSendAt); err != nil {
				return true, nil
			}
			return true, errTaskParked
		}
		if j.Sends >= ciRerunMaxSends {
			return e.escalateCIRerun(ctx, task, j, failure,
				fmt.Sprintf("已尝试 %d 次 CI 重跑恢复，最近一次结果仍无法确认", j.Sends))
		}
		var target *ciRerunTarget
		switch {
		case j.Sends == 0:
			// Fresh episode: rerunReviewCI evaluated this failure once and
			// adopted the admitted target in the journal.
			target = j.target()
			if target.RunID == 0 || target.OriginalAttempt == 0 || target.FailedJobID == 0 ||
				target.JobKey == "" {
				return false, nil
			}
		case j.Adopted:
			// Crash-safe revalidation of the durably adopted newer attempt.
			target = j.target()
			if !ciRerunStrictlyNewer(target, j.journalPrevTarget()) {
				return false, nil
			}
		default:
			return false, nil
		}
		claimed, err := e.claimCIRerunSend(ctx, task, j, target, failure)
		if errors.Is(err, errCIRerunDelegated) {
			// Concurrent losing local path: never fall through to repair.
			return true, nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if hotDetach(ctx, nil) {
				return false, ErrHotDetach
			}
			if errors.Is(err, store.ErrConflict) {
				// The row moved (candidate update, cancellation, another
				// admission): stop without routing a stale failure to repair.
				return true, nil
			}
			return false, err
		}
		_ = claimed
		// Pre-POST fresh remote recheck: one authenticated read of the
		// audited target AFTER the claim and BEFORE the local fence and the
		// single POST. A candidate move, an externally advanced attempt or
		// unknown evidence settles here with zero POSTs (read-before-write,
		// not provider atomicity: the window between this read and the POST
		// remains undocumented upstream).
		preObs, preErr := e.CIRerun.Observe(ctx, j.target())
		_ = preErr // a read error is unproven evidence, never a retry trigger
		switch classifyCIRerunPreSend(preObs, j.target()) {
		case ciPreSendResolved:
			e.clearCIRerunJournal(ctx, task, j)
			return true, nil
		case ciPreSendStop:
			e.clearCIRerunJournal(ctx, task, j)
			return true, nil
		case ciPreSendRed:
			e.clearCIRerunJournal(ctx, task, j)
			return false, nil
		case ciPreSendUnproven:
			// Unknown, pending or foreign evidence before the send: the
			// claimed slot stays (one bounded claim) and the ordinary
			// read-back reconcile settles it — never a blind reissue.
			due := time.Now().Add(e.cirerunPollInterval())
			if !j.ObsDeadline.IsZero() && j.ObsDeadline.Before(due) {
				due = j.ObsDeadline
			}
			if err := e.parkCIRerun(ctx, task, j, due); err != nil {
				return true, nil
			}
			return true, errTaskParked
		}
		// Local admission fence: rechecked after the remote recheck and
		// immediately before the single POST.
		fenced, ferr := e.cirerunAdmissionFence(ctx, task, j)
		if errors.Is(ferr, errCIRerunFenced) {
			// Stale local admission blocked the POST and the unsent claim
			// was released: stop without falling through to repair.
			return true, nil
		}
		if ferr != nil {
			return false, ferr
		}
		if !fenced {
			return true, nil
		}
		result, err := e.CIRerun.RequestRerun(ctx, j.target())
		if err == nil && result.Outcome == "refused" {
			// Definitive rejection or permission failure: never retry.
			return e.escalateCIRerun(ctx, task, j, failure,
				"CI 重跑请求被明确拒绝： "+github.SummarizeCause(result.Detail))
		}
		// started / advanced / unknown all reconcile through observation.
	}
	return false, nil
}

// journalPrevTarget reconstructs the previous exact attempt from the
// persisted prev fields for a crash-safe strictly-newer revalidation. The
// logical job key is stable across attempts, so the previous attempt keeps
// the current journal key.
func (j *ciRerunJournal) journalPrevTarget() *ciRerunTarget {
	return &ciRerunTarget{Repo: j.Repo, PRNumber: j.PRNumber, HeadSHA: j.HeadSHA,
		RunID: j.PrevRunID, OriginalAttempt: j.PrevAttempt, FailedJobID: j.PrevFailedJobID,
		JobKey: j.JobKey}
}

// adoptNext persists the strictly-newer proof and switches the episode to
// the newer exact attempt. It returns false when next is not a genuinely
// newer distinct attempt on the same candidate.
func (j *ciRerunJournal) adoptNext(t *ciRerunTarget) bool {
	prev := &ciRerunTarget{Repo: j.Repo, PRNumber: j.PRNumber, HeadSHA: j.HeadSHA,
		RunID: j.RunID, OriginalAttempt: j.OriginalAttempt, FailedJobID: j.FailedJobID,
		JobKey: j.JobKey}
	if !ciRerunStrictlyNewer(t, prev) {
		return false
	}
	j.PrevAttempt, j.PrevRunID, j.PrevFailedJobID = j.OriginalAttempt, j.RunID, j.FailedJobID
	j.adoptTarget(t)
	j.Adopted = true
	return true
}

// ciRerunStrictlyNewer reports whether next is a genuinely newer exact
// attempt of the same verified logical job on the same run and candidate:
// attempts correlate by the stable workflow/job key (the exact failed job
// ID is owned per attempt and stays bound to its own single POST), the
// exact job ID must differ, and zero run/attempt/job identities are never
// accepted. A second fresh claim needs exactly this.
func ciRerunStrictlyNewer(next, prev *ciRerunTarget) bool {
	if next == nil || prev == nil {
		return false
	}
	if next.Repo != prev.Repo || next.PRNumber != prev.PRNumber || next.HeadSHA != prev.HeadSHA {
		return false
	}
	if next.RunID == 0 || next.RunID != prev.RunID || next.JobKey == "" || next.JobKey != prev.JobKey {
		return false
	}
	if next.OriginalAttempt <= 0 || next.OriginalAttempt <= prev.OriginalAttempt {
		return false
	}
	return next.FailedJobID > 0 && next.FailedJobID != prev.FailedJobID
}

type ciRerunVerdict int

const (
	ciVerdictUnproven ciRerunVerdict = iota
	ciVerdictResolved
	ciVerdictRed
	ciVerdictStale
	ciVerdictStopped
)

type ciPreSendVerdict int

const (
	ciPreSendUnproven ciPreSendVerdict = iota
	ciPreSendProceed
	ciPreSendResolved
	ciPreSendRed
	ciPreSendStop
)

// classifyCIRerunPreSend classifies the fresh authenticated remote recheck
// performed after the send claim and before the local fence and the single
// POST. It never re-discovers: only the audited target's run and attempt
// evidence is read. The audited failure standing unchanged at the exact
// audited attempt is the one proceed verdict; anything newer is settled
// read-only (adopted, red or stopped) and anything unknown, foreign or
// pending parks without sending — a transport or unknown outcome before the
// send never produces a POST.

// classifyCIRerun turns one observation into a verdict. Evidence without
// the expected run ID or without a positive strictly newer attempt never
// resolves or turns red: a lower attempt (including its cancellation) is
// unknown, the original failure or a stale old-attempt green stays
// unproven, and only cancellation of the exact current attempt stops. A
// verdict requires run-ID-bound evidence and fresh candidate checks.
func classifyCIRerun(obs ciRerunObservation, target *ciRerunTarget) ciRerunVerdict {
	if obs.Mismatch {
		return ciVerdictStale
	}
	// Positively require the expected run ID: zero or foreign run IDs are
	// unbound evidence and never prove an outcome.
	if obs.RunID == 0 || obs.RunID != target.RunID {
		return ciVerdictUnproven
	}
	// A positive strictly newer attempt is required for resolved or red.
	if obs.Attempt <= 0 {
		return ciVerdictUnproven
	}
	if obs.Attempt < target.OriginalAttempt {
		// A lower attempt is unknown, cancellation included.
		return ciVerdictUnproven
	}
	if obs.Attempt == target.OriginalAttempt {
		if obs.Status == "cancelled" {
			// The exact current attempt shows a changed terminal status: stop.
			return ciVerdictStopped
		}
		// The original failure is still visible (or an old success is a
		// stale green): distinct from the expected newer attempt and
		// proof of nothing.
		return ciVerdictUnproven
	}
	switch obs.Status {
	case "success":
		if obs.CandidateGreen {
			return ciVerdictResolved
		}
		return ciVerdictUnproven // success without fresh candidate checks
	case "failure":
		return ciVerdictRed
	default: // pending, cancelled, indeterminate
		return ciVerdictUnproven
	}
}

func classifyCIRerunPreSend(obs ciRerunObservation, target *ciRerunTarget) ciPreSendVerdict {
	if obs.Mismatch {
		return ciPreSendStop
	}
	if obs.RunID == 0 || obs.RunID != target.RunID {
		return ciPreSendUnproven
	}
	if obs.Attempt <= 0 {
		return ciPreSendUnproven
	}
	if obs.Attempt < target.OriginalAttempt {
		return ciPreSendUnproven
	}
	if obs.Attempt == target.OriginalAttempt {
		switch obs.Status {
		case "failure":
			// The audited failure stands exactly as admitted: safe to send.
			return ciPreSendProceed
		case "cancelled":
			return ciPreSendStop
		default: // stale green, pending, indeterminate
			return ciPreSendUnproven
		}
	}
	// Strictly newer attempt is externally visible: settle read-only.
	switch {
	case obs.Status == "success" && obs.CandidateGreen:
		return ciPreSendResolved
	case obs.Status == "failure":
		return ciPreSendRed
	case obs.Status == "cancelled":
		return ciPreSendStop
	default:
		return ciPreSendUnproven
	}
}

// parkCIRerun persists the durable queue gate in the same CAS transaction
// as the journal: queued with the pinned reviewing phase and an absolute
// WaitDue the real claim path refuses before and clears on claim. No
// external failure episode, notification or slot retention is created.
func (e *Engine) parkCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal, due time.Time) error {
	return e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || !j.identityAccepted(latest) {
			return store.ErrConflict
		}
		saved := *j
		saved.Sends, saved.ObservedSends = max(latest.Sends, j.Sends), max(latest.ObservedSends, j.ObservedSends)
		saved.NextDue = due
		*j = saved
		current.CIRerunJSON = encodeCIRerunJournal(&saved)
		current.State, current.ResumeState, current.WaitDue = store.Queued, store.Reviewing, due
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		*task = current
		return nil
	})
}

// claimCIRerunSend is the single-winner send claim: inside one CAS
// transaction it rechecks admission, adopts the exact target identity,
// counts the send, arms the fixed inter-send delay and the absolute
// observation deadline. Only the transaction winner may POST.
func (e *Engine) claimCIRerunSend(ctx context.Context, task *store.Task, j *ciRerunJournal, target *ciRerunTarget, failure *ciFailure) (bool, error) {
	claimed := false
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest != nil && latest.Escalated {
			return store.ErrConflict
		}
		if latest == nil {
			latest = &ciRerunJournal{V: ciRerunJournalVersion, Cause: failure.summary}
		}
		if latest.Sends != j.Sends || latest.ObservedSends != j.ObservedSends {
			// Another winner already claimed or settled this exact send slot.
			return errCIRerunDelegated
		}
		if j.Adopted && !j.identityAccepted(latest) {
			return store.ErrConflict
		}
		if j.Adopted {
			// Carry the adoption proof from the in-memory adopted journal
			// when no park persisted it in between.
			latest.PrevAttempt, latest.PrevRunID, latest.PrevFailedJobID = j.PrevAttempt, j.PrevRunID, j.PrevFailedJobID
		}
		latest.adoptTarget(target)
		latest.Adopted = false
		latest.Generation = current.ExecutionGeneration
		latest.Sends++
		latest.NextSendAt = time.Now().Add(e.cirerunSendDelay())
		latest.ObsDeadline = time.Now().Add(e.cirerunWaitLimit())
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		*j = *latest
		*task = current
		claimed = true
		return nil
	})
	if errors.Is(err, errCIRerunDelegated) {
		return false, err
	}
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// saveCIRerunJournal persists journal progress under the candidate fence.
func (e *Engine) saveCIRerunJournal(ctx context.Context, task *store.Task, j *ciRerunJournal) error {
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || !j.identityAccepted(latest) {
			return store.ErrConflict
		}
		saved := *j
		saved.Sends, saved.ObservedSends = latest.Sends, max(latest.ObservedSends, j.ObservedSends)
		current.CIRerunJSON = encodeCIRerunJournal(&saved)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		*j = saved
		*task = current
		return nil
	})
	return err
}

// clearCIRerunJournal drops the episode journal once its outcome is proven
// (resolved, genuinely red with no fresh eligibility, stale or stopped),
// keeping every other field fenced.
func (e *Engine) clearCIRerunJournal(ctx context.Context, task *store.Task, j *ciRerunJournal) {
	_ = e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || !j.identityAccepted(latest) {
			return nil // already settled by the winner or a successor episode
		}
		current.CIRerunJSON = ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		*task = current
		return nil
	})
}

// cirerunAdmissionFence rechecks local task admission immediately before
// the single POST: the row must still be the same reviewing candidate, with
// no pending effect, the same execution generation the send was claimed
// under, and a live context. A stale fence releases the unsent claim so no
// phantom observation window or duplicate send survives, and reports
// handled so the caller never falls through to the repair flow.
func (e *Engine) cirerunAdmissionFence(ctx context.Context, task *store.Task, j *ciRerunJournal) (bool, error) {
	if e.cirerunPrePostHook != nil {
		e.cirerunPrePostHook()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if hotDetach(ctx, nil) {
		return false, ErrHotDetach
	}
	current, err := e.Store.Task(ctx, task.ID)
	if err != nil {
		return false, err
	}
	if current.State == store.Reviewing && current.PendingEffect == "" &&
		current.ExecutionGeneration == j.Generation && current.Revision == task.Revision {
		return true, nil
	}
	e.releaseCIRerunSend(ctx, task, j)
	return false, errCIRerunFenced
}

// releaseCIRerunSend withdraws a claimed but unsent send slot. It is safe
// because no remote write happened; if the claim cannot be proven the
// journal is left for the observation path, which never reissues blindly.
func (e *Engine) releaseCIRerunSend(ctx context.Context, task *store.Task, j *ciRerunJournal) {
	_ = e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || latest.identity() != j.identity() ||
			latest.Sends != j.Sends || latest.ObservedSends != j.ObservedSends {
			return nil
		}
		if latest.Sends > 0 {
			latest.Sends--
		}
		latest.NextSendAt = time.Time{}
		latest.ObsDeadline = time.Time{}
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		return tx.SaveTask(&current)
	})
}

// stopResumedCIRerun durably stops a resumed episode whose outstanding
// send remains unprovable past its observation deadline. The episode has
// already escalated once (exactly-once), so a second notice, another POST
// or the repair flow are each out; leaving the reviewing row unchanged
// would let the hot admission cycle relaunch the review forever. The
// ordinary reconcile pause of the current phase is the existing stop
// machinery: a single bounded redacted line naming the phase, the send
// count and the unproven result, with /resume as the only action. The
// journal — including the outstanding send — is preserved verbatim, so a
// later proven observation or a fresh eligibility still settles it.
func (e *Engine) stopResumedCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal, failure *ciFailure) (bool, error) {
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || !j.identityAccepted(latest) || !latest.Escalated {
			// The episode moved or was never escalated: the winner owns it.
			return errCIRerunDelegated
		}
		step := latest.Step
		if step == "" {
			step = "未知步骤"
		}
		runLink := latest.RunURL
		if runLink == "" {
			runLink = fmt.Sprintf("运行 %d", latest.RunID)
		}
		prompt := fmt.Sprintf(
			"代码审查阶段（code review）的 CI 重跑结果仍无法确认：PR #%d，HEAD %s。已发起 %d 次重跑，最近一次结果在观测窗口内未能证实（%s，工作流 %s，步骤 %s，重跑入口 %s）。"+
				"这是基础设施结果不可证，不计入代码修复轮次，也不会自动再次重跑；证据明确后可用 /resume 继续审查。",
			latest.PRNumber, latest.HeadSHA, latest.Sends, github.SummarizeCause(failure.summary), latest.WorkflowPath, step, runLink)
		// Journal verbatim: the outstanding send stays until positive
		// evidence proves or retires it.
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		current.State, current.ResumeState = store.Reconcile, store.Reviewing
		current.ReconcileReason = prompt
		current.ReconcileAction = ""
		current.WaitDue = time.Time{}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewReconcileAttention(current, prompt, nil); err != nil {
			return err
		}
		*task = current
		return nil
	})
	if errors.Is(err, errCIRerunDelegated) {
		// Another path owns the episode: handled, never repair.
		return true, nil
	}
	if err != nil {
		// The durable stop never committed. The unproven write must never
		// fall through to the repair flow (handled stays true), and the
		// cause surfaces once through the ordinary failure path: bounded,
		// redacted, phase-named — no replay, no second escalation.
		return true, fmt.Errorf("runner: review-phase CI rerun stop save failed: %s",
			github.SummarizeCause(err.Error()))
	}
	return true, nil
}

// escalateCIRerun performs the single targeted transactional escalation of
// one episode: NeedsInput with ResumeState=Reviewing, the journal marked,
// and a prompt naming the phase, the bounded redacted cause, the workflow
// step, the send attempts, the run link and the explicit tests-skipped vs
// failed wording, offering only recovery actions valid for this pause.
func (e *Engine) escalateCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal, failure *ciFailure, reason string) (bool, error) {
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || !j.identityAccepted(latest) || latest.Escalated {
			return errCIRerunDelegated
		}
		latest.Escalated = true
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		current.State, current.ResumeState = store.NeedsInput, store.Reviewing
		evidence := "失败证据显示测试运行失败"
		if latest.SkippedEvidence {
			evidence = "失败证据显示测试被跳过或运行器超时（基础设施形态，非断言失败）"
		}
		step := latest.Step
		if step == "" {
			step = "未知步骤"
		}
		runLink := latest.RunURL
		if runLink == "" {
			runLink = fmt.Sprintf("运行 %d", latest.RunID)
		}
		prompt := fmt.Sprintf(
			"代码审查阶段（code review）的 CI 重跑恢复需要人工确认：PR #%d，HEAD %s。%s。%s。工作流 %s，步骤 %s，重跑入口 %s。"+
				"这是基础设施恢复额度用尽或结果不可证，不计入代码修复轮次。请检查运行证据后回复处理指示；"+
				"证据可证时可用 /resume 继续审查。",
			latest.PRNumber, latest.HeadSHA, reason, evidence, latest.WorkflowPath, step, runLink)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewAttention(current, store.NeedsInput, prompt); err != nil {
			return err
		}
		*task = current
		return nil
	})
	if errors.Is(err, errCIRerunDelegated) {
		return true, nil
	}
	if err != nil {
		// The episode stays unproven; the original flow reports the cause.
		return false, nil
	}
	return true, nil
}
