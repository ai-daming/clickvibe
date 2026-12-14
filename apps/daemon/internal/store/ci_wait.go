package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Durable hosted-CI wait record (issue #515).
//
// A hosted GitHub CI wait is healthy progress, not an external-service
// outage: while required checks of the exact frozen candidate are still
// pending, the task parks itself in the legacy queued state with its
// interrupted phase pinned in resume_state (exactly like the #454 external
// wait), releases its concurrency slot, and is re-admitted automatically by
// the existing due gate when the next poll is due.
//
// The CIWait record is deliberately distinct from ExternalWait/WaitEpisode:
// it never produces task.wait_notice events, never joins a needs-human
// cause group, and never widens a retry-now or cancel surface. Escalation
// (a stalled wait, missing evidence, or the overall cap) is a plain
// reconcile pause in the current phase rendered by the existing recovery
// policy — no new recovery command.

// CIWaitPhase names the active phase a hosted-CI wait parks.
const (
	CIWaitReviewing = Reviewing
	CIWaitMerging   = Merging
)

// CIWait is the durable record of one hosted-CI wait episode.
type CIWait struct {
	// Phase is the interrupted active phase the admission restores:
	// "reviewing" or "merging".
	Phase string `json:"phase"`
	// PRNumber is the PR whose checks the wait follows.
	PRNumber int `json:"pr_number"`
	// HeadSHA is the candidate the wait is bound to; a different head
	// retires the record.
	HeadSHA string `json:"head_sha"`
	// BaseSHA and BaseBranch pin the frozen review baseline; either moving
	// retires the record.
	BaseSHA    string `json:"base_sha"`
	BaseBranch string `json:"base_branch"`
	// IssueDigest and PRDigest bind the frozen Issue contract and PR
	// title/body snapshots. Empty digests keep the legacy unbound shape.
	IssueDigest string `json:"issue_digest,omitempty"`
	PRDigest    string `json:"pr_digest,omitempty"`
	// Reason is the bounded single-line redacted wait cause shown to
	// humans while waiting.
	Reason string `json:"reason"`
	// Observation is the normalized fingerprint of the latest pending
	// check snapshot; a changed fingerprint advances LastProgressAt.
	Observation string `json:"observation,omitempty"`
	// FirstPendingAt is the first observed pending instant of this wait
	// episode, including any in-slot local window before the first park.
	// The overall cap and the diagnostic elapsed time read it.
	FirstPendingAt time.Time `json:"first_pending_at"`
	// LastProgressAt is the latest observed check-state change of this
	// episode; the no-progress bound reads it. It equals FirstPendingAt
	// until a fresh snapshot beyond the first pending state is observed.
	LastProgressAt time.Time `json:"last_progress_at"`
	// Attempts counts claims of this episode (a claim is an attempt, not
	// recovery — the same convention as the #454 episode).
	Attempts int `json:"attempts"`
	// KnownFailures carries the failed check names observed while the
	// snapshot still reported pending (mixed known failure / in flight).
	// Failure evidence is diagnosis only until a fresh snapshot confirms
	// the gate failure; it never routes a repair from here.
	KnownFailures []CICheckState `json:"known_failures,omitempty"`
	// Unfinished carries the checks that had not completed in the latest
	// pending snapshot.
	Unfinished []CICheckState `json:"unfinished,omitempty"`
	// DeferredReview, when set, is the validated reviewer APPROVE result
	// discovered while checks were still pending. It is frozen with the
	// exact binding and provenance (run id, stored attempt, PR/Issue
	// digests) it was validated against; a resume that still matches every
	// binding applies it exactly once through the ordinary review outcome
	// transaction instead of re-running the Reviewer or re-incrementing the
	// review round.
	DeferredReview *DeferredReview `json:"deferred_review,omitempty"`
}

// DeferredReview is the validated-but-unapplied reviewer outcome a hosted
// CI wait carries across admissions and restarts. The direct reviewer path
// keeps its raw verdict text here; the detached path already persists the
// same text in its frozen continuation sidecar, so the record keeps only
// the provenance pointer plus the raw text needed to re-parse the verdict
// after the detached turn cleans up. Publication stays exactly-once: the
// ordinary review commit transaction consumes it with the recorded run id
// and clears the wait record.
type DeferredReview struct {
	Text        string `json:"text,omitempty"`
	PRDigest    string `json:"pr_digest"`
	IssueDigest string `json:"issue_digest,omitempty"`
	RunID       int64  `json:"run_id"`
	Attempt     int    `json:"attempt"`
}

// CICheckState is one bounded, redacted check observation.
type CICheckState struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion,omitempty"`
	Status     string `json:"status,omitempty"`
}

