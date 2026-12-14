package runner

// Review-phase CI rerun orchestration (issue #517).
//
// Before the existing CI repair counter/handoff runs, an eligible
// infrastructure failure of the required checks on the exact reviewed
// candidate can be repaired by rerunning the exact failed workflow job:
//   - the durable journal lives in Task.CIRerunJSON (store v39, opaque to
//     every other stage);
//   - admission and the exact repo/PR/head/original attempt/failed job
//     identity are persisted before the first send, and only one
//     transaction winner may send for any exact attempt, even under
//     concurrent callbacks;
//   - remote writes are single-attempt; an uncertain outcome is reconciled
//     by reading the exact run's latest attempt, never by reissuing the
//     POST while the original attempt is still visible;
//   - initial zero/unknown observation outcomes are fail-closed;
//   - a resolved rerun keeps the last approved review (ReviewedSHA /
//     ReviewReport stay intact) so re-entry passes the ordinary fresh
//     gates without a duplicate Reviewer turn or approval;
//   - a genuinely red rerun, an ineligible failure and a true code failure
//     fall through to the original repair flow unchanged;
//   - an infrastructure retry or its exhaustion never charges
//     CIRepairRounds; effect uncertainty, definitive rejection and
//     exhaustion each get exactly one transactional escalation per episode
//     with valid existing recovery actions only.
//
// The gateway is the private, testable boundary in front of the typed
// GitHub adapter (evaluate / observe / exact failed-job single POST). The
// engine field is nil until the adapter lands; a nil gateway preserves the
// original flow byte for byte. No live GitHub code lives here.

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
	// ciRerunMaxSends bounds the daemon-issued rerun POSTs per candidate
	// episode. Shared with the Lead and the Actions adapter.
	ciRerunMaxSends = 2
	// ciRerunSendDelay is the fixed delay between two rerun sends of one
	// episode. Shared with the Lead and the Actions adapter.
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

// ciRerunTarget is the admitted immutable rerun identity the gateway
// evaluated from live evidence. Every field participates in the journal's
// single-winner identity.
type ciRerunTarget struct {
	Repo            string
	PRNumber        int
	HeadSHA         string
	BaseBranch      string
	RunID           int64
	OriginalAttempt int
	FailedJobID     int64
	WorkflowPath    string
	Step            string
	RunURL          string
	// SkippedEvidence marks a sanitized #636-shaped failure: tests were
	// skipped or the runner timed out, parallel browser jobs succeeded and
	// only the aggregate went red. It selects the escalation wording.
	SkippedEvidence bool
}

