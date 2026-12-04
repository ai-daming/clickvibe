package runner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/shim"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// continuationVersion is the schema version of the frozen reviewer
// continuation binding; reopen fails closed on any other version.
const continuationVersion = 1

// reviewerTurnResult is the typed, validated outcome of the single native
// reviewer turn. It is stored inside the atomic continuation JSON before the
// post-review gates run, so any restart continues the gates without
// re-triggering the reviewer or re-parsing the raw log.
type reviewerTurnResult struct {
	Text      string `json:"text"`
	SessionID string `json:"session_id,omitempty"`
	TokensIn  int    `json:"tokens_in,omitempty"`
	TokensOut int    `json:"tokens_out,omitempty"`
}

// detachedCIRoute records the intended CI handoff before routing it. Resume
// still requires the durable task to show that the handoff took effect.
type detachedCIRoute struct {
	Summary         string `json:"summary"`
	State           string `json:"state"`
	ReviewRounds    int    `json:"review_rounds"`
	CIRepairRounds  int    `json:"ci_repair_rounds"`
	BaseDriftRounds int    `json:"base_drift_rounds"`
}

// reviewContinuation is the frozen binding persisted beside the verified
// run log before a detached reviewer launches. It lets a new daemon resume
// the exact review turn without re-sending the prompt, and fails closed when
// the binding is missing or tampered.
type reviewContinuation struct {
	Version          int                 `json:"version"`
	RunID            int64               `json:"run_id"`
	TaskID           string              `json:"task_id"`
	Repo             string              `json:"repo"`
	PRNumber         int                 `json:"pr_number"`
	CandidateHEAD    string              `json:"candidate_head"`
	FrozenBase       string              `json:"frozen_base"`
	TaskWorkspace    string              `json:"task_workspace"`
	ScratchWorkspace string              `json:"scratch_workspace"`
	Backend          string              `json:"backend"`
	Model            string              `json:"model"`
	PRDigest         string              `json:"pr_digest"`
	Result           *reviewerTurnResult `json:"result,omitempty"`
	CIRoute          *detachedCIRoute    `json:"ci_route,omitempty"`
}

// prDigest binds the review outcome to the exact PR title/body snapshot that
// was reviewed, instead of duplicating the raw text.
func prDigest(title, body string) string {
	sum := sha256.Sum256([]byte(title + "\x00" + body))
	return hex.EncodeToString(sum[:])
}

func continuationPath(run store.Run) string {
	return filepath.Join(filepath.Dir(run.LogPath), fmt.Sprintf("run-%d-reviewer-continuation.json", run.ID))
}

// saveReviewContinuation atomically writes the binding beside the verified
// run log. It is called before the reviewer launches and again (with the
// typed result) before the post-review gates.
func saveReviewContinuation(run store.Run, b reviewContinuation) error {
	if run.LogPath == "" {
		return errors.New("runner: reviewer continuation requires a durable run log")
	}
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(run.LogPath)
	tmp, err := os.CreateTemp(dir, fmt.Sprintf("run-%d-continuation-*.tmp", run.ID))
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := errors.Join(tmp.Chmod(0600), func() error {
		_, err := tmp.Write(data)
		return err
	}(), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmpName, continuationPath(run))
}

// loadReviewContinuation reopens the frozen binding for an active reviewer
// run and fails closed when it is missing, has the wrong scope, or points at
// workspaces that do not match the detached review layout.
func loadReviewContinuation(run store.Run, task *store.Task) (reviewContinuation, error) {
	var b reviewContinuation
	if run.LogPath == "" || run.ID <= 0 {
		return b, errors.New("runner: reviewer run has no durable log path")
	}
	data, err := os.ReadFile(continuationPath(run))
	if err != nil {
		return b, fmt.Errorf("runner: frozen reviewer continuation is missing: %w", err)
	}
	if err := json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("runner: frozen reviewer continuation is unreadable: %w", err)
	}
	switch {
	case b.Version != continuationVersion:
		err = fmt.Errorf("unsupported continuation version %d", b.Version)
	case b.RunID != run.ID || b.TaskID != task.ID || b.Repo != task.Repo || b.PRNumber != task.PRNumber:
		err = errors.New("continuation scope does not match the task")
	case b.CandidateHEAD == "" || b.FrozenBase == "" || b.PRDigest == "":
		err = errors.New("continuation is missing the frozen review baseline")
	case b.TaskWorkspace == "" || b.ScratchWorkspace == "":
		err = errors.New("continuation is missing the review workspaces")
	case b.Result != nil && strings.TrimSpace(b.Result.Text) == "":
		err = errors.New("continuation stores an empty reviewer result")
	}
	if err != nil {
		return b, fmt.Errorf("runner: frozen reviewer continuation is tampered: %w", err)
	}
	if err := validateReviewLayout(b.TaskWorkspace, b.ScratchWorkspace); err != nil {
		return b, err
	}
	return b, nil
}

// validateReviewLayout enforces the detached review checkout structure:
// the scratch workspace must be a review checkout of the task workspace,
// directly beneath its .reviews directory with the managed name prefix.
func validateReviewLayout(taskWorkspace, scratch string) error {
	root := filepath.Join(filepath.Dir(taskWorkspace), ".reviews")
	if filepath.Clean(filepath.Dir(scratch)) != filepath.Clean(root) ||
		!strings.HasPrefix(filepath.Base(scratch), filepath.Base(taskWorkspace)+"-") {
		return fmt.Errorf("runner: scratch %s is not a detached review checkout of %s", scratch, taskWorkspace)
	}
	return nil
}

