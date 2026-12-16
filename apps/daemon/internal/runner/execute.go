package runner

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
	"modernc.org/sqlite"
)

type GitHub interface {
	GetIssue(context.Context, config.Repo, string) (issue.Issue, error)
	CloseIssue(context.Context, config.Repo, int) error
	GetPR(context.Context, config.Repo, int) (merge.PullRequest, error)
	// GetCommit reads one exact, already-observed commit OID repo-scoped
	// (repos/{repo}/git/commits/{oid}) with its ordered parents. The merge
	// finalization proof gate is its only caller, so scheduling-only readers
	// never pay for it.
	GetCommit(context.Context, config.Repo, string) (merge.Commit, error)
	GetPRLifecycle(context.Context, config.Repo, int) (merge.PullRequest, error)
	// FindPR discovers the unique PR for a branch across all states and
	// confirms it with the narrow delivery read (identity, state, body — no
	// CI gate queries), so creation-recovery read-back stays cheap.
	FindPR(context.Context, config.Repo, string) (merge.PullRequest, bool, error)
	CreatePR(context.Context, config.Repo, string, string, string) (merge.PullRequest, error)
	UpdatePRBody(context.Context, config.Repo, int, string) error
	GetBranchSHA(context.Context, config.Repo, string) (string, bool, error)
	DeleteBranch(context.Context, config.Repo, string) error
}

type WorktreeManager interface {
	Prepare(context.Context, config.Repo, int, int) (Workspace, error)
	PrepareReview(context.Context, Workspace, string) (Workspace, error)
	CleanupReview(context.Context, Workspace, Workspace) error
	Head(context.Context, Workspace) (string, error)
	Commit(context.Context, Workspace) (string, error)
	LeadChangedFiles(context.Context, Workspace, string, string) ([]string, error)
	PushSHA(context.Context, config.Repo, Workspace, string) error
	// FetchBase refreshes origin/<repo.BaseBranch> and returns its current
	// tip SHA. Strict baseline gates use it as the authoritative Git read;
	// a failed fetch must surface as an error, never as inferred drift.
	FetchBase(context.Context, config.Repo, Workspace) (string, error)
	// ContainsBase reports whether the workspace HEAD already contains the
	// given base SHA as an ancestor (git merge-base --is-ancestor).
	ContainsBase(context.Context, Workspace, string) (bool, error)
	// LeadWorkspaceClean reports, strictly read-only, whether the workspace
	// has no staged, tracked or untracked changes relative to HEAD.
	LeadWorkspaceClean(context.Context, Workspace) (bool, error)
	// Cleanup removes the registered worktrees of a terminal issue while
	// retaining Git history; it is only invoked after a durable terminal
	// transition.
	Cleanup(context.Context, config.Repo, int) error
}