// ciRerunObservation is one pure read of the exact target run's latest
// attempt plus the live candidate's required checks. Zero values are
// unknown and fail closed.
type ciRerunObservation struct {
	// Attempt is the exact target run's latest attempt number; zero means
	// the read could not correlate an attempt.
	Attempt int
	// Status is "pending", "success" or "failure"; empty is indeterminate.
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
	// the original repair flow).
	Evaluate(ctx context.Context, repo config.Repo, prNumber int, head, summary string) (*ciRerunTarget, bool, error)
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
// Task.CIRerunJSON for one rerun episode of one exact attempt.
type ciRerunJournal struct {
	V               int       `json:"v"`
	Repo            string    `json:"repo"`
	PRNumber        int       `json:"pr_number"`
	HeadSHA         string    `json:"head_sha"`
	BaseBranch      string    `json:"base_branch,omitempty"`
	RunID           int64     `json:"run_id,omitempty"`
	OriginalAttempt int       `json:"original_attempt,omitempty"`
	FailedJobID     int64     `json:"failed_job_id,omitempty"`
	WorkflowPath    string    `json:"workflow_path,omitempty"`
	Step            string    `json:"step,omitempty"`
	RunURL          string    `json:"run_url,omitempty"`
	SkippedEvidence bool      `json:"skipped_evidence,omitempty"`
	Cause           string    `json:"cause,omitempty"`
	Sends           int       `json:"sends"`
	ObservedSends   int       `json:"observed_sends"`
	NextSendAt      time.Time `json:"next_send_at,omitempty"`
	Escalated       bool      `json:"escalated,omitempty"`
}

// identity fingerprints the exact attempt the journal owns. Any field
// change means the journal is stale and needs its own distinct claim.
func (j *ciRerunJournal) identity() string {
	return fmt.Sprintf("%s#%d@%s/run%d/attempt%d/job%d", j.Repo, j.PRNumber, j.HeadSHA,
		j.RunID, j.OriginalAttempt, j.FailedJobID)
}

func (j *ciRerunJournal) matchesTarget(t *ciRerunTarget) bool {
	return t != nil && j.Repo == t.Repo && j.PRNumber == t.PRNumber && j.HeadSHA == t.HeadSHA &&
		j.RunID == t.RunID && j.OriginalAttempt == t.OriginalAttempt && j.FailedJobID == t.FailedJobID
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

func (j *ciRerunJournal) target() *ciRerunTarget {
	return &ciRerunTarget{Repo: j.Repo, PRNumber: j.PRNumber, HeadSHA: j.HeadSHA,
		BaseBranch: j.BaseBranch, RunID: j.RunID, OriginalAttempt: j.OriginalAttempt,
		FailedJobID: j.FailedJobID, WorkflowPath: j.WorkflowPath, Step: j.Step,
		RunURL: j.RunURL, SkippedEvidence: j.SkippedEvidence}
}

// errCIRerunDelegated marks a same-identity journal that another admission
// already owns: this callback must not send and must not escalate.
var errCIRerunDelegated = errors.New("ci rerun: another admission owns this episode")

// ciRerunDrives is the process-local live-driver registry: within one
// daemon process only one goroutine drives an episode identity, so a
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
// state (Reviewing after a resolved rerun, NeedsInput after an escalation)
// and the caller continues from it; handled=false preserves the original
// repair flow byte for byte. cause==nil is never handled.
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

	target, eligible, err := e.CIRerun.Evaluate(ctx, repo, failure.prNumber, failure.head, failure.summary)
	if err != nil || !eligible {
		// Evidence-unavailable or ineligible: fail closed to the original flow.
		return false, nil
	}
	// The journal is read from a fresh local row: a slow remote evaluation
	// must not miss a journal another admission persisted in between. The
	// candidate fence below still compares the caller's frozen snapshot.
	journalSource := task.CIRerunJSON
	if row, rowErr := e.Store.Task(ctx, task.ID); rowErr == nil {
		journalSource = row.CIRerunJSON
	}
	journal := decodeCIRerunJournal(journalSource)
	if journal != nil && journal.Escalated {
		// The escalation settled this episode; an explicit continuation
		// (human reply admitted this task back to Reviewing) opens a fresh
		// episode with its own distinct claim.
		journal = nil
	}
	if journal != nil && !journal.matchesTarget(target) {
		// A journal for another exact attempt is stale: a new send needs
		// fresh proof and its own distinct claim.
		journal = nil
	}
	if journal == nil {
		journal, err = e.openCIRerunJournal(ctx, task, target, failure)
		if errors.Is(err, errCIRerunDelegated) {
			// A concurrent admission drives this exact attempt: this
			// callback must not send or escalate; the ordinary review wait
			// observes the rerun.
			return true, nil
		}
		if err != nil {
			// Fenced by cancellation, candidate update or admission: the
			// original flow owns the outcome, exactly as without #517.
			return false, nil
		}
	}
	return e.driveCIRerun(ctx, task, journal, failure)
}

// openCIRerunJournal persists admission and the exact identity before the
// first send, fenced by the same candidate review fence the repair handoff
// uses. A journal that already exists for the same exact attempt delegates
// to its owner instead of duplicating a send.
func (e *Engine) openCIRerunJournal(ctx context.Context, task *store.Task, target *ciRerunTarget, failure *ciFailure) (*ciRerunJournal, error) {
	var opened *ciRerunJournal
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		if existing := decodeCIRerunJournal(current.CIRerunJSON); existing != nil {
			if existing.matchesTarget(target) {
				return errCIRerunDelegated
			}
		}
		j := &ciRerunJournal{V: ciRerunJournalVersion, Repo: target.Repo, PRNumber: target.PRNumber,
			HeadSHA: target.HeadSHA, BaseBranch: target.BaseBranch, RunID: target.RunID,
			OriginalAttempt: target.OriginalAttempt, FailedJobID: target.FailedJobID,
			WorkflowPath: target.WorkflowPath, Step: target.Step, RunURL: target.RunURL,
			SkippedEvidence: target.SkippedEvidence, Cause: failure.summary}
		current.CIRerunJSON = encodeCIRerunJournal(j)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		opened = j
		return nil
	})
	if err != nil {
		return nil, err
	}
	return opened, nil
}