// hotDetach reports a hot-restart detach either returned directly or taken
// through the context cause.
func hotDetach(ctx context.Context, err error) bool {
	return errors.Is(err, ErrHotDetach) || errors.Is(context.Cause(ctx), ErrHotDetach)
}

// reviewerSession wraps a detached shim handle so the unconditional deferred
// release can distinguish "handle safely closed" (Detach after Close is an
// idempotent no-op that must not signal anything) from an abandoned handle
// that still needs a signal-free detach on hot and unsafe error paths.
type reviewerSession struct {
	DetachableSession
	closed bool
}

func (s *reviewerSession) Close() error {
	err := s.DetachableSession.Close()
	if err == nil {
		s.closed = true
	}
	return err
}

// release detaches the shim handle without any signal unless it was already
// closed successfully.
func (s *reviewerSession) release() {
	if !s.closed {
		_ = s.Detach()
	}
}

// teardownDetachedReviewer closes the shim driver and, ONLY when the close
// succeeded, removes the scratch checkout and the frozen continuation
// sidecar. A failed close never removes the scratch or sidecar; cleanup
// failures are logged redacted and returned without touching the durable
// state.
func (e *Engine) teardownDetachedReviewer(ctx context.Context, session *reviewerSession,
	ws, scratch Workspace, run store.Run,
) error {
	if hotDetach(ctx, nil) {
		return ErrHotDetach
	}
	if err := session.Close(); err != nil {
		slog.Warn("runner: close detached reviewer failed", "error", safeAttentionReport(err.Error()))
		return err
	}
	if err := e.cleanupDetachedReview(ctx, ws, scratch); err != nil {
		slog.Warn("runner: detached review scratch cleanup failed", "error", safeAttentionReport(err.Error()))
		return err
	}
	if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("runner: reviewer continuation removal failed", "error", safeAttentionReport(err.Error()))
	}
	return nil
}

// proveReviewWorkspaces proves that the frozen binding still describes the
// real detached review topology: the task workspace remains a managed
// worktree of the same Git repository at the frozen candidate HEAD and the
// scratch is the original detached review checkout at the same exact HEAD.
func (e *Engine) proveReviewWorkspaces(ctx context.Context, repo config.Repo, ws, scratch Workspace, b reviewContinuation) error {
	if filepath.Clean(ws.Dir) != filepath.Clean(b.TaskWorkspace) ||
		filepath.Clean(scratch.Dir) != filepath.Clean(b.ScratchWorkspace) {
		return errors.New("runner: frozen reviewer continuation does not match the resolved workspaces")
	}
	if err := validateReviewLayout(b.TaskWorkspace, b.ScratchWorkspace); err != nil {
		return err
	}
	// Reuse the existing managed-worktree validation instead of a duplicate
	// prover: the workspace must sit in this repo's managed cache with a
	// matching Git common dir and the preserved task branch identity, and
	// the scratch must be a real detached checkout.
	if wt, ok := e.Worktrees.(*Worktrees); ok {
		if err := wt.validateWorkspace(ctx, &repo, ws); err != nil {
			return err
		}
		// The scratch sits beneath the task workspace's .reviews directory
		// which itself lives under the managed worktrees cache, so the same
		// managed validation applies and binds its git common dir to the
		// task workspace's repo.
		if err := wt.validateWorkspace(ctx, &repo, scratch); err != nil {
			return err
		}
	}
	head, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return fmt.Errorf("runner: task workspace is not a live worktree: %w", err)
	}
	if head != b.CandidateHEAD {
		return fmt.Errorf("runner: task workspace HEAD %s does not match the frozen candidate %s", head, b.CandidateHEAD)
	}
	scratchHead, err := e.Worktrees.Head(ctx, scratch)
	if err != nil {
		return fmt.Errorf("runner: review scratch is not a live worktree: %w", err)
	}
	if scratchHead != b.CandidateHEAD {
		return fmt.Errorf("runner: review scratch HEAD %s does not match the frozen candidate %s", scratchHead, b.CandidateHEAD)
	}
	return nil
}

