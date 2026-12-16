package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ErrUnverifiedReviewerAttachment leaves the runner in startup's unknown
// execution accounting when its live session cannot be authenticated.
var ErrUnverifiedReviewerAttachment = errors.New("unverified detached Reviewer attachment")

func (b reviewContinuation) ciHandoffKey() string {
	// The continuation consists of JSON strings, numbers and structs.
	data, _ := json.Marshal(b)
	return fmt.Sprintf("%d:%x", b.RunID, sha256.Sum256(data))
}

// prepareDetachedCIHandoff journals the intent before the transition. The
// attention or mailbox row is the commit proof, even if we stop before
// finishing the old run or if a human changes the task after the commit.
func prepareDetachedCIHandoff(task *store.Task, repo config.Repo,
	run store.Run, b *reviewContinuation, cause error,
) (string, error) {
	var failure *ciFailure
	if !errors.As(cause, &failure) || task.State != store.Reviewing || task.PendingEffect != "" {
		return "", nil
	}
	route := &detachedCIRoute{
		Summary: safeAttentionReport(cause.Error()), State: store.NeedsInput,
		ReviewRounds: task.ReviewRounds, CIRepairRounds: task.CIRepairRounds,
		BaseDriftRounds: task.BaseDriftRounds, Correlated: true,
	}
	if task.CIRepairRounds < repo.MaxCIRepairRounds {
		route.State = store.Running
		route.CIRepairRounds++
	}
	b.CIRoute = route
	if err := saveReviewContinuation(run, *b); err != nil {
		return "", fmt.Errorf("persist detached CI handoff: %w", err)
	}
	return b.ciHandoffKey(), nil
}

type reviewerExecution struct {
	task    store.Task
	run     store.Run
	binding reviewContinuation
}

func loadReviewerExecution(ctx context.Context, db *store.Store, taskID string, meta shim.Meta) (reviewerExecution, error) {
	var old reviewerExecution
	if meta.Role != roleReview || meta.TaskID != taskID || meta.ActorID != "" || meta.Kind != shim.KindDuplex {
		return old, fmt.Errorf("runner: shim %s is not the detached reviewer for task %s", meta.ShimID, taskID)
	}
	runID, err := strconv.ParseInt(meta.RunID, 10, 64)
	if err != nil || runID <= 0 || strconv.FormatInt(runID, 10) != meta.RunID {
		return old, fmt.Errorf("runner: shim %s has a non-canonical run id %q", meta.ShimID, meta.RunID)
	}
	old.task, err = db.Task(ctx, taskID)
	if err != nil {
		return old, err
	}
	old.run, err = db.Run(ctx, taskID, runID)
	if err != nil {
		return old, fmt.Errorf("runner: reviewer run %d of task %s: %w", runID, taskID, err)
	}
	if old.run.Role != roleReview || old.run.ActorID != "" || old.run.TaskID != taskID {
		return old, fmt.Errorf("runner: run %d is not the unacted reviewer run of task %s", runID, taskID)
	}
	if old.run.PID != 0 && (old.run.PID != meta.ChildPID || old.run.ProcessStartTime != meta.ChildStartTime) {
		return old, fmt.Errorf("runner: shim %s child identity does not match the durable reviewer run", meta.ShimID)
	}
	old.binding, err = loadReviewContinuation(old.run, &old.task)
	if err != nil {
		return old, err
	}
	if old.binding.Backend != old.run.Backend || old.binding.Model != old.run.Model {
		return old, fmt.Errorf("runner: continuation backend/model does not match run %d", runID)
	}
	return old, nil
}

// CommittedReviewerCIHandoff selects an exact cleanup candidate. Resume
// repeats the proof and must authenticate the session before closing it.
func CommittedReviewerCIHandoff(ctx context.Context, db *store.Store, taskID string, meta shim.Meta) (bool, error) {
	old, err := loadReviewerExecution(ctx, db, taskID, meta)
	if err != nil {
		return false, err
	}
	return old.committedCIHandoff(ctx, db)
}