// validCIWaitPhase accepts exactly the active phases a hosted-CI wait may
// park: review waits in reviewing, merge guards wait in merging.
func validCIWaitPhase(phase string) bool {
	return phase == CIWaitReviewing || phase == CIWaitMerging
}

// sanitizeCICheck bounds one check name/field to the shared single-line
// presentation vocabulary; the producer redacts, the store defensively
// folds and bounds so any caller stays within the persisted shape.
func sanitizeCICheck(value string) string {
	line := strings.Join(strings.Fields(value), " ")
	runes := []rune(line)
	if len(runes) <= maxWaitCauseRunes {
		return line
	}
	return string(runes[:maxWaitCauseRunes-1]) + "…"
}

func sanitizeCIChecks(checks []CICheckState) []CICheckState {
	if len(checks) == 0 {
		return nil
	}
	const maxChecks = 6
	if len(checks) > maxChecks {
		checks = append(append([]CICheckState{}, checks[:maxChecks]...), CICheckState{Name: "additional checks omitted"})
	}
	out := make([]CICheckState, 0, len(checks))
	for _, check := range checks {
		out = append(out, CICheckState{
			Name: sanitizeCICheck(check.Name), Conclusion: sanitizeCICheck(check.Conclusion),
			Status: sanitizeCICheck(check.Status),
		})
	}
	return out
}

// validCIWait checks the persisted shape of one record at the write
// boundary: phase, PR identity, frozen baseline, bounded reason and
// explicit instants are all required.
func validCIWait(record *CIWait) error {
	if record == nil || !validCIWaitPhase(record.Phase) {
		return ErrConflict
	}
	if record.PRNumber <= 0 || strings.TrimSpace(record.HeadSHA) == "" ||
		strings.TrimSpace(record.BaseSHA) == "" || strings.TrimSpace(record.BaseBranch) == "" {
		return ErrConflict
	}
	if strings.TrimSpace(record.Reason) == "" || strings.ContainsAny(record.Reason, "\r\n") ||
		len([]rune(record.Reason)) > maxWaitCauseRunes {
		return ErrConflict
	}
	if record.FirstPendingAt.IsZero() || record.LastProgressAt.IsZero() ||
		record.LastProgressAt.Before(record.FirstPendingAt) || record.Attempts <= 0 {
		return ErrConflict
	}
	if record.DeferredReview != nil && (record.DeferredReview.RunID < 0 ||
		record.DeferredReview.Attempt <= 0 || record.DeferredReview.PRDigest == "" ||
		strings.TrimSpace(record.DeferredReview.Text) == "") {
		return ErrConflict
	}
	return nil
}

// ParkCIWait parks the caller's observed active task onto a hosted-CI wait
// inside the caller's transaction, guarded by the same revision and
// execution generation as the external-wait park. priorRecord (when
// non-nil) is the episode this admission consumed: the park keeps its
// first-pending instant, attempt count and progress stamp; the runner
// advances the progress stamp only when a fresh snapshot changed. A nil
// priorRecord starts a fresh episode.
func (tx *Tx) ParkCIWait(expected Task, phase string, priorRecord *CIWait, record *CIWait, due time.Time) (Task, error) {
	current, err := tx.Task(expected.ID)
	if err != nil {
		return Task{}, err
	}
	if current.Revision != expected.Revision || current.ExecutionGeneration != expected.ExecutionGeneration {
		return current, ErrConflict
	}
	if !IsActive(current.State) || current.State != phase || current.PendingEffect != "" {
		return current, ErrConflict
	}
	if current.ExternalWait != nil || !current.WaitDue.IsZero() {
		return current, ErrConflict
	}
	if err := validCIWait(record); err != nil {
		return current, err
	}
	record.KnownFailures = sanitizeCIChecks(record.KnownFailures)
	record.Unfinished = sanitizeCIChecks(record.Unfinished)
	record.Reason = sanitizeCICheck(record.Reason)
	if err := validCIWait(record); err != nil {
		return current, err
	}
	// A healthy pending park after a consumed external episode ends that
	// episode: the overlay is already gone (guard above), so its leftover
	// bookkeeping — including notification stamps — retires here instead of
	// leaking into the hosted-CI wait family. The CI episode's own clock
	// comes from priorRecord and is not reset by the external interlude.
	if priorRecord != nil {
		if err := validCIWait(priorRecord); err != nil {
			return current, err
		}
		record.FirstPendingAt = priorRecord.FirstPendingAt
		if record.LastProgressAt.IsZero() || record.LastProgressAt.Before(priorRecord.LastProgressAt) {
			record.LastProgressAt = priorRecord.LastProgressAt
		}
		record.Attempts = priorRecord.Attempts + 1
	}
	if due.Before(record.LastProgressAt) {
		return current, ErrConflict
	}
	current.CIWait = record
	current.WaitEpisode = nil
	current.WaitDue = due
	current.State = Queued
	current.ResumeState = phase
	if err := tx.SaveTask(&current); err != nil {
		return current, err
	}
	return current, nil
}