// reviewDetached runs the independent reviewer as one native duplex turn
// inside a detached shim. The scratch checkout is owned by this flow until
// the shared post-review gates applied the verdict durably: a hot detach at
// ANY point (Start, Send, event ingestion, store writes, gates) detaches
// only, closes the log writer without finalizing the run row, preserves the
// scratch and the frozen continuation, and returns ErrHotDetach unchanged.
func (e *Engine) reviewDetached(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head, frozen, digest string, record store.Run, prompt string,
) error {
	scratch, err := e.Worktrees.PrepareReview(ctx, ws, head)
	if err != nil {
		return err
	}
	// The scratch needs the same repo-local setup as the baseline direct
	// path before the reviewer runs; if the task left the reviewing phase
	// during setup, release the scratch determinately.
	if err := e.setupWorktree(ctx, task, repo, scratch); err != nil || task.State != store.Reviewing {
		return errors.Join(err, e.cleanupDetachedReview(ctx, ws, scratch))
	}
	// record.TaskID must be set before runlog.Open.
	record.TaskID = task.ID
	record.Backend, record.Model = repo.Roles.Reviewer.Backend, repo.Roles.Reviewer.Model
	writer, err := runlog.Open(ctx, e.Store, e.LogRoot, *task, record, prompt)
	if err != nil {
		return errors.Join(err, e.cleanupDetachedReview(ctx, ws, scratch))
	}
	// The writer handle is released unconditionally on every return path:
	// after a Finish it is an idempotent no-op, and on hot or unsafe errors
	// it closes the log without finalizing the run row.
	defer func() { _ = writer.Close() }()
	run := writer.Run
	// The frozen binding must be on disk before the reviewer launches so any
	// restart can resume the exact turn.
	binding := reviewContinuation{
		Version: continuationVersion, RunID: run.ID, TaskID: task.ID, Repo: task.Repo, PRNumber: task.PRNumber,
		CandidateHEAD: head, FrozenBase: frozen, TaskWorkspace: ws.Dir, ScratchWorkspace: scratch.Dir,
		Backend: record.Backend, Model: record.Model, PRDigest: digest,
	}
	if err := saveReviewContinuation(run, binding); err != nil {
		err = fmt.Errorf("persist detached reviewer continuation: %w", err)
		_ = finishRun(ctx, writer, run, err)
		_ = e.cleanupDetachedReview(ctx, ws, scratch)
		return err
	}
	// The full reviewer role (including Sandbox) keeps the detached session
	// identical to a direct one.
	cfg := SessionConfig{Role: repo.Roles.Reviewer, WorkDir: scratch.Dir, Prompt: prompt}
	session := &reviewerSession{DetachableSession: e.Detached.New(ShimIdentity{TaskID: task.ID, Role: roleReview, RunID: strconv.FormatInt(run.ID, 10)})}
	// The shim handle is released unconditionally on every return path:
	// Detach is a signal-free no-op after a successful Close and preserves
	// the shim on hot detaches.
	defer session.release()
	if err := session.Start(ctx, cfg); err != nil {
		return e.failDetachedLaunch(ctx, session, writer, run, ws, scratch,
			fmt.Errorf("start detached reviewer session: %w", err))
	}
	if pid, marker := session.ProcessInfo(); pid != 0 {
		if err := e.Store.SetProcess(ctx, run.ID, pid, marker); err != nil {
			return e.failDetachedLaunch(ctx, session, writer, run, ws, scratch, err)
		}
	}
	// Persist the session identity immediately so a restart can reattach and
	// replay without re-sending the prompt.
	if id := session.SessionID(); id != "" {
		if err := e.Store.SetRunSession(ctx, run.ID, id); err != nil {
			return e.failDetachedLaunch(ctx, session, writer, run, ws, scratch, err)
		}
		run.SessionID = id
	}
	session.SetTurnAnchor(strconv.FormatInt(run.ID, 10))
	if err := session.Send(ctx, prompt, SendSteer); err != nil {
		return e.failDetachedLaunch(ctx, session, writer, run, ws, scratch,
			fmt.Errorf("prompt detached reviewer: %w", err))
	}
	verdict, result, err := e.consumeReviewerTurn(ctx, session, writer, &run, scratch, head)
	if err != nil {
		if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
			// Hot-cancel: the deferred release detaches and closes the writer
			// without finalizing; the active run, scratch and frozen
			// continuation stay for the next owner.
			return ErrHotDetach
		}
		// Determinate turn failure: finish the failed run durably before
		// closing the driver; Engine.Run routes the redacted cause into
		// e.fail. A failed finish keeps the shim handle (the deferred
		// release detaches it) and never removes the scratch or sidecar.
		if ferr := finishReviewerRun(ctx, writer, run, err); ferr != nil {
			return errors.Join(err, ferr)
		}
		return errors.Join(err, e.teardownDetachedReviewer(ctx, session, ws, scratch, run))
	}
	// The initial completion shares the resumed path's safe complete+
	// finalize helper, so known gate failures settle the task through
	// e.fail instead of leaking an active shim.
	return e.applyDetachedOutcome(ctx, task, repo, &run, &binding, ws, scratch, session, writer, verdict, result, func() {})
}

// failDetachedLaunch tears down a detached reviewer whose launch failed
// before any verdict existed. A hot detach preserves the scratch, run and
// continuation and returns ErrHotDetach (the caller's deferred release
// detaches the handle and closes the writer without finalizing); any other
// failure persists the run failure first (checked), then closes the session
// safely and removes the scratch and sidecar only after a successful close.
func (e *Engine) failDetachedLaunch(ctx context.Context, session *reviewerSession, writer *runlog.Writer,
	run store.Run, ws, scratch Workspace, cause error,
) error {
	if hotDetach(ctx, cause) {
		return ErrHotDetach
	}
	if ferr := finishReviewerRun(ctx, writer, run, cause); ferr != nil {
		return errors.Join(cause, ferr)
	}
	return errors.Join(cause, e.teardownDetachedReviewer(ctx, session, ws, scratch, run))
}

// persistDetachedResult atomically writes the typed validated result into
// the continuation sidecar before any post-review gates run. It must never
// be called twice with different results.
func persistDetachedResult(run store.Run, binding *reviewContinuation, result *reviewerTurnResult) error {
	if binding.Result != nil {
		return nil
	}
	if result == nil || strings.TrimSpace(result.Text) == "" {
		return errors.New("runner: detached reviewer produced no result")
	}
	binding.Result = result
	if err := saveReviewContinuation(run, *binding); err != nil {
		return fmt.Errorf("persist detached reviewer result: %w", err)
	}
	return nil
}