func (old reviewerExecution) committedCIHandoff(ctx context.Context, db *store.Store) (bool, error) {
	route := old.binding.CIRoute
	if route == nil {
		return old.committedCIWaitPark(ctx, db)
	}
	if route.Summary == "" || (route.State != store.Running && route.State != store.NeedsInput) ||
		(route.ReviewRounds != old.run.Attempt && route.ReviewRounds != old.run.Attempt-1) {
		return false, fmt.Errorf("runner: invalid detached CI handoff for run %d", old.run.ID)
	}
	if old.run.PID <= 0 || old.run.ProcessStartTime == "" {
		return false, fmt.Errorf("runner: detached CI handoff for run %d has no durable child identity", old.run.ID)
	}
	verdict, err := parseStoredReviewerResult(old.binding)
	if err != nil || verdict.Decision != review.Approve {
		return false, fmt.Errorf("runner: detached CI handoff for run %d lacks its approval result", old.run.ID)
	}
	if err := matchStoredSessionID(old.run, old.binding.Result); err != nil {
		return false, err
	}
	if !route.Correlated {
		proven, _, err := old.legacyCIHandoff(ctx, db)
		return proven, err
	}
	if route.State == store.Running {
		return db.ReviewerCIRepairHandoff(ctx, old.task.ID, old.binding.ciHandoffKey())
	}
	attention, err := db.ReviewerCIAttention(ctx, old.task.ID, old.binding.ciHandoffKey())
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if attention.Status == "open" {
		return retainedCIHandoff(ctx, db, old.task, attention)
	}
	if !resolvedCIAttention(attention) {
		return false, nil
	}
	if old.task.State == store.Running || old.task.State == store.Queued {
		return old.task.ReplyText != "" && old.task.ReplyText == attention.Response, nil
	}
	return true, nil
}

// committedCIWaitPark proves the exact parked hosted-CI wait cleanup route
// (#515): the task is queued on a reviewing CI wait whose deferred review
// result is this exact finished reviewer run, and the frozen continuation
// still carries the same binding. A crash between the wait park commit and
// the detached reviewer teardown then settles the cleanup idempotently
// without replaying the Reviewer or applying the result twice.
func (old reviewerExecution) committedCIWaitPark(ctx context.Context, db *store.Store) (bool, error) {
	if !old.binding.CIWaitParked || old.binding.Result == nil {
		return false, nil
	}
	verdict, err := parseStoredReviewerResult(old.binding)
	if err != nil || verdict.Decision != review.Approve {
		return false, nil
	}
	if err := matchStoredSessionID(old.run, old.binding.Result); err != nil {
		return false, err
	}
	task, err := db.Task(ctx, old.task.ID)
	if err != nil {
		return false, err
	}
	if task.State != store.Queued || task.ResumeState != store.Reviewing ||
		task.PendingEffect != "" || task.CIWait == nil ||
		task.CIWait.Phase != store.CIWaitReviewing || task.CIWait.DeferredReview == nil ||
		task.CIWait.DeferredReview.RunID != old.run.ID ||
		task.CIWait.DeferredReview.Attempt != old.run.Attempt ||
		task.CIWait.PRNumber != old.binding.PRNumber ||
		task.CIWait.HeadSHA != old.binding.CandidateHEAD ||
		task.CIWait.BaseSHA != old.binding.FrozenBase ||
		(task.EffectiveBaseBranch != "" && task.CIWait.BaseBranch != task.EffectiveBaseBranch) ||
		task.CIWait.PRDigest != old.binding.PRDigest ||
		(old.binding.IssueDigest != "" && task.CIWait.IssueDigest != old.binding.IssueDigest) {
		return false, nil
	}
	if task.ReviewedSHA != "" || task.ApprovedSHA != "" {
		return false, nil
	}
	return true, nil
}

