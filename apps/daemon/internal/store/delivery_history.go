package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// TaskDeliveryRound is one finished partial-delivery round of a task, kept as
// the durable record of what that round delivered (issue #478). The current
// round is never in the history: it starts as a fresh queued task and joins
// the history only when its partial delivery merges and the human starts the
// next round. The wire contract with the console client pins every member:
// round and pr_number are positive, pr_url is non-empty, remaining and
// deferred are absent rather than empty, and merged_at is a non-empty
// RFC3339 instant.
type TaskDeliveryRound struct {
	// Round is the one-based number of the finished round.
	Round int `json:"round"`
	// PRNumber and PRURL identify the pull request that carried the round.
	PRNumber int    `json:"pr_number"`
	PRURL    string `json:"pr_url"`
	// Remaining is the Lead-written Markdown list of the acceptance work the
	// round did not deliver, as recorded in the partial-delivery agreement.
	Remaining string `json:"remaining,omitempty"`
	// Deferred names the declared evidence the human agreed to defer in that
	// round; absent when the round deferred nothing.
	Deferred []string `json:"deferred,omitempty"`
	// MergedAt is the instant the round's terminal merge save committed.
	MergedAt time.Time `json:"merged_at"`
}

// ContinueUnavailableError refuses a continue action for a task that is not a
// merged partial delivery. It wraps ErrConflict — the refusal is a state
// conflict — and carries the task's phase for the bounded client-facing
// message, which the Control API maps to 409 continue_unavailable.
type ContinueUnavailableError struct {
	State string
}

func (e *ContinueUnavailableError) Error() string {
	return ContinueUnavailableMessage(e.State)
}

func (e *ContinueUnavailableError) Unwrap() error { return ErrConflict }

// ContinueUnavailableMessage renders the fixed single-line refusal that names
// the task's phase. It is shown to clients verbatim: no internal details.
func ContinueUnavailableMessage(state string) string {
	return "Only a merged partial delivery can start another round; this task is " + state + "."
}

// partialRoundRepoSlug validates an owner/repo repository identity for the
// pull-request link of a finished round. It matches the slug shape the
// reconcile notification link renders from.
var partialRoundRepoSlug = regexp.MustCompile(`^[a-zA-Z0-9]+(?:-[a-zA-Z0-9]+)*/[a-zA-Z0-9_.-]+$`)

// partialRoundPRURL renders the public pull-request link of a finished round
// from the task's stored URL, falling back to the canonical
// github.com/<owner>/<repo>/pull/<n> form for a validated owner/repo slug
// when the task row never recorded one.
func partialRoundPRURL(task Task) string {
	if task.PRURL != "" {
		return task.PRURL
	}
	_, repoName, _ := strings.Cut(task.Repo, "/")
	if task.PRNumber <= 0 || len(task.Repo) > 140 ||
		!partialRoundRepoSlug.MatchString(task.Repo) || repoName == "." || repoName == ".." {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", task.Repo, task.PRNumber)
}

// ContinuePartialDeliveryRound starts the next delivery round of a task whose
// current round merged as a partial delivery (issue #478), inside the
// caller's transaction. The finished round joins DeliveryHistory from the
// current record and the PR fields, and every round-scoped field resets to
// the values of a fresh queued task so the next round runs the ordinary
// review-and-merge path. Permanent task identity (id, issue key, repository,
// issue number, title, creation, dependencies, declared base branch) stays.
//
// The task's Lead actor row resets to a fresh idle actor in the same
// transaction (ResetLeadActorForNewRound), so the next round's controller
// starts a new Lead session. The task leaves merged with a new execution
// generation and no terminal bookkeeping: the wait episode, open attention
// and CI-repair terminal handling of saveTask's merged path do not apply to
// the fresh queued row, and the stale partial-delivery agreement is dropped
// so the new round defers nothing. effective_base_branch and
// worktree_cleaned are not written by saveTask, so they are cleared directly:
// the next round re-binds its base branch and the next terminal state cleans
// every round's worktree.
func (tx *Tx) ContinuePartialDeliveryRound(taskID string) (Task, error) {
	task, err := tx.Task(taskID)
	if err != nil {
		return Task{}, err
	}
	if task.State != Merged || task.PartialDelivery == nil {
		return Task{}, &ContinueUnavailableError{State: task.State}
	}
	record := task.PartialDelivery
	// The console client drops a whole history array over an empty pr_url or
	// a non-positive pr_number, and a merged partial delivery always carries
	// its pull request; anything else is a broken row this transition refuses
	// to record instead of writing a round the client cannot read.
	prURL := partialRoundPRURL(task)
	if prURL == "" {
		return Task{}, fmt.Errorf("continue: the finished round carries no pull request identity for %s PR %d", task.Repo, task.PRNumber)
	}
	task.DeliveryHistory = append(task.DeliveryHistory, TaskDeliveryRound{
		Round:     len(task.DeliveryHistory) + 1,
		PRNumber:  task.PRNumber,
		PRURL:     prURL,
		Remaining: record.Remaining,
		Deferred:  record.Deferred,
		// A merged task's updated_at is the instant its terminal merge save
		// committed; nothing else writes the row while it stays merged.
		MergedAt: task.UpdatedAt,
	})
	// Reset the round-scoped fields to a fresh queued task. Read saveTask's
	// column list with this block: both must stay in sync.
	task.State = Queued
	task.Branch = ""
	task.PRNumber = 0
	task.PRURL = ""
	task.PRBody = ""
	task.ReviewedSHA = ""
	task.ReviewedBaseSHA = ""
	task.ReviewedIssueDigest = ""
	task.ReviewReport = ""
	task.ApprovedSHA = ""
	task.ReviewRounds = 0
	task.BaseDriftRounds = 0
	task.CIRepairRounds = 0
	task.ConsecutiveDesignTrips = 0
	task.Steering = []string{}
	task.ReplyText = ""
	task.ReconcileReason = ""
	task.ReconcileAction = ""
	task.PendingEffect = ""
	task.LeadSessionID = ""
	task.SetupComplete = false
	task.ResumeState = ""
	task.ExternalMerge = nil
	task.ReviewerVerification = nil
	task.PartialDelivery = nil
	task.ExternalWait = nil
	task.WaitEpisode = nil
	task.WaitDue = time.Time{}
	// saveTask reloads base_branch, base_branch_error and
	// effective_base_branch from the row instead of writing them, and never
	// touches worktree_cleaned. Clear both persisted fields directly, before
	// the save's RETURNING re-read, so the task snapshot and the committed
	// event carry the reset values.
	result, err := tx.Exec(`UPDATE tasks SET effective_base_branch='', worktree_cleaned=0
		WHERE id=? AND revision=?`, task.ID, task.Revision)
	if err != nil {
		return Task{}, err
	}
	if err := requireOne(result); err != nil {
		return Task{}, err
	}
	task.EffectiveBaseBranch = ""
	if err := tx.SaveTask(&task); err != nil {
		return Task{}, err
	}
	if err := tx.ResetLeadActorForNewRound(taskID); err != nil {
		return Task{}, err
	}
	return task, nil
}

// ContinuePartialDeliveryRound is the Store-level form of the transition for
// callers outside an open transaction, such as tests and maintenance tools.
func (s *Store) ContinuePartialDeliveryRound(ctx context.Context, taskID string) (Task, error) {
	var task Task
	err := s.Change(ctx, func(tx *Tx) error {
		var err error
		task, err = tx.ContinuePartialDeliveryRound(taskID)
		return err
	})
	return task, err
}