// applyDetachedOutcome is the shared complete+finalize path for a validated
// detached reviewer turn, used identically by the initial detached review
// and every resume. The typed result is persisted BEFORE any post-review
// gate; a positive verdict signals readiness before the potentially lengthy
// CI revalidation. A gate failure first settles the task through e.fail; a
// failed e.fail returns without closing anything, a settled failure is
// finished into the run row (checked) before the driver and scratch are
// torn down, and nil is returned so the exactly-once ready signal carries
// no error. The run row is finished only once the task state is durable,
// and the driver plus scratch are torn down only after that. Hot detaches
// return ErrHotDetach unchanged; the caller's deferred release detaches the
// handle and closes the writer without killing or finalizing.
func (e *Engine) applyDetachedOutcome(ctx context.Context, task *store.Task, repo config.Repo,
	run *store.Run, binding *reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, verdict *review.Verdict, result *reviewerTurnResult, notify func(),
) error {
	if err := persistDetachedResult(*run, binding, result); err != nil {
		// Never close or clean up when the final store write fails.
		return err
	}
	if verdict.Decision == review.Approve {
		notify()
	}
	if err := e.completeReview(ctx, task, repo, ws, binding.CandidateHEAD, binding.FrozenBase,
		binding.PRDigest, verdict, result.Text); err != nil {
		if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
			return ErrHotDetach
		}
		var failure *ciFailure
		if errors.As(err, &failure) && task.State == store.Reviewing && task.PendingEffect == "" {
			route := &detachedCIRoute{
				Summary: safeAttentionReport(err.Error()), State: store.NeedsInput,
				ReviewRounds: task.ReviewRounds, CIRepairRounds: task.CIRepairRounds,
				BaseDriftRounds: task.BaseDriftRounds,
			}
			if task.CIRepairRounds < repo.MaxCIRepairRounds {
				route.State = store.Running
				route.CIRepairRounds++
			}
			binding.CIRoute = route
			if ferr := saveReviewContinuation(*run, *binding); ferr != nil {
				return fmt.Errorf("persist detached CI handoff: %w", ferr)
			}
		}
		if routeErr := e.routeReviewCIError(ctx, task, repo, err); routeErr != nil {
			if ferr := e.fail(ctx, *task, routeErr); ferr != nil {
				return errors.Join(err, ferr)
			}
		}
		current, ferr := e.Store.Task(ctx, task.ID)
		if ferr != nil {
			return errors.Join(err, ferr)
		}
		*task = current
		if writer != nil {
			if ferr := finishReviewerRun(ctx, writer, *run, err); ferr != nil {
				return errors.Join(err, ferr)
			}
		}
		notify()
		_ = e.teardownDetachedReviewer(ctx, session, ws, scratch, *run)
		return nil
	}
	// Durable review state: finish the existing run row.
	if run.Status == "starting" || run.Status == "running" {
		if writer == nil {
			var err error
			writer, err = runlog.Reopen(ctx, e.Store, e.LogRoot, *run)
			if err != nil {
				return fmt.Errorf("runner: reopen reviewer run %d log: %w", run.ID, err)
			}
			defer func() { _ = writer.Close() }()
		}
		if err := finishReviewerRun(ctx, writer, *run, nil); err != nil {
			return err
		}
	}
	notify()
	_ = e.teardownDetachedReviewer(ctx, session, ws, scratch, *run)
	return nil
}

// finishReviewerRun durably finalizes the reviewer run row by writing the
// terminal status/summary through writer.Finish directly, without joining
// the cause into the returned error the way finishRun does: callers
// distinguish "run finished" from "task failed" semantics themselves.
func finishReviewerRun(ctx context.Context, writer *runlog.Writer, run store.Run, cause error) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if cause != nil {
		run.Status, run.Summary = "failed", safeAttentionReport(cause.Error())
	} else {
		run.Status = "done"
	}
	return writer.Finish(fctx, run)
}

// consumeReviewerTurn consumes exactly one native reviewer turn through the
// shared waitSingleTurn driver loop: trace entries land in the run log via
// writer.Trace (empty trace types are ignored), and the finished result is
// parsed and validated against the frozen candidate HEAD in the scratch
// checkout. It does NOT finalize the run row, detach, close or clean
// anything: the caller owns teardown on every branch.
func (e *Engine) consumeReviewerTurn(ctx context.Context, session DetachableSession, writer *runlog.Writer,
	run *store.Run, scratch Workspace, head string,
) (*review.Verdict, *reviewerTurnResult, error) {
	hooks := Hooks{Trace: func(entry runlog.Entry) error {
		if entry.Type == "" {
			return nil
		}
		return writer.Trace(ctx, entry)
	}}
	res, err := waitSingleTurn(ctx, session, hooks)
	if err != nil {
		if errors.Is(err, ErrHotDetach) || hotDetach(ctx, err) {
			return nil, nil, ErrHotDetach
		}
		return nil, nil, err
	}
	// Verify and persist the session identity of the finished turn. A run
	// that already carries an identity must never be rewritten; a driver
	// that can emit a terminal turn without a session identity is accepted.
	if res.SessionID != "" && run.SessionID != "" && run.SessionID != res.SessionID {
		return nil, nil, fmt.Errorf("reviewer turn session identity %q does not match the stored run identity %q",
			res.SessionID, run.SessionID)
	}
	if run.SessionID == "" && res.SessionID != "" {
		if err := e.Store.SetRunSession(ctx, run.ID, res.SessionID); err != nil {
			return nil, nil, fmt.Errorf("persist reviewer session id: %w", err)
		}
		run.SessionID = res.SessionID
	}
	parsed, err := review.Parse(res.Text)
	if err != nil {
		return nil, nil, err
	}
	local, err := e.Worktrees.Head(ctx, scratch)
	if err != nil {
		return nil, nil, err
	}
	if parsed.Baseline != head || local != head {
		return nil, nil, errors.New("review verdict does not match the frozen candidate HEAD")
	}
	run.Summary = safeAttentionReport(parsed.Summary)
	run.TokensIn, run.TokensOut = res.Usage.In, res.Usage.Out
	return parsed, &reviewerTurnResult{
		Text: res.Text, SessionID: run.SessionID,
		TokensIn: res.Usage.In, TokensOut: res.Usage.Out,
	}, nil
}