// ParkCIWait parks an active task onto a hosted-CI wait in its own
// transaction.
func (s *Store) ParkCIWait(ctx context.Context, expected Task, phase string, prior *CIWait,
	record *CIWait, due time.Time,
) (Task, error) {
	var parked Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		parked, err = tx.ParkCIWait(expected, phase, prior, record, due)
		return err
	})
	return parked, err
}

// RetireCIWait clears the hosted-CI wait record of a parked task inside
// the caller's transaction. The guard is the caller's verified snapshot: a
// moved row conflicts instead of silently dropping another owner's
// evidence.
func (tx *Tx) RetireCIWait(expected Task) (Task, error) {
	current, err := tx.Task(expected.ID)
	if err != nil {
		return Task{}, err
	}
	if current.Revision != expected.Revision || current.ExecutionGeneration != expected.ExecutionGeneration {
		return current, ErrConflict
	}
	if current.CIWait == nil {
		return current, ErrConflict
	}
	current.CIWait = nil
	current.WaitDue = time.Time{}
	if err := tx.SaveTask(&current); err != nil {
		return current, err
	}
	return current, nil
}

// RetireCIWait clears one hosted-CI wait record in its own transaction.
func (s *Store) RetireCIWait(ctx context.Context, expected Task) (Task, error) {
	var retired Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		retired, err = tx.RetireCIWait(expected)
		return err
	})
	return retired, err
}

// Stalled reports whether the wait observed no fresh check-state progress
// for stall.
func (w *CIWait) Stalled(now time.Time, stall time.Duration) bool {
	return now.Sub(w.LastProgressAt) >= stall
}

// OverCap reports whether the episode exceeded the overall wait cap
// regardless of progress.
func (w *CIWait) OverCap(now time.Time, cap time.Duration) bool {
	return now.Sub(w.FirstPendingAt) >= cap
}

// NoEvidence reports whether the latest pending observation recorded no
// expected failure or unfinished check at all for at least missing. An
// unrelated optional result never satisfies the missing-evidence bound
// because it never enters KnownFailures or Unfinished.
func (w *CIWait) NoEvidence(now time.Time, missing time.Duration) bool {
	return len(w.KnownFailures) == 0 && len(w.Unfinished) == 0 &&
		now.Sub(w.FirstPendingAt) >= missing
}

// CIWaitReason renders the bounded single-line redacted healthy wait
// cause: phase, elapsed wait since the first observed pending state, known
// failures and unfinished checks.
func CIWaitReason(record *CIWait, now time.Time) string {
	phase := "reviewing"
	if record.Phase == CIWaitMerging {
		phase = "merging"
	}
	elapsed := now.Sub(record.FirstPendingAt).Round(time.Second)
	line := fmt.Sprintf("托管 GitHub CI 等待中（阶段 %s，已等待 %s", phase, elapsed)
	if failures := ciCheckList(record.KnownFailures); failures != "" {
		line += "，已知失败检查：" + failures
	}
	if unfinished := ciCheckList(record.Unfinished); unfinished != "" {
		line += "，未完成检查：" + unfinished
	}
	return line + "）"
}