// Engine drives the Lead-based execution kernel. The Lead agent owns dynamic
// decomposition and delegation (via the cv-worker toolchain injected through
// TaskEnvironment); the daemon owns every remote write (branch push, PR,
// merge) and gates delivery writes behind durable pending-effect records.
type Engine struct {
	Store     *store.Store
	Publisher *audit.Publisher
	GitHub    GitHub
	Worktrees WorktreeManager
	Agent     AgentRunner
	Guard     *merge.Guard
	// MergeQueue, when non-nil together with repo.GitMergeQueue, owns the
	// native Git merge queue lane for that opt-in repo.
	MergeQueue  MergeQueue
	SkillsDir   string
	ResolveRepo func(context.Context, string) (config.Repo, error)
	// LockHotSettings, when set, takes the service hot-config read guard and
	// returns its release. Final admission resolves the repo under it so the
	// effective path and branch protection rules come from one config
	// snapshot that stays effective until the intent journal commits — the
	// release happens immediately before the remote write, and the guard is
	// never held across the write or its readback.
	LockHotSettings func() func()
	CIPollInterval  time.Duration
	CIWaitLimit     time.Duration
	// A nil factory uses the system clock. Tests can expire the window
	// at an exact guard read or write, independently of Git/SQLite latency.
	mergePollWindow func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// Now is the wall clock used by the durable hosted-CI wait policy
	// (#515 escalation bounds and reason elapsed time). Tests inject a
	// deterministic clock; nil keeps time.Now.
	Now func() time.Time
	// CIWaitRecheck optionally overrides the durable hosted-CI recheck
	// schedule (attempt 1 is the first park); nil keeps the shared
	// one-minute/two-minute/five-minute-capped default.
	CIWaitRecheck func(attempt int) time.Duration

	// LogRoot is the base directory for run telemetry (runlog) and sessions.
	LogRoot         string
	NewDriver       func(config.Role) (SessionDriver, error)
	TaskEnvironment func(context.Context, store.Task, Workspace, *TaskController) (map[string]string, func() error, error)

	// Detached, when non-nil, runs the independent reviewer as one native
	// duplex turn inside a detached shim so a hot restart can reattach
	// without re-sending the prompt. When nil, Engine.Agent is used unchanged.
	Detached *DetachedSessions

	// DrainMode optionally reports the node drain mode: "" when the node
	// is not draining, otherwise "stage" or "task". It is consulted only at
	// phase boundaries (and at CI polling iteration boundaries), never
	// inside a phase, so pending remote writes always finish first.
	DrainMode func(context.Context) (string, error)

	// CIRerun, when non-nil, owns the review-phase CI rerun orchestration
	// (issue #517) behind the runner-side private boundary. It stays nil
	// until the typed GitHub adapter lands; nil preserves the original flow.
	CIRerun ciRerunGateway
	// CIRerunSendDelay overrides the fixed inter-send delay in tests only;
	// zero uses the production ciRerunSendDelay.
	CIRerunSendDelay time.Duration
	// cirerunPrePostHook is the test seam that runs between the durable send
	// claim and the pre-POST admission fence; production leaves it nil.
	cirerunPrePostHook func()

	// ExternalBackoff spaces consecutive attempts on one waitable or
	// needs-human external failure (issue #454). It reads the hot baseline
	// per attempt; when nil the shared default schedule applies. The park
	// itself is derived by hitl.ExternalWaitPark.
	ExternalBackoff func(attempt int) time.Duration
}

func (e *Engine) Run(ctx context.Context, task store.Task) error {
	for ctx.Err() == nil && store.IsActive(task.State) {
		repo, err := e.ResolveRepo(ctx, task.Repo)
		if err != nil {
			return e.fail(ctx, task, err)
		}
		// Stage drain is checked before every phase, including the first one
		// after Claim. A pending effect is never skipped: it reconciles first
		// and drains only on the following boundary.
		if task.PendingEffect == "" {
			parked, err := e.drainPark(ctx, &task)
			if err != nil {
				return e.fail(ctx, task, err)
			}
			if parked {
				return nil
			}
		}
		if err := e.runPhase(ctx, &task, repo); err != nil {
			if errors.Is(err, errTaskParked) {
				// The controller parked the task and it was reclaimed to the
				// queue; the scheduler requeues it. No failure write starts
				// while the task is Parked.
				return nil
			}
			return e.fail(ctx, task, err)
		}
		// A phase that completed proves the stage can reach its remote again:
		// the task's wait episode ends here, so a later external failure starts
		// a fresh episode (and a fresh notice clock) instead of escalating the
		// old one. The clear is owner-guarded bookkeeping — a stale snapshot or
		// a concurrently moved row skips it without failing the run.
		e.clearWaitEpisode(ctx, &task)
	}
	return ctx.Err()
}

// drainPark parks the task when the node is draining in stage mode; task
// mode keeps driving the task to a waiting or terminal state. It returns
// true only when the task was actually persisted back to the queue; a task
// that reached a waiting/terminal state or still owes a remote write is
// reported as not parked by the transactional re-read.
func (e *Engine) drainPark(ctx context.Context, task *store.Task) (bool, error) {
	if e.DrainMode == nil {
		return false, nil
	}
	mode, err := e.DrainMode(ctx)
	if err != nil {
		return false, fmt.Errorf("node drain mode: %w", err)
	}
	if mode != "stage" {
		return false, nil
	}
	return e.parkQueued(ctx, task)
}