// parseStoredReviewerResult parses and validates the typed result stored in
// the frozen continuation; any mismatch fails closed.
func parseStoredReviewerResult(binding reviewContinuation) (*review.Verdict, error) {
	if binding.Result == nil {
		return nil, errors.New("runner: frozen continuation has no stored reviewer result")
	}
	parsed, err := review.Parse(binding.Result.Text)
	if err != nil {
		return nil, fmt.Errorf("runner: stored reviewer result is unreadable: %w", err)
	}
	if parsed.Baseline != binding.CandidateHEAD {
		return nil, errors.New("runner: stored reviewer result does not match the frozen candidate HEAD")
	}
	return parsed, nil
}

// outcomeApplied reports whether the task already durably carries the exact
// binding outcome: the review report matches the stored result byte for byte
// and the frozen candidate/base metadata match. Any mismatch fails closed —
// the task is never advanced from a tampered binding.
func outcomeApplied(task *store.Task, binding reviewContinuation, parsed *review.Verdict) bool {
	if binding.Result == nil || task.ReviewReport != binding.Result.Text ||
		task.ReviewedBaseSHA != binding.FrozenBase {
		return false
	}
	switch parsed.Decision {
	case review.Approve:
		return task.ReviewedSHA == binding.CandidateHEAD
	case review.Wait:
		return task.ReviewedSHA == "" && task.ResumeState == store.Reviewing
	default:
		return task.ReviewedSHA == "" && task.ResumeState == store.Running
	}
}

func (r *detachedCIRoute) applied(task *store.Task) bool {
	if !r.matches(task) || task.BaseDriftRounds != r.BaseDriftRounds || task.State != r.State {
		return false
	}
	return task.State == store.Running && task.ResumeState == "" ||
		task.State == store.NeedsInput && task.ResumeState == store.Running
}

func (r *detachedCIRoute) matches(task *store.Task) bool {
	return r != nil && r.Summary != "" && task.ReviewedSHA == "" &&
		task.ApprovedSHA == "" && task.ReviewedBaseSHA == "" &&
		task.ReviewRounds == r.ReviewRounds && task.CIRepairRounds == r.CIRepairRounds
}

// replyCandidate recognizes the HITL successor whether the fresh CI failure
// paused the route before the verdict persisted or after it (Attempt-1 vs Attempt).
func (r *detachedCIRoute) replyCandidate(task *store.Task, run store.Run) bool {
	return r.matches(task) && r.State == store.NeedsInput &&
		(task.ReviewRounds == run.Attempt-1 || task.ReviewRounds == run.Attempt) &&
		task.PendingEffect == "" && task.ReplyText != "" &&
		task.BaseDriftRounds == 0 && task.ConsecutiveDesignTrips == 0 &&
		(task.State == store.Queued && task.ResumeState == store.Running ||
			task.State == store.Running && task.ResumeState == "")
}

// repliedToCIRoute proves the HITL transition using the attention created by
// the CI route. The reply resolves that attention and saves its immediate
// successor revision in the same transaction. The stored route summary
// supplies the PR, HEAD and failure text even for existing continuations.
func (e *Engine) repliedToCIRoute(ctx context.Context, task store.Task, run store.Run, b reviewContinuation) (bool, error) {
	route := b.CIRoute
	if !route.replyCandidate(&task, run) {
		return false, nil
	}
	failure := ciFailure{prNumber: b.PRNumber, head: b.CandidateHEAD}
	summary, ok := strings.CutPrefix(route.Summary, failure.Error())
	if !ok || summary == "" {
		return false, nil
	}
	promptPrefix := fmt.Sprintf("代码审查阶段的 GitHub CI 未通过。PR #%d，HEAD %s。%s。", b.PRNumber, b.CandidateHEAD, summary)
	var replied bool
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.Revision != task.Revision || !route.replyCandidate(&current, run) {
			return nil
		}
		return tx.QueryRow(`SELECT EXISTS (
			SELECT 1 FROM attentions
			WHERE task_id=? AND revision=? AND kind=? AND status='resolved'
				AND resolved_by_channel<>'' AND response_text=? AND instr(prompt_text, ?)=1
				AND created_at>=? AND resolved_at>=created_at AND resolved_at<=?
		)`, current.ID, current.Revision-1, store.NeedsInput, current.ReplyText, promptPrefix,
			run.StartedAt.UnixNano(), current.UpdatedAt.UnixNano()).Scan(&replied)
	})
	if err != nil {
		return false, fmt.Errorf("verify reply to detached Reviewer CI attention: %w", err)
	}
	return replied, nil
}