// Older version-1 continuations have only an intent. Require the latest
// Reviewer and the latest matching handoff evidence in its execution window.
// Only the compatibility path looks at the historical prompt.
func (old reviewerExecution) legacyCIHandoff(ctx context.Context, db *store.Store) (bool, store.Attention, error) {
	task, run, b := old.task, old.run, old.binding
	latest, err := db.LatestDetachedReviewerRun(ctx, task.ID)
	if err != nil || latest != run.ID {
		return false, store.Attention{}, err
	}
	failure := ciFailure{prNumber: b.PRNumber, head: b.CandidateHEAD}
	summary, ok := strings.CutPrefix(b.CIRoute.Summary, failure.Error())
	if !ok || summary == "" {
		return false, store.Attention{}, nil
	}
	if b.CIRoute.State == store.Running {
		data, created, err := db.LatestCIRepairHandoff(ctx, task.ID)
		if errors.Is(err, store.ErrNotFound) {
			return false, store.Attention{}, nil
		}
		if err != nil {
			return false, store.Attention{}, err
		}
		var event ciRepairEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return false, store.Attention{}, err
		}
		return event.ReviewerHandoff == "" && event.PRNumber == b.PRNumber && event.Head == b.CandidateHEAD &&
			event.Round == b.CIRoute.CIRepairRounds && event.Summary == summary &&
			!created.Before(run.StartedAt) && (run.FinishedAt == nil || !created.After(*run.FinishedAt)), store.Attention{}, nil
	}
	prefix := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #%d，HEAD %s。%s。", b.PRNumber, b.CandidateHEAD, summary)
	attention, err := db.LegacyReviewerCIAttention(ctx, task.ID, prefix, run.StartedAt)
	if errors.Is(err, store.ErrNotFound) {
		return false, store.Attention{}, nil
	}
	if err != nil {
		return false, store.Attention{}, err
	}
	if attention.HasReviewerCIHandoff() || (run.FinishedAt != nil && attention.CreatedAt.After(*run.FinishedAt)) {
		return false, store.Attention{}, nil
	}
	if task.State != store.Cancelled && (task.ReviewRounds != b.CIRoute.ReviewRounds ||
		task.CIRepairRounds != b.CIRoute.CIRepairRounds || task.ReviewedSHA != "" ||
		task.ApprovedSHA != "" || task.ReviewedBaseSHA != "") {
		return false, store.Attention{}, nil
	}
	switch attention.Status {
	case "open":
		matched, err := retainedCIHandoff(ctx, db, task, attention)
		return matched, attention, err
	case "resolved":
		if !resolvedCIAttention(attention) {
			return false, store.Attention{}, nil
		}
		return task.State == store.Cancelled || (task.ReplyText != "" && task.ReplyText == attention.Response &&
			(task.State == store.Running || task.State == store.Queued && task.ResumeState == store.Running)), attention, nil
	}
	return false, store.Attention{}, nil
}

// A dialogue reply can admit the original CI handoff while its blocker
// remains open. Require the exact live row and its durable HITL reply.
func retainedCIHandoff(ctx context.Context, db *store.Store, task store.Task, attention store.Attention) (bool, error) {
	if task.State == store.NeedsInput {
		return task.ResumeState == store.Running, nil
	}
	if task.State != store.Running && (task.State != store.Queued || task.ResumeState != store.Running) {
		return false, nil
	}
	var matched bool
	err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil || current.Revision != task.Revision {
			return err
		}
		open, err := tx.OpenAttention(task.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil || open.ID != attention.ID {
			return err
		}
		reply, err := tx.LatestLeadReply(task.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		matched = matchesLeadReplyAttention(open, current, reply)
		return nil
	})
	return matched, err
}

func resolvedCIAttention(attention store.Attention) bool {
	return attention.Status == "resolved" && attention.ResolvedByChannel != "" &&
		attention.ResolvedAt != nil && !attention.ResolvedAt.Before(attention.CreatedAt)
}

// Finish writes the terminal log record before updating SQLite. If the
// earlier daemon stopped between those writes, complete only the SQLite
// checkpoint for the same failed result.
func (e *Engine) finishCIRouteRun(ctx context.Context, writer *runlog.Writer, run store.Run, summary string) error {
	tail, err := runlog.Tail(e.LogRoot, run, 1)
	if err != nil {
		return fmt.Errorf("inspect detached Reviewer run %d terminal record: %w", run.ID, err)
	}
	if len(tail.Entries) != 0 {
		var last struct {
			Type   string          `json:"type"`
			Detail json.RawMessage `json:"detail"`
		}
		if err := json.Unmarshal(tail.Entries[0], &last); err != nil {
			return err
		}
		if last.Type == "result" {
			var result struct {
				Status    string `json:"status"`
				Summary   string `json:"summary"`
				SessionID string `json:"session_id"`
			}
			if err := json.Unmarshal(last.Detail, &result); err != nil {
				return err
			}
			if result.Status != "failed" || result.Summary != summary || result.SessionID != run.SessionID {
				return fmt.Errorf("runner: detached Reviewer run %d has a conflicting terminal log record", run.ID)
			}
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			run.Status, run.Summary = result.Status, result.Summary
			return e.Store.FinishRun(fctx, run)
		}
	}
	return finishReviewerRun(ctx, writer, run, errors.New(summary))
}