// drainStage reports whether the node is currently draining in stage mode.
func (e *Engine) drainStage(ctx context.Context) bool {
	if e.DrainMode == nil {
		return false
	}
	mode, err := e.DrainMode(ctx)
	return err == nil && mode == "stage"
}

// parkQueued moves a still-active task back to the scheduler queue at a
// safe phase boundary, preserving its actual resume state (including any
// durable review evidence). The transactional re-read keeps the update off
// tasks that reached a waiting/terminal state or still owe a remote write.
// It reports whether the park was applied.
func (e *Engine) parkQueued(ctx context.Context, task *store.Task) (bool, error) {
	var parked store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if !store.IsActive(current.State) || current.PendingEffect != "" {
			return nil
		}
		if current.ResumeState == "" || current.State == store.Merging {
			current.ResumeState = current.State
		}
		current.State = store.Queued
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		parked = current
		return nil
	})
	if err == nil && parked.ID != "" {
		*task = parked
	}
	return parked.ID != "" && err == nil, err
}

// parkAndStop parks the task after a drain-yield taken at a safe CI polling
// boundary; the review state was preserved, so the caller stops the phase.
func (e *Engine) parkAndStop(ctx context.Context, task *store.Task) error {
	_, err := e.parkQueued(ctx, task)
	return err
}

func (e *Engine) runPhase(ctx context.Context, task *store.Task, repo config.Repo) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	repo, err := e.resolveTaskTarget(ctx, task, repo, task.PendingEffect == "")
	if err != nil {
		return err
	}
	if task.PendingEffect != "" {
		err := e.recoverEffect(ctx, task, repo)
		if err != nil || task.PendingEffect != "" {
			return err
		}
		return e.reconcileLeadAction(ctx, task, true)
	}
	if err := e.reconcileLeadAction(ctx, task, false); err != nil {
		return err
	}
	switch task.State {
	case store.Running:
		return e.lead(ctx, task, repo)
	case store.Reviewing:
		return e.routeReviewCIError(ctx, task, repo, e.review(ctx, task, repo))
	case store.Merging:
		return e.merge(ctx, task, repo)
	}
	return nil
}

// auditTxStep enqueues one outbound milestone inside the caller's state
// transaction. It receives the post-mutation task row so the milestone's
// privacy envelope is judged over exactly the row that commits. A returned
// error is captured for the caller's best-effort handling and never aborts
// the surrounding transition.
type auditTxStep func(ctx context.Context, tx *store.Tx, task *store.Task) error

func (e *Engine) update(ctx context.Context, task *store.Task, fn func(*store.Task)) error {
	updated, err := e.Store.UpdateTask(ctx, task.ID, task.State, func(latest *store.Task) error {
		fn(latest)
		return nil
	})
	if err == nil {
		*task = updated
	}
	return err
}

// stageLabel maps internal task states to readable stage names for the
// human-facing reconcile prompt; unknown states fall back verbatim.
func stageLabel(state string) string {
	switch state {
	case store.Running:
		return "开发执行"
	case store.Reviewing:
		return "代码审查"
	case store.Merging:
		return "合并交付"
	}
	return state
}