// claimCIRerunSend is the single-winner send claim: inside one CAS
// transaction it rechecks admission, counts the send and arms the fixed
// delay for any successor. Only the transaction winner may POST.
func (e *Engine) claimCIRerunSend(ctx context.Context, task *store.Task, j *ciRerunJournal) (bool, error) {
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
		if latest == nil || latest.identity() != j.identity() || latest.Escalated {
			return store.ErrConflict
		}
		if latest.Sends != j.Sends || latest.ObservedSends != j.ObservedSends {
			// Another winner already claimed or settled this exact send.
			return errCIRerunDelegated
		}
		latest.Sends++
		latest.NextSendAt = time.Now().Add(e.cirerunSendDelay())
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		*j = *latest
		claimed = true
		return nil
	})
	if errors.Is(err, errCIRerunDelegated) {
		return false, nil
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
		if latest == nil || latest.identity() != j.identity() {
			return store.ErrConflict
		}
		saved := *j
		saved.Sends, saved.ObservedSends = latest.Sends, max(latest.ObservedSends, j.ObservedSends)
		current.CIRerunJSON = encodeCIRerunJournal(&saved)
		*j = saved
		return tx.SaveTask(&current)
	})
	return err
}

// clearCIRerunJournal drops the episode journal once its outcome is proven
// (resolved, genuinely red or stale), keeping every other field fenced.
func (e *Engine) clearCIRerunJournal(ctx context.Context, task *store.Task, j *ciRerunJournal) {
	_ = e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || latest.identity() != j.identity() {
			return nil // already settled by the winner or a successor episode
		}
		current.CIRerunJSON = ""
		return tx.SaveTask(&current)
	})
}

type ciRerunOutcome int

const (
	ciRerunOutcomePending ciRerunOutcome = iota // window elapsed without a proven verdict
	ciRerunOutcomeResolved                      // newer attempt succeeded, candidate fresh green
	ciRerunOutcomeRed                           // newer attempt genuinely failed again
	ciRerunOutcomeStale                         // candidate mismatch: stop stale recovery
)

// observeCIRerun bounds one observation window with the ordinary CI poll
// settings. Old-attempt failures stay distinct from newer-attempt pending
// or terminal outcomes and never prove that a POST did not happen.
func (e *Engine) observeCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal) ciRerunOutcome {
	interval, limit := e.CIPollInterval, e.CIWaitLimit
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if limit <= 0 {
		limit = 15 * time.Minute
	}
	deadline := time.Now().Add(limit)
	target := j.target()
	for {
		obs, err := e.CIRerun.Observe(ctx, target)
		if err == nil {
			if obs.Mismatch {
				return ciRerunOutcomeStale
			}
			switch obs.Status {
			case "success":
				if obs.Attempt > j.OriginalAttempt && obs.CandidateGreen {
					return ciRerunOutcomeResolved
				}
				if obs.Attempt > 0 && obs.CandidateGreen {
					// A stale attempt cannot prove freshness on its own;
					// only the live candidate's fresh green does.
					return ciRerunOutcomeResolved
				}
			case "failure":
				if obs.Attempt > j.OriginalAttempt {
					return ciRerunOutcomeRed
				}
				// Still seeing the original attempt failure is not proof
				// that an ambiguous write did not happen: keep observing.
			case "pending":
				// keep polling
			}
		}
		if time.Now().After(deadline) {
			return ciRerunOutcomePending
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ciRerunOutcomePending
		case <-timer.C:
		}
	}
}