// verifyClosedReviewer waits for the authenticated shim to acknowledge exit.
// The production driver Close is best-effort, so success alone does not
// release ownership. Injected drivers own their Close contract.
func verifyClosedReviewer(ctx context.Context, meta shim.Meta) error {
	if err := waitForShimExit(ctx, meta); err != nil {
		return fmt.Errorf("wait for detached Reviewer %s to close: %w", meta.ShimID, err)
	}
	return nil
}

// deferReviewerCleanup tags a committed-route settle failure with the
// shared store.ErrDeferredReviewerCleanup sentinel — the route, sidecar,
// scratch and recovery run are already committed, so Engine.fail passes the
// actual error to the scheduler without a failure write and only the restart
// settle path recovers — while keeping its cause. Only an actual ErrHotDetach
// passes through unchanged.
func (e *Engine) deferReviewerCleanup(taskID string, err error) error {
	if errors.Is(err, ErrHotDetach) {
		return ErrHotDetach
	}
	deferred := fmt.Errorf("%w: %w", store.ErrDeferredReviewerCleanup, err)
	e.holdReviewerCIHandoff(taskID, deferred)
	return deferred
}

// holdReviewerCIHandoff records the common Store hold under the redacted,
// bounded, single-line local cause, keeping the trailing errno whatever the
// managed path lengths ahead of it are. It runs before the route commit can
// expose a reply successor and stays across every failure and ErrHotDetach
// until the verified cleanup releases it.
func (e *Engine) holdReviewerCIHandoff(taskID string, cause error) {
	e.Store.HoldTask(taskID, github.SummarizeCause(cause.Error()))
}

// closeAndCleanupReviewerCIHandoff is the exact committed-CI teardown shared
// by every committed Reviewer settle path. The production stdio driver's
// Close returns nil even on an unconfirmed teardown, so ownership is released
// only after the immutable transport.meta snapshot (both PID and start
// identities required) proves bounded absence of the shim and child through
// verifyClosedReviewer — even for an offline replay with no live client.
// A session that already closed successfully skips the redundant Close;
// injected drivers own their definite Close contract and skip the process
// proof. Any failure before the scratch cleanup preserves the frozen
// sidecar, scratch and recovery run, and the returned error stops successor
// and Lead progression. An already removed scratch — a previous pass removed
// it but failed before unlinking the continuation — still finishes its
// interrupted managed temp removal through the same validated, scoped
// cleanup as CleanupReview, so the cleanup stays idempotent. The caller
// releases the Store hold only after it captured the post-cleanup task row,
// so a direct Claim can never start a second execution between the release
// and reading the queued reply.
func (e *Engine) closeAndCleanupReviewerCIHandoff(ctx context.Context, session *reviewerSession,
	ws, scratch Workspace, run store.Run,
) error {
	if err := closeVerifiedReviewer(ctx, session); err != nil {
		return err
	}
	return e.cleanupReviewerCIHandoffFiles(ctx, ws, scratch, run)
}

func closeVerifiedReviewer(ctx context.Context, session *reviewerSession) error {
	if hotDetach(ctx, nil) {
		return ErrHotDetach
	}
	d, production := selectedStdioDriver(session.DetachableSession)
	var meta shim.Meta
	if production {
		if d == nil || d.transport == nil {
			return errors.New("runner: Reviewer teardown has no shim transport identity")
		}
		meta = d.transport.meta
		if meta.ShimPID <= 0 || meta.ShimStartTime == "" || meta.ChildPID <= 0 || meta.ChildStartTime == "" {
			return fmt.Errorf("runner: Reviewer teardown lacks the immutable identity of shim %s", meta.ShimID)
		}
	}
	if !session.closed {
		if err := session.Close(); err != nil {
			return err
		}
	}
	if production {
		if err := verifyClosedReviewer(ctx, meta); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) cleanupReviewerCIHandoffFiles(ctx context.Context, ws, scratch Workspace, run store.Run) error {
	_, err := os.Lstat(scratch.Dir)
	present := err == nil
	if errors.Is(err, os.ErrNotExist) {
		// A previous pass can remove the scratch and fail to unlink the
		// continuation. Check for any remaining registration before skipping
		// the worktree removal. The caller has already proved the binding.
		if wt, ok := e.Worktrees.(*Worktrees); ok {
			listing, err := wt.git(ctx, nil, ws.Dir, "worktree", "list", "--porcelain", "-z")
			if err != nil {
				return err
			}
			if slices.Contains(strings.Split(listing, "\x00"), "worktree "+scratch.Dir) {
				return errors.New("runner: missing review scratch still has a Git worktree registration")
			}
			// The Git registration is gone. Without a StateDir the prior
			// behavior removes only the continuation below; otherwise finish
			// the interrupted removal with the same validated, scoped managed
			// temp cleanup as CleanupReview, before the continuation may be
			// deleted.
			if wt.StateDir != "" {
				if err := wt.removeReviewManagedTemp(ctx, ws, scratch); err != nil {
					return err
				}
			}
		}
	} else if err != nil {
		return fmt.Errorf("inspect detached review scratch: %w", err)
	}
	if present {
		if err := e.cleanupDetachedReview(ctx, ws, scratch); err != nil {
			return reviewerResourceError{err: err, path: scratch.Dir}
		}
	}
	path := continuationPath(run)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove detached Reviewer continuation: %w", reviewerResourceError{err: err, path: path})
	}
	return nil
}