func (e *Engine) fail(ctx context.Context, task store.Task, cause error) error {
	if errors.Is(cause, store.ErrDeferredReviewerCleanup) {
		// A committed Reviewer CI handoff deferred its verified teardown:
		// the durable route is already committed, so pass the actual error
		// to the scheduler without a failure write — a produced cleanup
		// error wins a concurrent hot-detach context.
		return cause
	}
	// A hot detach only cancels this daemon's ownership: it must never write
	// a failure state for the still-running detached work.
	if errors.Is(cause, ErrHotDetach) || errors.Is(context.Cause(ctx), ErrHotDetach) {
		return ErrHotDetach
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if task.ReconcileAction == store.ResumeBaseBranchCorrection && errors.Is(cause, store.ErrConflict) {
		return cause
	}
	// An ErrNoChanges that reaches the generic handler still asks what
	// changes are needed or whether the human wants to close the task.
	if task.State == store.Running && task.PendingEffect == "" && errors.Is(cause, ErrNoChanges) {
		return e.pauseForNoChanges(ctx, &task, cause)
	}
	// Upstream bounds: the prompt embeds the folded, redacted, bounded
	// summary of the cause. Producers already sanitize at their own
	// boundaries (the GitHub CLI sanitizer, the agent execution-error
	// summarizer); this final pass folds any remaining multi-line cause into
	// the single persisted diagnostic line with the shared placeholder.
	detail, storageFailure := store.StorageDiagnostic(cause)
	if storageFailure {
		cause = audit.FreshCause{Detail: detail}
	} else {
		detail = summarizeExecutionError(cause.Error())
	}
	// A classed external failure waits instead of demanding a human: the
	// shared policy derives the durable park from the typed evidence, the
	// per-task redacted cause, the hot backoff and the ordinary resume
	// derivation. Deterministic failures and causes without external-failure
	// evidence keep the reconcile pause.
	if park, ok := hitl.ExternalWaitPark(task, cause, detail, e.failureScope(ctx, task.Repo), e.ExternalBackoff, time.Now().UTC()); ok {
		return e.parkForExternalWait(ctx, &task, park)
	}
	prompt := fmt.Sprintf("%s阶段暂停，需要核对：%s", stageLabel(task.State), detail)
	// A rejected Lead verdict carries its audit-judged request excerpt only in
	// the task's stored reconcile reason, which the private Feishu channel
	// reads first. The attention prompt stays the fixed phase/cause: the
	// public legacy fallback scans it for status metadata, and the excerpt
	// must never reach GitHub evidence.
	attentionPrompt := prompt
	var rejected *leadVerdictRejectionError
	if errors.As(cause, &rejected) {
		prompt += rejected.privateAppendix()
	}
	err := e.commitTaskTx(ctx, &task, store.Reconcile, "reconcile_required", attentionPrompt, cause, func(t *store.Task) {
		t.ReconcileReason = prompt
		t.ResumeState = task.State
		t.ReconcileAction = ""
	}, nil, nil, func(tx *store.Tx, task *store.Task) (bool, error) {
		var metadataErr leadMetadataDeliveryError
		if !errors.As(cause, &metadataErr) {
			return false, nil
		}
		return false, enqueueLeadMetadataFact(tx, task.ID, publicLeadReply(metadataErr.Error()), metadataErr.field,
			reconcile.Parse(task.PendingEffect).Identity)
	})
	if err != nil {
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("%s: %w", detail, store.ErrConflict)
		}
		return store.PausePersistenceError{ExecutionGeneration: task.ExecutionGeneration,
			Diagnostic: attentionPrompt + ". Persist reconcile pause: " + store.FinalizationDiagnostic(err)}
	}
	if e.Publisher != nil && e.ResolveRepo != nil && audit.ReconcilePhase(task) != "" {
		e.enqueueAudit(ctx, "reconcile", func(ctx context.Context) error {
			repo, err := e.ResolveRepo(ctx, task.Repo)
			if err != nil {
				return err
			}
			if !repo.Enabled || repo.GitHubCommentFeedback {
				return nil
			}
			// The milestone renders from the same persisted-attention
			// evidence both Poller modes read — never from the live cause.
			return e.Publisher.EnqueueReconcile(ctx, task, task.Revision)
		})
	}
	return nil
}