// driveCIRerun owns one episode: send (single-winner claim), observe
// bounded, retry once after the fixed delay, escalate exactly once on
// uncertainty, definitive rejection or exhaustion.
func (e *Engine) driveCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal, failure *ciFailure) (bool, error) {
	release, delegated := ciRerunLiveDrives.enterDrive(j.identity())
	defer release()
	if delegated {
		// A concurrent callback: the live driver owns the sends and the
		// escalation; this callback parks the task in the ordinary review
		// wait without sending or escalating.
		return true, nil
	}
	for {
		// A send whose outcome was never observed is reconciled by reading
		// the exact run first; the POST is never reissued based on the
		// original attempt still being visible.
		if j.Sends > j.ObservedSends {
			outcome := e.observeCIRerun(ctx, task, j)
			j.ObservedSends = j.Sends
			switch outcome {
			case ciRerunOutcomeResolved:
				e.clearCIRerunJournal(ctx, task, j)
				return true, nil
			case ciRerunOutcomeRed, ciRerunOutcomeStale:
				e.clearCIRerunJournal(ctx, task, j)
				return false, nil
			}
			if err := e.saveCIRerunJournal(ctx, task, j); err != nil {
				return false, nil
			}
		}
		if j.Sends >= ciRerunMaxSends {
			// Exhaustion with an unproven outcome: one transactional
			// escalation per episode, fail-closed.
			return e.escalateCIRerun(ctx, task, j, failure,
				fmt.Sprintf("已发起 %d 次 CI 重跑，最近一次结果仍无法确认", j.Sends))
		}
		if !j.NextSendAt.IsZero() {
			if delay := time.Until(j.NextSendAt); delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return false, ctx.Err()
				case <-timer.C:
				}
			}
		}
		claimed, err := e.claimCIRerunSend(ctx, task, j)
		if err != nil || !claimed {
			// Fenced or delegated: the original flow owns the outcome.
			return false, nil
		}
		// Final admission recheck just before the POST: the fence above is
		// the durable claim; a moved row between claim and POST is caught by
		// the observation fence below.
		result, err := e.CIRerun.RequestRerun(ctx, j.target())
		if err == nil && result.Outcome == "refused" {
			// Definitive rejection or permission failure: never retry.
			return e.escalateCIRerun(ctx, task, j, failure,
				"CI 重跑请求被明确拒绝： "+github.SummarizeCause(result.Detail))
		}
		outcome := e.observeCIRerun(ctx, task, j)
		j.ObservedSends = j.Sends
		switch outcome {
		case ciRerunOutcomeResolved:
			e.clearCIRerunJournal(ctx, task, j)
			return true, nil
		case ciRerunOutcomeRed, ciRerunOutcomeStale:
			e.clearCIRerunJournal(ctx, task, j)
			return false, nil
		}
		if err := e.saveCIRerunJournal(ctx, task, j); err != nil {
			return false, nil
		}
	}
}

// escalateCIRerun performs the single targeted transactional escalation of
// one episode: NeedsInput with ResumeState=Reviewing, the journal marked,
// and a prompt naming the phase, the bounded redacted cause, the workflow
// step, the send attempts, the run link and the explicit tests-skipped vs
// failed wording, offering only recovery actions valid for this pause.
func (e *Engine) escalateCIRerun(ctx context.Context, task *store.Task, j *ciRerunJournal, failure *ciFailure, reason string) (bool, error) {
	escalated := false
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !sameCIReview(&current, task) {
			return store.ErrConflict
		}
		latest := decodeCIRerunJournal(current.CIRerunJSON)
		if latest == nil || latest.identity() != j.identity() || latest.Escalated {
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
		current.CIRerunJSON = encodeCIRerunJournal(latest)
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if err := tx.NewAttention(current, store.NeedsInput, prompt); err != nil {
			return err
		}
		escalated = true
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
	_ = escalated
	return true, nil
}