// resumeReviewerRole keeps the full reviewer role (including Sandbox) for a
// resumed session, falling back to the persisted backend/model when the repo
// configuration changed between restarts.
func resumeReviewerRole(repo config.Repo, run store.Run) config.Role {
	if repo.Roles.Reviewer.Backend == run.Backend && repo.Roles.Reviewer.Model == run.Model {
		return repo.Roles.Reviewer
	}
	return config.Role{Backend: run.Backend, Model: run.Model}
}

// ResumeReviewer reattaches a detached reviewer run after a hot restart.
// ready is signalled exactly once: ready(nil) on a live attach after local
// validation and reopen; on the offline path at its terminal checkpoint
// prior to CI — a positive verdict right after the typed result is durably
// persisted, a negative one only after the failed run is finished; and on
// the already-applied path only after the run finish. ready(err) is
// reserved for validation or attach failures. Live and offline resumes use
// the SAME
// Attach with the run ID anchor — the driver replays exit.json/raw.ndjson
// and yields the same SessionTurnFinished output even when the shim PID and
// socket are gone, so the old daemon's partial log is never required to
// contain a terminal event.
func (e *Engine) ResumeReviewer(ctx context.Context, task store.Task, meta shim.Meta, ready func(error)) (err error) {
	// Guarantee exactly-once ready on every branch.
	notified := false
	defer func() {
		if !notified {
			notified = true
			ready(err)
		}
	}()
	notify := func() {
		if !notified {
			notified = true
			ready(nil)
		}
	}
	if e.Detached == nil {
		return errors.New("runner: detached sessions are not configured")
	}
	if meta.Role != roleReview || meta.TaskID != task.ID {
		return fmt.Errorf("runner: shim %s does not belong to the task %s", meta.ShimID, task.ID)
	}
	if meta.ActorID != "" {
		return fmt.Errorf("runner: shim %s carries an actor identity; detached reviewers are unacted", meta.ShimID)
	}
	if meta.Kind != shim.KindDuplex {
		return fmt.Errorf("runner: shim %s kind %q is not a duplex reviewer session", meta.ShimID, meta.Kind)
	}
	if task.PendingEffect != "" {
		return fmt.Errorf("runner: task %s carries a pending effect %q; a detached reviewer cannot resume", task.ID, task.PendingEffect)
	}
	runID, err := strconv.ParseInt(meta.RunID, 10, 64)
	if err != nil || runID <= 0 || strconv.FormatInt(runID, 10) != meta.RunID {
		return fmt.Errorf("runner: shim %s has a non-canonical run id %q", meta.ShimID, meta.RunID)
	}
	run, err := e.Store.Run(ctx, task.ID, runID)
	if err != nil {
		return fmt.Errorf("runner: reviewer run %d of task %s: %w", runID, task.ID, err)
	}
	if run.Role != roleReview || run.TaskID != task.ID || run.ActorID != "" {
		return fmt.Errorf("runner: run %d is not the unacted reviewer run of task %s", runID, task.ID)
	}
	if run.PID != 0 && (meta.ChildPID != run.PID || meta.ChildStartTime != run.ProcessStartTime) {
		return fmt.Errorf("runner: shim %s child identity does not match the durable reviewer run", meta.ShimID)
	}
	binding, err := loadReviewContinuation(run, &task)
	if err != nil {
		return err
	}
	if binding.Backend != run.Backend || binding.Model != run.Model {
		return fmt.Errorf("runner: continuation backend/model %s/%s does not match run %d %s/%s",
			binding.Backend, binding.Model, run.ID, run.Backend, run.Model)
	}
	ws := Workspace{Dir: binding.TaskWorkspace, BaseSHA: binding.FrozenBase, Branch: task.Branch}
	scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: binding.FrozenBase}
	// Parse the stored typed result up front. A stored result that fails
	// validation is never silently replayed: fail closed.
	parsed, perr := parseStoredReviewerResult(binding)
	if perr != nil && binding.Result != nil {
		return perr
	}
	// Already-applied shortcut: a stored result that exactly matches the
	// applied task metadata continues the remaining gates or finalizes only —
	// never a new review turn and never a second round increment. It is
	// gated behind the local worktree proof and a verified Attach below.
	applied := perr == nil && outcomeApplied(&task, binding, parsed) && appliedRoundsMatch(&task, run, binding, parsed)
	// CI routing clears the candidate freeze and approval. A matching
	// historical report can remain, even when this turn never applied.
	ciRouted := perr == nil && parsed.Decision == review.Approve && binding.CIRoute.applied(&task)
	if !ciRouted && perr == nil && parsed.Decision == review.Approve {
		ciRouted, err = e.repliedToCIRoute(ctx, task, run, binding)
		if err != nil {
			return err
		}
	}
	if !applied && !ciRouted && task.State != store.Reviewing {
		return fmt.Errorf("runner: shim %s does not belong to the reviewing task %s", meta.ShimID, task.ID)
	}
	if ciRouted {
		if err := matchStoredSessionID(run, binding.Result); err != nil {
			return err
		}
	}
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		return err
	}
	if err := e.proveReviewWorkspaces(ctx, repo, ws, scratch, binding); err != nil {
		return err
	}
	cfg := SessionConfig{Role: resumeReviewerRole(repo, run), WorkDir: scratch.Dir, SessionID: run.SessionID}
	attached, attachErr := e.Detached.Attach(ctx, cfg, meta, strconv.FormatInt(run.ID, 10))
	if attachErr != nil {
		// The shim was never adopted: no Detach and no Close signal.
		return fmt.Errorf("runner: attach detached reviewer %s: %w", meta.ShimID, attachErr)
	}
	session := &reviewerSession{DetachableSession: attached}
	// The reattached handle is released unconditionally on every return
	// path: Detach is a signal-free no-op after a successful Close and
	// preserves the shim on hot detaches.
	defer session.release()
	// A preexisting exit.json distinguishes offline readiness: until the
	// durable review state and the run finish are in place, ready stays
	// unsignalled.
	_, exitErr := shim.ReadExit(meta.Dir)
	offline := exitErr == nil
	// Reopen the same run log for an active run; a finished run has no
	// writer and must carry a stored result.
	var writer *runlog.Writer
	if run.Status == "starting" || run.Status == "running" {
		writer, err = runlog.Reopen(ctx, e.Store, e.LogRoot, run)
		if err != nil {
			// A handle was opened: the deferred release detaches it, never
			// Close/signals a kill.
			return fmt.Errorf("runner: reopen reviewer run %d log: %w", run.ID, err)
		}
		// The reopened writer handle is released unconditionally; after a
		// Finish it is an idempotent no-op.
		defer func() { _ = writer.Close() }()
	} else if binding.Result == nil {
		return fmt.Errorf("runner: reviewer run %d finished without a durable result", run.ID)
	}
	if applied || ciRouted {
		var cause error
		if ciRouted {
			cause = errors.New(binding.CIRoute.Summary)
		}
		return e.resumeAppliedReviewer(ctx, task, run, binding, ws, scratch, session, writer, notify, cause)
	}
	if !offline {
		// Live attach: local validation and reopen are done, so the new
		// daemon is safe. The prompt is never re-sent and the turn is not
		// re-anchored.
		notify()
		return e.resumeLiveReviewer(ctx, task, repo, run, binding, ws, scratch, session, writer, notify)
	}
	return e.resumeOfflineReviewer(ctx, task, repo, run, binding, ws, scratch, session, writer, notify)
}