// parkForExternalWait commits the derived external-wait park under the
// revision and execution-generation guard the store primitive applies, so a
// concurrent claim or a stale snapshot never parks a task this execution does
// not own. No attention row and no reconcile milestone are produced: an
// external wait needs no human attention. A moved row reports the conflict
// like the reconcile pause path; a failed park keeps the finalization hold
// semantics so the scheduler cannot strand an active attempt.
func (e *Engine) parkForExternalWait(ctx context.Context, task *store.Task, park store.ExternalWaitPark) error {
	var parked store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		parked, err = tx.ParkExternalWait(*task, park)
		return err
	})
	if err == nil {
		*task = parked
		return nil
	}
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%s: %w", park.Reason, store.ErrConflict)
	}
	return store.PausePersistenceError{ExecutionGeneration: task.ExecutionGeneration,
		Diagnostic: park.Reason + ". Persist external wait park: " + store.FinalizationDiagnostic(err)}
}

// failureScope names the responsible configuration for a needs-human repair:
// a repo with its own credential configuration repairs that repo's
// credentials; everything else repairs the shared node configuration. The
// resolution is a local config read; a failed read parks without repo
// distinctness instead of blocking the wait.
func (e *Engine) failureScope(ctx context.Context, repo string) hitl.FailureScope {
	scope := hitl.FailureScope{Repo: repo}
	if e.ResolveRepo == nil {
		return scope
	}
	resolved, err := e.ResolveRepo(ctx, repo)
	if err != nil {
		return scope
	}
	scope.DistinctCredentials = resolved.GHConfigDir != ""
	return scope
}

// clearWaitEpisode ends the task's wait episode on proven progress: only a
// completed phase calls it, and the store primitive is a guarded no-op unless
// the row is unparked and still carries an episode. A failed clear is
// bookkeeping noise, never a run failure.
func (e *Engine) clearWaitEpisode(ctx context.Context, task *store.Task) {
	if task.WaitEpisode == nil {
		return
	}
	cleared, err := e.Store.ClearWaitEpisode(ctx, *task)
	if err != nil {
		if !errors.Is(err, store.ErrConflict) && ctx.Err() == nil {
			log.Printf("task %s: clear wait episode: %s", task.ID, github.SummarizeDiagnostic(err.Error()))
		}
		return
	}
	*task = cleared
}

// enqueueAudit bounds the local outbox work after a committed state change.
// Shutdown can interrupt the producer without discarding its committed milestone.
func (e *Engine) enqueueAudit(ctx context.Context, milestone string, enqueue func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	if err := enqueue(ctx); err != nil {
		cause := audit.ReconcileCause(err)
		slog.Warn("audit enqueue failed", "milestone", milestone, "cause", cause.String(), "withheld", cause.Reason())
	}
}

// settleAuditTx reports an in-transaction milestone enqueue after the
// caller's state transaction committed. An isolated local enqueue failure
// keeps the committed milestone and logs one bounded single-line warning;
// a successful enqueue wakes the publisher so the committed outbox row
// drains immediately. Merge keeps its typed CLI-style redaction; any other
// caller's local SQL errors can quote stored rows, so they render only a
// safe SQLite error code or a static cause. The publisher's durable claim
// still gives every marker at most one POST attempt, and the poll timer
// covers rows written without a Publisher attached.
func (e *Engine) settleAuditTx(milestone, taskID string, auditErr error) {
	if auditErr == nil {
		e.Publisher.Wake()
		return
	}
	var cause string
	if milestone == "merge" {
		cause = github.SummarizeDiagnostic(auditErr.Error())
	} else {
		var sqliteErr *sqlite.Error
		if errors.As(auditErr, &sqliteErr) {
			cause = fmt.Sprintf("sqlite code %d", sqliteErr.Code())
		} else {
			cause = "local review milestone enqueue rejected"
		}
	}
	slog.Warn("audit enqueue failed", "milestone", milestone, "task", taskID, "cause", cause)
}

func (e *Engine) setAttention(ctx context.Context, task *store.Task, state, kind, text string,
	update func(*store.Task)) error {
	return e.commitTaskTx(ctx, task, state, kind, text, nil, update, nil, nil)
}

