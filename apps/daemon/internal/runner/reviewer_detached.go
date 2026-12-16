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

// detachedCIRoute records the intent and failed-check context. Correlated
// routes require the exact matching attention or mailbox row in SQLite.
type detachedCIRoute struct {
	Summary         string `json:"summary"`
	State           string `json:"state"`
	ReviewRounds    int    `json:"review_rounds"`
	CIRepairRounds  int    `json:"ci_repair_rounds"`
	BaseDriftRounds int    `json:"base_drift_rounds"`
	Correlated      bool   `json:"correlated,omitempty"`
}

// reviewContinuation is the frozen binding persisted beside the verified
// run log before a detached reviewer launches. It lets a new daemon resume
// the exact review turn without re-sending the prompt, and fails closed when
// the binding is missing or tampered.
type reviewContinuation struct {
	Version          int    `json:"version"`
	RunID            int64  `json:"run_id"`
	TaskID           string `json:"task_id"`
	Repo             string `json:"repo"`
	PRNumber         int    `json:"pr_number"`
	CandidateHEAD    string `json:"candidate_head"`
	FrozenBase       string `json:"frozen_base"`
	TaskWorkspace    string `json:"task_workspace"`
	ScratchWorkspace string `json:"scratch_workspace"`
	Backend          string `json:"backend"`
	Provider         string `json:"provider,omitempty"`
	ConfiguredModel  string `json:"model"`
	// Provider keeps the launch profile for affinity and diagnostics only;
	// route pinning is owned by the session route file beside the session.
	Model    string `json:"-"` // recorded run model, for recovery binding validation
	PRDigest string `json:"pr_digest"`
	// Optional frozen Issue contract digest (#350). Absent on sidecars from
	// before the digest existed, which keeps continuationVersion at 1.
	IssueDigest  string                     `json:"issue_digest,omitempty"`
	Requirements []review.RequirementStatus `json:"requirements,omitempty"`
	// StructuredOutput marks a Claude reviewer launched with the daemon's
	// verdict output schema (additive). Absent on older sidecars, which
	// keep the pre-schema bare-JSON parser mode.
	StructuredOutput bool `json:"structured_output,omitempty"`
	// DecisionFile is the scratch-relative basename of the daemon-owned formal
	// non-Claude reviewer decision file. Absent on older sidecars and Claude.
	DecisionFile string              `json:"decision_file,omitempty"`
	Result       *reviewerTurnResult `json:"result,omitempty"`
	CIRoute      *detachedCIRoute    `json:"ci_route,omitempty"`
	// CIWaitParked marks a validated approval that may park the task on the
	// durable hosted-CI wait (#515). The marker is persisted before the
	// post-review gates run; CommittedReviewerCIHandoff proves the exact
	// parked task/run binding before treating it as a committed cleanup
	// route, so a crash between the park commit and teardown still settles
	// idempotently without replaying the Reviewer or the CI handoff.
	CIWaitParked bool `json:"ci_wait_parked,omitempty"`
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
	b.Model = b.ConfiguredModel
	if store.ModelUnresolved(b.ConfiguredModel) && !store.ModelUnresolved(run.Model) {
		// Keep the configured value in the frozen binding and its CI digest.
		b.Model = run.Model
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
	if filepath.Clean(scratch.Dir) != filepath.Clean(b.ScratchWorkspace) {
		return errors.New("runner: frozen reviewer continuation does not match the resolved workspaces")
	}
	if err := e.proveReviewWorkspace(ctx, repo, ws, b); err != nil {
		return err
	}
	if err := validateReviewLayout(b.TaskWorkspace, b.ScratchWorkspace); err != nil {
		return err
	}
	// The scratch sits beneath the task workspace's .reviews directory
	// which itself lives under the managed worktrees cache, so the same
	// managed validation applies and binds its git common dir to the
	// task workspace's repo.
	if wt, ok := e.Worktrees.(*Worktrees); ok {
		if err := wt.validateWorkspace(ctx, &repo, scratch); err != nil {
			return err
		}
	}
	head, err := e.Worktrees.Head(ctx, scratch)
	if err != nil {
		return fmt.Errorf("runner: review scratch is not a live worktree: %w", err)
	}
	if head != b.CandidateHEAD {
		return fmt.Errorf("runner: review scratch HEAD %s does not match the frozen candidate %s", head, b.CandidateHEAD)
	}
	return nil
}

// proveReviewWorkspace proves only the task workspace half of the detached
// review topology: the managed layout, the preserved task branch identity
// and the frozen candidate HEAD. The scratch half is skipped exactly when a
// previous verified cleanup pass already removed it.
func (e *Engine) proveReviewWorkspace(ctx context.Context, repo config.Repo, ws Workspace, b reviewContinuation) error {
	if filepath.Clean(ws.Dir) != filepath.Clean(b.TaskWorkspace) {
		return errors.New("runner: frozen reviewer continuation does not match the resolved workspaces")
	}
	// Reuse the existing managed-worktree validation instead of a duplicate
	// prover: the workspace must sit in this repo's managed cache with a
	// matching Git common dir and the preserved task branch identity.
	if wt, ok := e.Worktrees.(*Worktrees); ok {
		if err := wt.validateWorkspace(ctx, &repo, ws); err != nil {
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
	return e.reviewDetachedBound(ctx, task, repo, ws, head, frozen, digest, record, prompt, "")
}

// reviewDetachedBound carries the frozen Issue contract digest into the
// continuation sidecar; an empty digest keeps the legacy unbound behavior.
func (e *Engine) reviewDetachedBound(ctx context.Context, task *store.Task, repo config.Repo, ws Workspace,
	head, frozen, digest string, record store.Run, prompt, issueDigest string, requirements ...review.RequirementStatus,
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
	decisionFile, prompt, err := prepareReviewSubmissionPrompt(scratch.Dir, repo.Roles.Reviewer.Backend, prompt)
	if err != nil {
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
	// The full reviewer role (including Sandbox) keeps the detached session
	// identical to a direct one. Pi needs its own session directory.
	cfg := SessionConfig{Role: repo.Roles.Reviewer, WorkDir: scratch.Dir, Prompt: prompt,
		SessionDir: reviewerSessionDir(e.LogRoot, task.ID)}
	cfg.claudeOutputSchema = reviewerOutputSchema(repo.Roles.Reviewer.Backend)
	cfg.reviewDecisionFile = decisionFile
	// Bind the board to this reviewer run.
	cfg.BoardIdentity = BoardIdentity{TaskID: task.ID, Role: roleReview, RunID: run.ID}
	// The frozen binding must be on disk before the reviewer launches so any
	// restart can resume the exact turn. The persisted structured flag is
	// derived from the actual session schema configuration.
	binding := reviewContinuation{
		Version: continuationVersion, RunID: run.ID, TaskID: task.ID, Repo: task.Repo, PRNumber: task.PRNumber,
		CandidateHEAD: head, FrozenBase: frozen, TaskWorkspace: ws.Dir, ScratchWorkspace: scratch.Dir,
		Backend: record.Backend, Provider: repo.Roles.Reviewer.Provider, ConfiguredModel: record.Model, PRDigest: digest,
		IssueDigest: issueDigest, Requirements: requirements,
		StructuredOutput: cfg.claudeOutputSchema != "",
		DecisionFile:     decisionFile,
	}
	if err := saveReviewContinuation(run, binding); err != nil {
		err = fmt.Errorf("persist detached reviewer continuation: %w", err)
		_ = finishRun(ctx, writer, run, err)
		_ = e.cleanupDetachedReview(ctx, ws, scratch)
		return err
	}
	detachable := e.Detached.New(ShimIdentity{TaskID: task.ID, Role: roleReview, RunID: strconv.FormatInt(run.ID, 10)})
	if cfg.Role.Backend == "codex" {
		if raw, ok := detachable.(*stdioDriver); ok {
			detachable = newCodexRetryDriver(raw)
		}
	}
	session := &reviewerSession{DetachableSession: detachable}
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
		cause := fmt.Errorf("prompt detached reviewer: %w", err)
		if !hotDetach(ctx, err) {
			cause = errors.Join(cause, e.saveReviewerModel(ctx, &run, session.SessionID(), reportedSessionModel(session.DetachableSession)))
		}
		if strings.Contains(err.Error(), "cyberPolicy") && !hotDetach(ctx, err) {
			cause := terminalTurnError{cause}
			if handled, settleErr := e.settleOrTakeover(ctx, task, run, binding, ws, scratch, session, writer, cause); handled {
				return settleErr
			}
			if handled, takeoverErr := e.finishReviewerTakeover(ctx, task, repo, run, binding, ws, scratch, session, writer, cause); handled {
				return takeoverErr
			}
		}
		return e.failDetachedLaunch(ctx, session, writer, run, ws, scratch, cause)
	}
	verdict, result, turnErr := e.consumeReviewerTurn(ctx, session, writer, &run, scratch, head, binding)
	if turnErr != nil {
		if errors.Is(turnErr, ErrHotDetach) || hotDetach(ctx, nil) {
			// Hot-cancel: the deferred release detaches and closes the writer
			// without finalizing; the active run, scratch and frozen
			// continuation stay for the next owner.
			return ErrHotDetach
		}
		if handled, settleErr := e.settleOrTakeover(ctx, task, run, binding, ws, scratch, session, writer, turnErr); handled {
			return settleErr
		}
		if handled, takeoverErr := e.finishReviewerTakeover(ctx, task, repo, run, binding, ws, scratch, session, writer, turnErr); handled {
			return takeoverErr
		}
		// Determinate turn failure: finish the failed run durably before
		// closing the driver; Engine.Run routes the redacted cause into
		// e.fail. A failed finish keeps the shim handle (the deferred
		// release detaches it) and never removes the scratch or sidecar.
		if ferr := finishReviewerRun(ctx, writer, run, turnErr); ferr != nil {
			return errors.Join(turnErr, ferr)
		}
		return errors.Join(turnErr, e.teardownDetachedReviewer(ctx, session, ws, scratch, run))
	}
	// The initial completion shares the resumed path's safe complete+
	// finalize helper, so known gate failures settle the task through
	// e.fail instead of leaking an active shim.
	return e.applyDetachedOutcome(ctx, task, repo, &run, &binding, ws, scratch, session, writer, verdict, result, func() {})
}

// reviewerSessionDir reuses the managed task session directory layout
// (logs/sessions/<task>/<actor>) so Pi reviewers own a stable session
// location across detached resumes without dirtying the review checkout.
func reviewerSessionDir(logRoot, taskID string) string {
	if logRoot == "" {
		return ""
	}
	return filepath.Join(logRoot, "sessions", taskID, roleReview)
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
	// Persist the hosted-CI wait marker before the gates: if this execution
	// parks the task and stops before teardown, restart proves the exact
	// parked binding below and settles the old reviewer cleanup without
	// replaying the Reviewer or a CI handoff.
	if verdict.Decision == review.Approve && !binding.CIWaitParked {
		binding.CIWaitParked = true
		if err := saveReviewContinuation(*run, *binding); err != nil {
			return err
		}
	}
	rerunHandled := false
	if err := e.completeReviewBound(ctx, task, repo, ws, binding.CandidateHEAD, binding.FrozenBase,
		binding.PRDigest, binding.IssueDigest, verdict, result.Text, run.ID); err != nil {
		if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
			return ErrHotDetach
		}
		// Issue #517: the rerun orchestration may own this infrastructure
		// failure before any repair handoff exists. A handled outcome leaves
		// the task row durable in its next state and falls through to the
		// run finalization tail; the detached handoff is never marked
		// committed merely because the rerun path returned nil.
		handled, rerunErr := e.rerunReviewCIHandled(ctx, task, repo, err)
		if rerunErr != nil {
			return rerunErr
		}
		if !handled {
			handoff, saveErr := prepareDetachedCIHandoff(task, repo, *run, binding, err)
			if saveErr != nil {
				return saveErr
			}
			if handoff != "" {
				// Register the common hold before the commit can expose a reply
				// successor, so no admission window opens around the commit.
				e.holdReviewerCIHandoff(task.ID, err)
			}
			routeErr := e.commitReviewCIHandoff(ctx, task, repo, err, handoff)
			if routeErr != nil {
				if handoff != "" {
					e.Store.ReleaseTaskHold(task.ID)
				}
				if ferr := e.fail(ctx, *task, routeErr); ferr != nil {
					return errors.Join(err, ferr)
				}
			}
			committed := handoff != "" && routeErr == nil
			if !committed {
				current, ferr := e.Store.Task(ctx, task.ID)
				if ferr != nil {
					return errors.Join(err, ferr)
				}
				*task = current
			}
			if writer != nil {
				if ferr := finishReviewerRun(ctx, writer, *run, err); ferr != nil {
					if committed {
						// The committed route already owns the durable state:
						// defer the cleanup instead of a task failure.
						return e.deferReviewerCleanup(task.ID, errors.Join(err, ferr))
					}
					return errors.Join(err, ferr)
				}
			}
			notify()
			if committed {
				// The committed route owns this teardown: a failed or
				// unconfirmed close preserves the frozen sidecar, the scratch
				// and the finished recovery run, and Engine.fail passes the
				// wrapped error to the scheduler without a failure write.
				if teardownErr := e.closeAndCleanupReviewerCIHandoff(ctx, session, ws, scratch, *run); teardownErr != nil {
					return e.deferReviewerCleanup(task.ID, teardownErr)
				}
				// A reply, steer or cancel can arrive while the old execution
				// closes. Give the pipeline the task as it stands after cleanup.
				current, ferr := e.Store.Task(ctx, task.ID)
				e.Store.ReleaseTaskHold(task.ID)
				if ferr != nil {
					return ferr
				}
				*task = current
				return nil
			}
			_ = e.teardownDetachedReviewer(ctx, session, ws, scratch, *run)
			return nil
		}
		// handled by the #517 rerun orchestration: fall through to the
		// durable run finalization tail with no handoff committed.
		rerunHandled = true
	}
	if rerunHandled {
		// The rerun path owns the durable row (possibly parked behind its
		// due gate): refresh so the successor does not re-run a queued task.
		if current, ferr := e.Store.Task(ctx, task.ID); ferr == nil {
			*task = current
		}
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
	run *store.Run, scratch Workspace, head string, binding reviewContinuation,
) (*review.Verdict, *reviewerTurnResult, error) {
	hooks := Hooks{
		Trace: func(entry runlog.Entry) error {
			if entry.Type == "" {
				return nil
			}
			return writer.Trace(ctx, entry)
		},
		Model: func(id, model string) error {
			return e.saveReviewerModel(ctx, run, id, model)
		},
	}
	res, err := waitSingleTurn(ctx, session, hooks, binding.DecisionFile != "" && reviewerUsesDecisionFile(binding.Backend))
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
	parsed, decisionText, err := binding.resolveSubmission(scratch.Dir, res.Text)
	if err != nil {
		return nil, nil, terminalTurnError{err}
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
		Text: decisionText, SessionID: run.SessionID,
		TokensIn: res.Usage.In, TokensOut: res.Usage.Out,
	}, nil
}

func (e *Engine) saveReviewerModel(ctx context.Context, run *store.Run, id, model string) error {
	if store.ModelUnresolved(model) {
		return nil
	}
	if id != "" && run.SessionID != "" && id != run.SessionID {
		return fmt.Errorf("reviewer turn session identity %q does not match the stored run identity %q", id, run.SessionID)
	}
	resolved, err := e.Store.ResolveRunModel(ctx, *run, model)
	if err != nil {
		return fmt.Errorf("persist reviewer model: %w", err)
	}
	run.Model = resolved
	return nil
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
func outcomeApplied(task *store.Task, binding reviewContinuation, parsed *review.Verdict, verificationHeld bool) bool {
	if binding.Result == nil || task.ReviewReport != binding.Result.Text ||
		task.ReviewedBaseSHA != binding.FrozenBase {
		return false
	}
	// The frozen Issue contract digest binds the applied outcome to the exact
	// issue body the reviewer saw (#350). Bindings recorded before the digest
	// existed stay unbound, so only a nonempty digest is enforced.
	if binding.IssueDigest != "" && task.ReviewedIssueDigest != binding.IssueDigest {
		return false
	}
	switch parsed.Decision {
	case review.Approve:
		return task.ReviewedSHA == binding.CandidateHEAD || verificationHeld
	case review.Wait:
		return task.ReviewedSHA == "" && task.ResumeState == store.Reviewing
	default:
		return task.ReviewedSHA == "" && task.ResumeState == store.Running
	}
}

// resumeReviewerRole reuses the repo role when its backend, provider and
// model match the frozen launch configuration.
func resumeReviewerRole(repo config.Repo, binding reviewContinuation) config.Role {
	if repo.Roles.Reviewer.Backend == binding.Backend && repo.Roles.Reviewer.Provider == binding.Provider &&
		repo.Roles.Reviewer.Model == binding.ConfiguredModel {
		return repo.Roles.Reviewer
	}
	return config.Role{Backend: binding.Backend, Provider: binding.Provider, Model: binding.ConfiguredModel}
}

// ResumeReviewer reattaches the exact detached Reviewer run. Both live and
// offline attachments use the run ID anchor. For a committed CI handoff,
// readiness follows the old run's durable finish, authenticated close, and
// scratch cleanup. An ordinary attachment instead reports readiness at its
// live attach or offline completion checkpoint.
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
	old, err := loadReviewerExecution(ctx, e.Store, task.ID, meta)
	if err != nil {
		return err
	}
	task, run, binding := old.task, old.run, old.binding
	ciRouted, err := old.committedCIHandoff(ctx, e.Store)
	if err != nil {
		return err
	}
	if task.PendingEffect != "" && !ciRouted {
		return fmt.Errorf("runner: task %s carries a pending effect %q; a detached reviewer cannot resume", task.ID, task.PendingEffect)
	}
	ws := Workspace{Dir: binding.TaskWorkspace, BaseSHA: binding.FrozenBase, Branch: task.Branch}
	scratch := Workspace{Dir: binding.ScratchWorkspace, BaseSHA: binding.FrozenBase}
	// A committed CI handoff whose scratch is already gone — a previous
	// verified pass removed it but failed at the frozen sidecar — must still
	// settle idempotently instead of failing forever on the missing path.
	// The shortcut is gated on the exact committed proof above plus a
	// durably finished run with a frozen result: a still-active turn without
	// its scratch workdir is a conflict the resume refuses.
	settledScratch := false
	if ciRouted {
		if _, statErr := os.Lstat(scratch.Dir); errors.Is(statErr, os.ErrNotExist) {
			if run.Status == "starting" || run.Status == "running" || binding.Result == nil {
				return fmt.Errorf("runner: committed CI handoff for run %d owes a scratch cleanup but the scratch %s is already gone", run.ID, scratch.Dir)
			}
			settledScratch = true
		} else if statErr != nil {
			return fmt.Errorf("runner: inspect detached review scratch: %w", statErr)
		}
	}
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
	verificationHeld := false
	if perr == nil && parsed.Decision == review.Approve && task.State == store.NeedsInput &&
		task.ResumeState == store.Reviewing && task.ReviewedSHA == "" {
		attention, err := e.Store.OpenAttention(ctx, task.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if detail := attention.ReviewVerification(); detail != nil {
			verificationHeld = attention.Revision == task.Revision && detail.PRNumber == binding.PRNumber &&
				detail.CandidateSHA == binding.CandidateHEAD && detail.BaseSHA == binding.FrozenBase &&
				detail.IssueDigest == binding.IssueDigest && !review.RequirementsComplete(detail.Requirements)
		}
	}
	applied := perr == nil && outcomeApplied(&task, binding, parsed, verificationHeld) && appliedRoundsMatch(&task, run, binding, parsed)
	if !ciRouted && (task.State == store.Cancelled ||
		!applied && (task.State != store.Reviewing || run.Status != "starting" && run.Status != "running")) {
		return fmt.Errorf("runner: shim %s does not belong to the reviewing task %s", meta.ShimID, task.ID)
	}
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		return err
	}
	if task.EffectiveBaseBranch != "" {
		repo.BaseBranch = task.EffectiveBaseBranch
	}
	if !ciRouted && task.State == store.Reviewing {
		repo, err = e.resolveTaskTarget(ctx, &task, repo, true)
		if err != nil {
			return err
		}
	}
	if settledScratch {
		// The scratch is already removed: prove only the task workspace so
		// the idempotent settle can finish the retained sidecar without
		// demanding a live review checkout that no longer exists.
		if err := e.proveReviewWorkspace(ctx, repo, ws, binding); err != nil {
			return err
		}
	} else if err := e.proveReviewWorkspaces(ctx, repo, ws, scratch, binding); err != nil {
		return err
	}
	cfg := SessionConfig{Role: resumeReviewerRole(repo, binding), WorkDir: scratch.Dir, SessionID: run.SessionID,
		SessionDir: reviewerSessionDir(e.LogRoot, task.ID)}
	cfg.reviewDecisionFile = binding.DecisionFile
	// The schema is restored only for bindings that persisted it; an absent
	// flag means an older Claude turn without a trusted decision channel.
	if binding.StructuredOutput && binding.Backend == config.BackendClaude {
		cfg.claudeOutputSchema = reviewerOutputSchema(config.BackendClaude)
	}
	if ciRouted && cfg.SessionID == "" {
		cfg.SessionID = binding.Result.SessionID
	}
	// Route pinning is owned by the session route file beside the session;
	// a healthy running shim survives configuration changes without a
	// current-connection check on resume.
	turnID := strconv.FormatInt(run.ID, 10)
	attached, attachErr := e.Detached.Attach(ctx, cfg, meta, turnID)
	var session *reviewerSession
	if attachErr != nil {
		cause := fmt.Errorf("runner: attach detached reviewer %s: %w", meta.ShimID, attachErr)
		if !ciRouted {
			return cause
		}
		_, exitErr := shim.ReadExit(meta.Dir)
		if !errors.Is(exitErr, os.ErrNotExist) {
			return errors.Join(ErrUnverifiedReviewerAttachment, cause)
		}
		// The durable route and anchored result exist even if the dead Shim
		// never published an exit journal. No session is signalled in this case.
		if _, err := replayFloor(meta, turnID); err != nil {
			return errors.Join(ErrUnverifiedReviewerAttachment, cause, err)
		}
		if exited, err := shimProcessesExited(ctx, meta); err != nil || !exited {
			return errors.Join(ErrUnverifiedReviewerAttachment, cause, err)
		}
	} else {
		session = &reviewerSession{DetachableSession: attached}
		defer session.release()
		if driver, ok := attached.(*stdioDriver); ciRouted && ok && driver.transport.client == nil {
			if exited, err := shimProcessesExited(ctx, meta); err != nil || !exited {
				return errors.Join(ErrUnverifiedReviewerAttachment, errors.New("runner: offline Reviewer journal has a live or unverified process"), err)
			}
		}
	}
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
	if ciRouted {
		return e.settleReviewerCIHandoff(ctx, old, ws, scratch, session, writer, notify)
	}
	if applied {
		// The legacy replay entry: repairs a review milestone whose verdict
		// landed without its outbox row; queued or claimed markers stay skipped.
		e.enqueueReview(ctx, task, run.ID, run.Attempt, binding.CandidateHEAD, *parsed)
		return e.resumeAppliedReviewer(ctx, task, run, binding, ws, scratch, session, writer, notify)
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
		verdict, result, err = e.consumeReviewerTurn(ctx, session, writer, &run, scratch, binding.CandidateHEAD, binding)
		if err != nil {
			if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
				return ErrHotDetach
			}
			if handled, settleErr := e.settleOrTakeover(ctx, &task, run, binding, ws, scratch, session, writer, err); handled {
				if settleErr == nil {
					notify()
				}
				return settleErr
			}
			if handled, takeoverErr := e.finishReviewerTakeover(ctx, &task, repo, run, binding, ws, scratch, session, writer, err); handled {
				if takeoverErr == nil {
					notify()
				}
				return takeoverErr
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
		verdict, result, err = e.consumeReviewerTurn(ctx, session, writer, &run, scratch, binding.CandidateHEAD, binding)
		if err != nil {
			if errors.Is(err, ErrHotDetach) || hotDetach(ctx, nil) {
				return ErrHotDetach
			}
			if handled, settleErr := e.settleOrTakeover(ctx, &task, run, binding, ws, scratch, session, writer, err); handled {
				if settleErr == nil {
					notify()
				}
				return settleErr
			}
			if handled, takeoverErr := e.finishReviewerTakeover(ctx, &task, repo, run, binding, ws, scratch, session, writer, err); handled {
				if takeoverErr == nil {
					notify()
				}
				return takeoverErr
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
// remaining gates run only for a task still reviewing, and a committed CI
// handoff is torn down through the exact verified close-and-cleanup helper
// so an unconfirmed close never deletes recovery state or starts a
// successor. ready is signalled after the run finish and the task continues
// through the standard pipeline when active.
func (e *Engine) resumeAppliedReviewer(ctx context.Context, task store.Task, run store.Run,
	binding reviewContinuation, ws, scratch Workspace, session *reviewerSession,
	writer *runlog.Writer, notify func(),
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
		if err := finishReviewerRun(ctx, writer, run, nil); err != nil {
			return err
		}
	}
	// The same run is durably finished (or already was): safe to close the
	// idle shim now. A failed close keeps the scratch and sidecar.
	if err := session.Close(); err != nil {
		return err
	}
	notify()
	var handoff string
	if task.State == store.Reviewing {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return err
		}
		repo, err = e.resolveTaskTarget(ctx, &task, repo, true)
		if err != nil {
			return err
		}
		cause := e.afterReview(ctx, &task, repo, ws)
		// Issue #517: the rerun orchestration may own this infrastructure
		// failure before any handoff intent is journaled; a handled outcome
		// clears the cause so the resumed intent stays uncommitted and the
		// task continues from its durable row.
		handled, rerunErr := e.rerunReviewCIHandled(ctx, &task, repo, cause)
		if rerunErr != nil {
			return rerunErr
		}
		if handled {
			cause = nil
		}
		handoff, err = prepareDetachedCIHandoff(&task, repo, run, &binding, cause)
		if err != nil {
			return err
		}
		if handoff != "" {
			// Register the common hold before the commit can expose a reply
			// successor, so no admission window opens around the commit.
			e.holdReviewerCIHandoff(task.ID, cause)
		}
		if err := e.commitReviewCIHandoff(ctx, &task, repo, cause, handoff); err != nil {
			if handoff != "" {
				e.Store.ReleaseTaskHold(task.ID)
			}
			if hotDetach(ctx, err) {
				return ErrHotDetach
			}
			return err
		}
	}
	// The scratch and sidecar stay until the remaining afterReview gates are
	// complete; only then are they removed. A committed CI handoff requires
	// the exact verified teardown; without one the ordinary best-effort
	// cleanup ordering stays untouched.
	if handoff != "" {
		if err := e.closeAndCleanupReviewerCIHandoff(ctx, session, ws, scratch, run); err != nil {
			return e.deferReviewerCleanup(task.ID, err)
		}
	} else {
		if err := e.cleanupDetachedReview(context.WithoutCancel(ctx), ws, scratch); err != nil {
			slog.Warn("runner: detached review scratch cleanup failed", "error", safeAttentionReport(err.Error()))
			return err
		}
		if err := os.Remove(continuationPath(run)); err != nil && !os.IsNotExist(err) {
			slog.Warn("runner: reviewer continuation removal failed", "error", safeAttentionReport(err.Error()))
		}
	}
	current, err := e.Store.Task(ctx, task.ID)
	if handoff != "" {
		e.Store.ReleaseTaskHold(task.ID)
	}
	if err != nil {
		return err
	}
	if store.IsActive(current.State) {
		return e.Run(ctx, current)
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