// Bound the path's contribution so startup diagnostics retain the cause.
type reviewerResourceError struct {
	err  error
	path string
}

func (e reviewerResourceError) Error() string {
	return strings.ReplaceAll(e.err.Error(), e.path, filepath.Base(e.path))
}

func (e reviewerResourceError) Unwrap() error { return e.err }

func (e *Engine) settleReviewerCIHandoff(ctx context.Context, old reviewerExecution,
	ws, scratch Workspace, session *reviewerSession, writer *runlog.Writer, notify func(),
) error {
	if hotDetach(ctx, nil) {
		return ErrHotDetach
	}
	b, run := old.binding, old.run
	if writer != nil {
		if b.Result != nil {
			run.TokensIn, run.TokensOut = b.Result.TokensIn, b.Result.TokensOut
		}
		if b.CIRoute == nil {
			// Committed hosted-CI wait park: the reviewer turn succeeded and
			// its verified result is already frozen for the wait; finish the
			// run row without inventing a CI failure route.
			if err := finishReviewerRun(ctx, writer, run, nil); err != nil {
				return e.deferReviewerCleanup(old.task.ID, err)
			}
		} else if err := e.finishCIRouteRun(ctx, writer, run, b.CIRoute.Summary); err != nil {
			// The committed route owns the durable state: a failed finish
			// defers the cleanup instead of surfacing as a task failure.
			return e.deferReviewerCleanup(old.task.ID, err)
		}
	}
	var cleanupErr error
	if session == nil {
		cleanupErr = e.cleanupReviewerCIHandoffFiles(ctx, ws, scratch, run)
	} else {
		cleanupErr = e.closeAndCleanupReviewerCIHandoff(ctx, session, ws, scratch, run)
	}
	if cleanupErr != nil {
		return e.deferReviewerCleanup(old.task.ID, cleanupErr)
	}

	// Capture the successor while it is still fenced from direct claims.
	current, err := e.Store.Task(ctx, old.task.ID)
	e.Store.ReleaseTaskHold(old.task.ID)
	notify()
	if b.CIRoute == nil {
		// A committed hosted-CI wait park owns no reply successor: the
		// task is queued on its durable wait and the ordinary admission
		// resumes it when due.
		return err
	}
	if err != nil || current.State != store.Running || current.PendingEffect != "" ||
		current.ReviewRounds != b.CIRoute.ReviewRounds || current.CIRepairRounds != b.CIRoute.CIRepairRounds ||
		current.PRNumber != b.PRNumber || current.Branch != old.task.Branch {
		return err
	}
	if b.CIRoute.State == store.NeedsInput {
		var attention store.Attention
		if b.CIRoute.Correlated {
			attention, err = e.Store.ReviewerCIAttention(ctx, current.ID, b.ciHandoffKey())
		} else {
			old.task = current
			var matching bool
			matching, attention, err = old.legacyCIHandoff(ctx, e.Store)
			if err != nil || !matching {
				return err
			}
		}
		if err != nil {
			return err
		}
		if attention.Status == "open" {
			matched, err := retainedCIHandoff(ctx, e.Store, current, attention)
			if err != nil || !matched {
				return err
			}
		} else if !resolvedCIAttention(attention) || current.ReplyText == "" || attention.Response != current.ReplyText {
			return nil
		}
	}
	return e.Run(ctx, current)
}