// setAttentionWithCause commits the state transition, the attention and —
// for a fresh pause with a typed cause — its durable evidence in ONE
// transaction: the stateless outbound privacy policy renders the bounded
// Safe cause into the reserved versioned immutable ref
// (store.AttentionCauseRef) tied to the attention revision. The single
// durable reader (audit.PauseEvidence) then serves the Publisher and both
// HITL modes across restarts and mode changes; the stored prompt text
// itself is never trusted as prose.
func (e *Engine) setAttentionWithCause(ctx context.Context, task *store.Task, state, kind, text string,
	cause error, update func(*store.Task)) error {
	return e.commitTaskTx(ctx, task, state, kind, text, cause, update, nil, nil)
}

// commitTaskTx is the extracted setAttentionWithCause transaction: one
// compare-and-set transaction for the task row, an optional attention
// (empty kind skips it, keeping only the state guard) and an optional
// review outbox step whose isolated failure keeps the committed task
// progress and settles through the shared merge postcommit warning/wake.
// An optional adjust callback (first provided one wins) runs after the
// state assignment and update hook, before the task Save: it may mutate
// the task (e.g. hold a verdict) and returns held=true to commit only
// the task save, omitting the proposed attention and the audit milestone;
// a callback error aborts (rolls back) the transaction.
func (e *Engine) commitTaskTx(ctx context.Context, task *store.Task, state, kind, text string,
	cause error, update func(*store.Task), milestone auditTxStep, approval *mergeApproval,
	adjust ...func(*store.Tx, *store.Task) (bool, error)) error {
	var changed store.Task
	var auditErr error
	held := false
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != task.State || (kind != "" && (current.PendingEffect != task.PendingEffect ||
			(task.PendingEffect != "" && current.ReconcileAction != task.ReconcileAction))) {
			return store.ErrConflict
		}
		if kind == store.AttentionReconcile && current.ExecutionGeneration != task.ExecutionGeneration {
			return store.ErrConflict
		}
		// A same-state merging task whose operation identity changed (re-based
		// or re-admitted elsewhere) belongs to another admission: this stale
		// instance must not create a reconcile attention over it.
		if kind != "" && current.State == store.Merging && !sameMergeOperation(&current, task) {
			return store.ErrConflict
		}
		if approval != nil && (current.ReviewedSHA != task.ReviewedSHA || current.ApprovedSHA != task.ApprovedSHA ||
			current.ReviewedBaseSHA != task.ReviewedBaseSHA) {
			return store.ErrConflict
		}
		var invalidBranch invalidIssueBaseBranch
		var correctBaseBranch bool
		if kind == store.AttentionReconcile && errors.As(cause, &invalidBranch) &&
			current.State == store.Running && task.CanCorrectBaseBranch() {
			if current.Revision != task.Revision {
				return store.ErrConflict
			}
			correctBaseBranch, err = tx.CanCorrectBaseBranch(current)
			if err != nil {
				return err
			}
		}
		current.State = state
		if update != nil {
			update(&current)
		}
		if len(adjust) > 0 {
			h, err := adjust[0](tx, &current)
			if err != nil {
				return err
			}
			held = h
		}
		if correctBaseBranch {
			text += " " + baseBranchCorrectionPrompt
			current.ReconcileReason = text
			var fresh audit.FreshCause
			if errors.As(cause, &fresh) {
				cause = audit.FreshCause{Detail: fresh.Detail + ". " + baseBranchCorrectionPrompt}
			}
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if held {
			changed = current
			return nil
		}
		var verification reviewVerificationPause
		switch {
		case kind == "":
		case kind == store.NeedsInput && errors.As(cause, &verification):
			if err := tx.NewReviewVerificationAttention(current, text, verification.detail); err != nil {
				return err
			}
		case kind == store.AttentionReconcile:
			refs := map[string]string{}
			if correctBaseBranch {
				refs[store.AttentionBaseBranchCorrectionRef] = "1"
			}
			if cause != nil {
				refs[store.AttentionCauseRef] = audit.BindPauseCause(current, cause)
			}
			if err := tx.NewReconcileAttention(current, text, refs); err != nil {
				return err
			}
		case kind == store.AttentionReadyToMerge && approval != nil && approval.branch != "":
			if err := tx.NewProtectedBranchAttention(current, text, approval.branch); err != nil {
				return err
			}
		case kind == store.AttentionReadyToMerge && approval != nil && len(approval.paths) != 0:
			if err := tx.NewProtectedPathsAttention(current, text, approval.paths); err != nil {
				return err
			}
		default:
			if err := tx.NewAttention(current, kind, text); err != nil {
				return err
			}
		}
		if milestone != nil {
			auditErr = milestone(ctx, tx, &current)
		}
		changed = current
		return nil
	})
	if err == nil {
		*task = changed
		if milestone != nil && !held {
			e.settleAuditTx("review", changed.ID, auditErr)
		}
	}
	return err
}