// appliedRoundsMatch requires the exact review round bookkeeping implied by
// the durable outcome: non-Wait verdicts increment the round, Wait verdicts
// leave it untouched, and the run attempt encodes the prior rounds. Any
// inexact bookkeeping fails closed.
func appliedRoundsMatch(task *store.Task, run store.Run, binding reviewContinuation, parsed *review.Verdict) bool {
	expected := run.Attempt - 1
	if parsed.Decision != review.Wait {
		expected = run.Attempt
	}
	return task.ReviewRounds == expected
}

// resumeLiveReviewer consumes the still-running detached reviewer turn from
// the reattached session (or applies an already-stored result when the turn
// finished durably before the restart), then applies the shared gates.
func (e *Engine) resumeLiveReviewer(ctx context.Context, task store.Task, repo config.Repo, run store.Run,
	binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, notify func(),
) error {
	verdict, result := binding.storedVerdict()
	if binding.Result != nil && verdict == nil {
		return fmt.Errorf("runner: stored reviewer result in run %d is invalid", run.ID)
	}
	if verdict == nil {
		var err error
		verdict, result, err = e.consumeReviewerTurn(ctx, session, writer, &run, scratch, binding.CandidateHEAD)
		if err != nil {
			if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
				return ErrHotDetach
			}
			// Determinate turn failure: settle the task failure FIRST, then
			// finish the failed run durably (checked), then close the
			// driver and clean the scratch. A failed e.fail or finish keeps
			// the handle (the deferred release detaches it).
			if ferr := e.fail(ctx, task, err); ferr != nil {
				return errors.Join(err, ferr)
			}
			if writer != nil {
				if ferr := finishReviewerRun(ctx, writer, run, err); ferr != nil {
					return errors.Join(err, ferr)
				}
			}
			notify()
			_ = e.teardownDetachedReviewer(ctx, session, ws, scratch, run)
			return nil
		}
	} else if err := matchStoredSessionID(run, binding.Result); err != nil {
		return err
	} else {
		run.TokensIn, run.TokensOut = binding.Result.TokensIn, binding.Result.TokensOut
		run.Summary = safeAttentionReport(verdict.Summary)
	}
	notify()
	return e.finishResumedReviewer(ctx, task, repo, run, binding, ws, scratch, session, writer, verdict, result, notify)
}

// resumeOfflineReviewer completes a reviewer whose shim already exited
// (preexisting exit.json): the driver replayed the journal, so the same
// SessionTurnFinished arrives through Events without requiring the old
// daemon's partial log to hold a terminal event. ready is signalled at the
// offline terminal checkpoint prior to CI: a positive verdict right after
// the typed result is durably persisted, a negative one only after the
// failed run is finished.
func (e *Engine) resumeOfflineReviewer(ctx context.Context, task store.Task, repo config.Repo, run store.Run,
	binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, notify func(),
) error {
	verdict, result := binding.storedVerdict()
	if binding.Result != nil && verdict == nil {
		return fmt.Errorf("runner: stored reviewer result in run %d is invalid", run.ID)
	}
	if verdict == nil {
		if writer == nil {
			return fmt.Errorf("runner: reviewer run %d finished without a durable result", run.ID)
		}
		var err error
		verdict, result, err = e.consumeReviewerTurn(ctx, session, writer, &run, scratch, binding.CandidateHEAD)
		if err != nil {
			if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
				return ErrHotDetach
			}
			if ferr := e.fail(ctx, task, err); ferr != nil {
				return errors.Join(err, ferr)
			}
			if writer != nil {
				if ferr := finishReviewerRun(ctx, writer, run, err); ferr != nil {
					return errors.Join(err, ferr)
				}
			}
			notify()
			_ = e.teardownDetachedReviewer(ctx, session, ws, scratch, run)
			return nil
		}
	} else if err := matchStoredSessionID(run, binding.Result); err != nil {
		return err
	} else {
		run.TokensIn, run.TokensOut = binding.Result.TokensIn, binding.Result.TokensOut
		run.Summary = safeAttentionReport(verdict.Summary)
	}
	return e.finishResumedReviewer(ctx, task, repo, run, binding, ws, scratch, session, writer, verdict, result, notify)
}