// EscalateCIWait converts a stalled, evidence-less or over-cap hosted-CI
// wait into the ordinary reconcile pause of its phase, inside the caller's
// transaction. It accepts both the parked queued shape and the resumed
// active attempt of the same phase (the fresh read has already happened).
// The prompt carries phase, elapsed wait, known failures and unfinished
// checks in one bounded redacted line; it never embeds commands — the
// existing recovery policy renders the phase-valid actions. The pinned
// resume state is preserved and the pending-effect journal is untouched.
func (tx *Tx) EscalateCIWait(expected Task, record *CIWait, now time.Time, capHead, cause string) (Task, string, error) {
	current, err := tx.Task(expected.ID)
	if err != nil {
		return Task{}, "", err
	}
	if current.Revision != expected.Revision || current.ExecutionGeneration != expected.ExecutionGeneration {
		return current, "", ErrConflict
	}
	if record == nil || current.PendingEffect != "" {
		return current, "", ErrConflict
	}
	active := current.State == record.Phase
	parked := current.State == Queued && current.ResumeState == record.Phase
	if !active && !parked {
		return current, "", ErrConflict
	}
	if err := validCIWait(record); err != nil {
		return current, "", err
	}
	record.Reason = sanitizeCICheck(record.Reason)
	prompt := CIWaitEscalationPrompt(record, now, capHead, cause)
	current.CIWait = nil
	current.WaitDue = time.Time{}
	current.State = Reconcile
	current.ResumeState = record.Phase
	current.ReconcileReason = prompt
	current.ReconcileAction = ""
	if err := tx.SaveTask(&current); err != nil {
		return current, "", err
	}
	if err := tx.NewReconcileAttention(current, prompt, nil); err != nil {
		return current, "", err
	}
	return current, prompt, nil
}

// EscalateCIWait escalates one hosted-CI wait in its own transaction,
// returning the task and the persisted prompt.
func (s *Store) EscalateCIWait(ctx context.Context, expected Task, record *CIWait, now time.Time,
	capHead, cause string,
) (Task, string, error) {
	var escalated Task
	var prompt string
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		escalated, prompt, err = tx.EscalateCIWait(expected, record, now, capHead, cause)
		return err
	})
	return escalated, prompt, err
}

// CIWaitEscalationPrompt renders the bounded single-line escalation
// diagnostic: phase, elapsed wait, known failures and unfinished checks,
// plus the escalation cause. The phase name is fixed vocabulary; check
// names and conclusions are already bounded and redacted at the park.
func CIWaitEscalationPrompt(record *CIWait, now time.Time, capHead, cause string) string {
	phase := "review"
	if record.Phase == CIWaitMerging {
		phase = "merge"
	}
	elapsed := now.Sub(record.FirstPendingAt).Round(time.Second)
	line := capHead + "：托管 GitHub CI 等待已暂停（阶段 " + phase + "，已等待 " +
		elapsed.String() + "，原因：" + cause + "）"
	if failures := ciCheckList(record.KnownFailures); failures != "" {
		line += "；已知失败检查：" + failures
	}
	if unfinished := ciCheckList(record.Unfinished); unfinished != "" {
		line += "；未完成检查：" + unfinished
	}
	return line
}

// ciCheckList renders at most the recorded bounded checks, joined with
// "、" and trailing "…" when the store already truncated the list.
func ciCheckList(checks []CICheckState) string {
	if len(checks) == 0 {
		return ""
	}
	parts := make([]string, 0, len(checks))
	omitted := false
	for _, check := range checks {
		if check.Name == "additional checks omitted" {
			omitted = true
			continue
		}
		state := check.Conclusion
		if state == "" {
			state = check.Status
		}
		if state != "" {
			parts = append(parts, check.Name+" ("+state+")")
		} else {
			parts = append(parts, check.Name)
		}
	}
	line := strings.Join(parts, "、")
	if omitted {
		line += "…"
	}
	return line
}

// MatchesBinding reports whether the record still describes the caller's
// live binding: same phase, PR, candidate head, frozen base, branch and,
// when recorded, contract/PR digests. Anything else retires the record
// before the resume acts.
func (w *CIWait) MatchesBinding(phase string, task Task, head, baseSHA, baseBranch, prDigest, issueDigest string) bool {
	return w != nil && w.Phase == phase && w.PRNumber == task.PRNumber &&
		w.HeadSHA == head && w.BaseSHA == baseSHA &&
		w.BaseBranch == baseBranch &&
		(w.PRDigest == "" || w.PRDigest == prDigest) &&
		(w.IssueDigest == "" || w.IssueDigest == issueDigest)
}