// runAgent executes the independent review with durable runlog telemetry.
func (e *Engine) runAgent(ctx context.Context, task *store.Task, record store.Run, req AgentRequest,
	complete func(Result, *store.Run) error) error {
	record.TaskID, record.Backend, record.Model = task.ID, req.Role.Backend, req.Role.Model
	writer, err := runlog.Open(ctx, e.Store, e.LogRoot, *task, record, req.Prompt)
	if err != nil {
		return err
	}
	run := writer.Run
	// Bind the board to this reviewer run.
	req.BoardIdentity = BoardIdentity{TaskID: task.ID, Role: roleReview, RunID: run.ID}

	saveSession := func(id string) error {
		if id == "" {
			return nil
		}
		if req.Resume && id != req.SessionID {
			return errors.New("agent did not resume the recorded session")
		}
		if run.SessionID != id {
			if err := e.Store.SetRunSession(ctx, run.ID, id); err != nil {
				return err
			}
			run.SessionID = id
		}
		return nil
	}
	saveModel := func(id, model string) error {
		if id != "" && req.Resume && id != req.SessionID {
			return errors.New("agent did not resume the recorded session")
		}
		resolved, err := e.Store.ResolveRunModel(ctx, run, model)
		if err != nil {
			return fmt.Errorf("persist agent model: %w", err)
		}
		run.Model = resolved
		return nil
	}
	hooks := Hooks{
		Started: func(pid int, marker string) error {
			return e.Store.SetProcess(ctx, run.ID, pid, marker)
		},
		Trace: func(entry runlog.Entry) error {
			return writer.Trace(ctx, entry)
		},
		Session: saveSession,
		Model:   saveModel,
	}

	result, runErr := e.Agent.Run(ctx, req, hooks)
	if !store.ModelUnresolved(result.Model) && store.ModelUnresolved(run.Model) {
		runErr = errors.Join(runErr, saveModel(result.SessionID, result.Model))
	}
	if runErr != nil && ctx.Err() == nil {
		runErr = fmt.Errorf("%s: %w", run.Role, runErr)
	}
	run.TokensIn, run.TokensOut = result.Usage.In, result.Usage.Out
	if runErr == nil {
		runErr = saveSession(result.SessionID)
	}
	if runErr == nil {
		runErr = complete(result, &run)
	}
	return finishRun(ctx, writer, run, runErr)
}

// finishRun closes run telemetry even when the ambient context is cancelled,
// so no log writer or run row is left dangling across daemon stops.
func finishRun(ctx context.Context, writer *runlog.Writer, run store.Run, runErr error) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	run.Status = "done"
	switch {
	case ctx.Err() != nil:
		run.Status, run.Summary = "interrupted", "Agent process interrupted"
	case runErr != nil:
		run.Status = "failed"
		run.Summary = safeAttentionReport(runErr.Error())
	}
	return errors.Join(ctx.Err(), runErr, writer.Finish(fctx, run))
}

func (e *Engine) latestRun(ctx context.Context, taskID, role string) (*store.Run, error) {
	runs, err := e.Store.Runs(ctx, taskID, false)
	if err != nil {
		return nil, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Role == role && runs[i].Label != "worktree setup" {
			return &runs[i], nil
		}
	}
	return nil, nil
}