// matchStoredSessionID verifies that a stored result's session identity
// agrees with the run's persisted identity before any verdict is applied: a
// run that already carries an identity is never rewritten, an absent one is
// filled from the stored result.
func matchStoredSessionID(run store.Run, result *reviewerTurnResult) error {
	if result.SessionID != "" && run.SessionID != "" && run.SessionID != result.SessionID {
		return fmt.Errorf("stored reviewer result session identity %q does not match the run identity %q",
			result.SessionID, run.SessionID)
	}
	return nil
}

// storedVerdict returns the parsed verdict and typed result already frozen
// in the binding, or nil when the resume must consume the turn.
func (b reviewContinuation) storedVerdict() (*review.Verdict, *reviewerTurnResult) {
	if b.Result == nil {
		return nil, nil
	}
	parsed, err := parseStoredReviewerResult(b)
	if err != nil {
		return nil, nil
	}
	return parsed, b.Result
}

// finishResumedReviewer persists the typed result (if new) BEFORE any
// post-review gates, runs the shared post-review gates, finishes the run
// row, and closes the driver and scratch only after the resulting task
// state is durable. A positive verdict signals readiness right after the
// durable typed result — before potentially lengthy CI revalidation — while
// a negative verdict signals only once its attention/failure state and run
// finish are settled. On the live path ready was already signalled and
// notify is a no-op.
func (e *Engine) finishResumedReviewer(ctx context.Context, task store.Task, repo config.Repo, run store.Run,
	binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, verdict *review.Verdict, result *reviewerTurnResult, notify func(),
) error {
	if err := e.applyDetachedOutcome(ctx, &task, repo, &run, &binding, ws, scratch, session, writer, verdict, result, notify); err != nil {
		return err
	}
	if store.IsActive(task.State) {
		return e.Run(ctx, task)
	}
	return nil
}

// resumeAppliedReviewer finalizes a reviewer whose outcome was already
// durably applied before the restart. It runs only behind the local
// worktree proof and a verified Attach: the active idle shim is closed only
// after a durable same-run finish (no new run, no round increment), the
// remaining gates run only for a task still reviewing, and the scratch is
// cleaned. ready is signalled after the run finish and the task continues
// through the standard pipeline when active.
func (e *Engine) resumeAppliedReviewer(ctx context.Context, task store.Task, run store.Run,
	binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, notify func(), cause error,
) error {
	if run.Status == "starting" || run.Status == "running" {
		if hotDetach(ctx, nil) {
			return ErrHotDetach
		}
		if writer == nil {
			var err error
			writer, err = runlog.Reopen(ctx, e.Store, e.LogRoot, run)
			if err != nil {
				return fmt.Errorf("runner: reopen reviewer run %d log: %w", run.ID, err)
			}
			defer func() { _ = writer.Close() }()
		}
		run.TokensIn, run.TokensOut = binding.Result.TokensIn, binding.Result.TokensOut
		if err := finishReviewerRun(ctx, writer, run, cause); err != nil {
			return err
		}
	}
	// The same run is durably finished (or already was): safe to close the
	// idle shim now. A failed close keeps the scratch and sidecar.
	if err := session.Close(); err != nil {
		return err
	}
	notify()
	if task.State == store.Reviewing {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return err
		}
		if err := e.routeReviewCIError(ctx, &task, repo, e.afterReview(ctx, &task, repo, ws)); err != nil {
			if hotDetach(ctx, err) {
				return ErrHotDetach
			}
			return err
		}
	}
	// The scratch and sidecar stay until the remaining afterReview gates
	// are complete; only then are they removed.
	if err := e.cleanupDetachedReview(context.WithoutCancel(ctx), ws, scratch); err != nil {
		slog.Warn("runner: detached review scratch cleanup failed", "error", safeAttentionReport(err.Error()))
		return err
	}
	if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
		slog.Warn("runner: reviewer continuation removal failed", "error", safeAttentionReport(err.Error()))
	}
	if cause != nil && binding.CIRoute.State == store.NeedsInput && task.State != store.Queued {
		// The reply can arrive after startup read NeedsInput. If running
		// workers kept the slot, the adopted execution must continue at Lead
		// after Reviewer cleanup. A queued task goes back to the scheduler.
		current, err := e.Store.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Running {
			return nil
		}
		if task.State == store.NeedsInput {
			replied, err := e.repliedToCIRoute(ctx, current, run, binding)
			if err != nil || !replied {
				return err
			}
		}
		task = current
	}
	if store.IsActive(task.State) {
		return e.Run(ctx, task)
	}
	return nil
}

// cleanupDetachedReview reuses the existing cleanup's git checks to remove
// the detached review checkout after durable completion.
func (e *Engine) cleanupDetachedReview(ctx context.Context, ws, scratch Workspace) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return e.Worktrees.CleanupReview(cctx, ws, scratch)
}
