package runner

// Native Git merge queue integration (opt-in via repo.GitMergeQueue).
//
// Scope: the runner keeps the hosted Issue/PR as the review/issue adapter.
// What changes is delivery: instead of the hosted PR merge guard, the queue
// (Engine.MergeQueue, implemented by the parent-owned internal/mergequeue
// store) integrates the exact reviewed HEAD into the live base and runs the
// combined CheckCommand. Result.Candidate is the Git-proven landing SHA and
// is the only merge proof consumed here — never the hosted PR's merged
// state, and no synthetic hosted merge proof is ever formed. Because the
// queue builds the exact reviewed source commit onto the live base, base
// movement no longer invalidates a previously approved change: the strict
// baseline gates are replaced by the pinned workspace base (the merge-base
// frozen at Done) wherever they would otherwise spin the Lead on drift.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/mergequeue"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// mailboxGitQueueRepair carries queue-owned integration failures and moved
// heads to the Lead. It is never a hosted-CI report: the summary names the
// queue's own Git conflict or CheckCommand outcome.
const mailboxGitQueueRepair = "git_merge_queue_repair"

// MergeQueue is the native Git merge queue owned by the parent package.
// Submit is idempotent per (lane, head): the queue store persists the push
// intent and recovers it across daemon restarts, so an interrupted or
// unknown-outcome attempt revisits Submit instead of replaying any remote
// merge in the daemon.
type MergeQueue interface {
	Submit(context.Context, mergequeue.Request) (mergequeue.Result, error)
}

// BeginGitQueuePublish exposes the engine's hot-exit effect barrier to the
// coordinator's merge queue publishing path, so a hot detach waits for an
// admitted Submit exactly like every other staged remote write.
func (e *Engine) BeginGitQueuePublish(ctx context.Context) (context.Context, func(), error) {
	return e.beginEffect(ctx)
}

// CheckQueuedReviewIssue verifies the approved task against the live Issue
// after integration checks, just before the queue records a fresh publish.
// The queue owns the service hot-config read guard around this check and its
// publish journal, so the effective protection rules are resolved from one
// config snapshot that stays effective until the journal commits; this check
// never takes the guard itself. A publishing entry reaches this hook only
// after the queue's readback on the original target proved the journaled
// candidate absent — that is, for the new attempted write — so the current
// protection rules gate it too, while the observed-landed settlement never
// calls the hook. queueReplay stays publishing-specific: a contract change
// under a pending intent fails the retry instead of redirecting.
func (e *Engine) CheckQueuedReviewIssue(ctx context.Context, entry store.MergeQueueEntry) error {
	task, err := e.Store.Task(ctx, entry.TaskID)
	if err != nil {
		return err
	}
	admitted := task.State == store.Merging || (task.State == store.Queued && task.ResumeState == store.Merging)
	if !admitted || task.ReviewedSHA != entry.Head {
		return store.ErrConflict
	}
	repo, err := e.ResolveRepo(ctx, task.Repo)
	if err != nil {
		return err
	}
	if task.EffectiveBaseBranch != "" {
		repo.BaseBranch = task.EffectiveBaseBranch
	}
	publishing := entry.State == store.MergePublishing
	// Re-read each PR after integration, including a retry proven absent.
	// Never poll while holding the lane and hot-settings locks.
	pr, err := e.GitHub.GetPR(ctx, repo, task.PRNumber)
	if err != nil {
		return boundedPhaseCause(fmt.Errorf("merge queue: read GitHub CI for PR #%d: %w", task.PRNumber, err))
	}
	if err := recoveredPRIdentityErr(&task, repo, pr, entry.Head); err != nil {
		return fmt.Errorf("merge queue: verify GitHub CI: %w", err)
	}
	if pr.State != "open" || pr.IsDraft || pr.Conflicting {
		return fmt.Errorf("merge queue: PR #%d is no longer eligible for delivery", task.PRNumber)
	}
	if !pr.ChecksGreen || pr.ChecksPending {
		return mergequeue.ErrHostedChecksNotGreen
	}
	proceed, err := e.validateLandingReview(ctx, &task, repo, &pr, entry.Base, publishing)
	if err != nil {
		return err
	}
	if !proceed {
		return store.ErrConflict
	}
	approval, err := e.queuedProtectionApproval(ctx, &task, repo)
	if err != nil {
		return err
	}
	if approval == nil {
		return nil
	}
	// Route the affected task to the same human approval flow and prompt the
	// standalone path uses, then report the existing lane advancement
	// conflict so the submitter retries without this entry.
	if err := e.readyForApproval(ctx, &task, nil, approval); err != nil {
		return err
	}
	return mergequeue.ErrApprovalRequired
}

// queuedProtectionApproval reevaluates the effective protected-branch and
// protected-path rules for one queued candidate against the live repo
// resolution. Only an exact approval of the current reviewed HEAD satisfies
// the gate — a stale nonempty ApprovedSHA counts as unapproved — and
// MergePolicy manual stays enforced at phase entry: the hot reload contract
// covers the protection lists, not the merge policy, so the final gate
// observes the same policy the phase entry enforced. Otherwise it returns
// the approval evidence the pause must carry.
func (e *Engine) queuedProtectionApproval(ctx context.Context, task *store.Task, repo config.Repo) (*mergeApproval, error) {
	if task.ApprovedSHA != "" && task.ApprovedSHA == task.ReviewedSHA {
		return nil, nil
	}
	if approval := protectedBranchApproval(repo); approval != nil {
		return approval, nil
	}
	if repo.MergePolicy != "auto-if-green" || len(repo.ProtectedPaths) == 0 {
		return nil, nil
	}
	err := e.checkQueueProtectedPaths(ctx, task, repo)
	var approval *mergeApproval
	if errors.As(err, &approval) {
		return approval, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, nil
}

// gitQueueRepairEvent is the redacted mailbox payload for a queue repair or
// a moved reviewed head. It names the exact head, the lane and a bounded,
// redacted summary plus a concrete reproduction or sync instruction — never
// a hosted-CI attribution.
type gitQueueDiagnostic struct {
	Path string `json:"path"`
}

type gitQueueRepairEvent struct {
	Lane       string              `json:"lane"`
	Branch     string              `json:"branch"`
	Ref        string              `json:"ref"`
	Head       string              `json:"head"`
	Reason     string              `json:"reason"`
	Summary    string              `json:"summary"`
	Diagnostic *gitQueueDiagnostic `json:"diagnostic,omitempty"`
}

// queueAwareReviewerPrompt replaces the false green-CI premise for queue
// repos with the honest queue premise, naming the actual pinned merge-base
// frozen at Done. The frozen base and head come from the review gate, not
// the platform PR snapshot (#425); legacy prompts keep their premise.
func queueAwareReviewerPrompt(repo config.Repo, skill string, issue issue.Issue, pr merge.PullRequest,
	runs []reviewRunEvidence, task store.Task, head, frozen string) string {
	// The single verdict output instruction follows the effective Reviewer
	// backend on both queue and legacy paths: Claude reviewers get the
	// native schema. Other reviewers submit through the local command.
	instruction := "Submit the formal decision using the review command for this turn. Your final response can be plain text."
	if repo.Roles.Reviewer.Backend == config.BackendCodex {
		instruction = "Submit the formal decision with submit_review. Your final response can be plain text."
	} else if repo.Roles.Reviewer.Backend == config.BackendClaude {
		instruction = claudeVerdictInstruction
	}
	if repo.GitMergeQueue == nil {
		// #435: a non-queue repo keeps the ordinary CI premise selection, so a
		// pending hosted snapshot still gets the honest pending premise.
		return reviewerPrompt(skill, issue, pr, runs, task, frozen, head, instruction)
	}
	queuePremise := fmt.Sprintf("This repository uses the native Git merge queue: the final integration\n"+
		"(merging the candidate into the latest base and running the check command) has NOT run\n"+
		"yet at review time. The daemon pinned this review at merge-base %s; treat the frozen\n"+
		"base and head SHAs as the review record and do not wait for platform baseline snapshots\n"+
		"or required-check rollups. The daemon checks hosted CI before approval and again before push.\n"+
		"Every other independent review requirement (diff, test\n"+
		"assertions, acceptance evidence) is unchanged.", shortSHA(frozen))
	return reviewerPromptWithChecks(skill, issue, pr, runs, task, frozen, head, queuePremise, instruction)
}

// queueRequest builds the exact landing intent from the frozen review state
// and the repo's queue configuration. Ref identifies the reviewed source;
// Branch is the configured destination.
func queueRequest(repo config.Repo, task *store.Task) mergequeue.Request {
	q := repo.GitMergeQueue
	return mergequeue.Request{
		Managed: true,
		Repo:    repo.Repo,
		Lane:    mergequeue.Lane(repo.Repo, repo.BaseBranch, q.Remote),
		TaskID:  task.ID,
		Remote:  q.Remote,
		Branch:  repo.BaseBranch,
		Ref:     "refs/heads/" + task.Branch,
		// No static RequireApproval: the effective path and branch protection
		// is reevaluated live in CheckQueuedReviewIssue just before publish,
		// so rules may loosen or tighten while the entry waits. Standalone
		// queue users keep setting the flag themselves.
		Head:           task.ReviewedSHA,
		CheckCommand:   q.CheckCommand,
		BatchSize:      q.BatchSize,
		ParallelChecks: q.ParallelChecks,
		FetchTimeout:   q.FetchTimeoutDuration(),
	}
}

// queueMerge is the native merge-delivery entry for queue repos. The manual
// approval policy and the exact reviewed HEAD requirement are preserved
// unchanged; only the landing mechanism differs from the legacy guard.
func (e *Engine) queueMerge(ctx context.Context, task *store.Task, repo config.Repo) error {
	if repo.GitMergeQueue == nil {
		return errors.New("runner: merge requires a configured repo.GitMergeQueue")
	}
	if e.MergeQueue == nil {
		return errors.New("runner: the repo is configured for the Git merge queue but the engine has no MergeQueue")
	}
	req := queueRequest(repo, task)
	// Durable intent first: a queue row that is already publishing or merged
	// settles and reports idempotently through Submit under its recorded
	// admission. Stale config, policy or protection gates must never
	// intercept that settlement — the outcome is reconciled from Git, and a
	// settled row needs no fresh approval to be observed.
	settling, err := e.queuedRowSettling(ctx, req)
	if err != nil {
		return err
	}
	if !settling {
		if task.ReviewedSHA == "" {
			return fmt.Errorf("merge requires an approved review at the exact HEAD")
		}
		if task.ApprovedSHA != "" && task.ApprovedSHA != task.ReviewedSHA {
			return fmt.Errorf("approval does not match the candidate reviewed HEAD")
		}
		if repo.MergePolicy == "manual" && task.ApprovedSHA == "" {
			proceed, err := e.validateReviewBeforeMergeApproval(ctx, task, repo, nil)
			if err != nil || !proceed {
				return err
			}
			return e.readyForApproval(ctx, task, nil, nil)
		}
		if approval := protectedBranchApproval(repo); approval != nil && task.ApprovedSHA == "" {
			return e.readyForApproval(ctx, task, nil, approval)
		}
		if repo.MergePolicy == "auto-if-green" && task.ApprovedSHA == "" && len(repo.ProtectedPaths) > 0 {
			err := e.checkQueueProtectedPaths(ctx, task, repo)
			var approval *mergeApproval
			if errors.As(err, &approval) {
				return e.readyForApproval(ctx, task, nil, approval)
			}
			if err != nil {
				return err
			}
		}
	}
	started := time.Now()
	result, err := e.MergeQueue.Submit(ctx, req)
	if err != nil {
		// ErrNeedsRepair and ErrChangeMoved route with bounded work; every
		// other outcome — including ErrPublishUnknown and transient
		// failures — pauses recoverably through e.fail WITHOUT any daemon
		// merge replay. The resume re-enters Merging and revisits the
		// idempotent Submit, whose persisted intent the queue store owns.
		return e.routeQueueOutcome(ctx, task, repo, req, err)
	}
	// The queue's Git-proven candidate is the landing proof; a missing or
	// malformed one is an unknown outcome, never a silent success.
	if result.Candidate == "" || !merge.ValidCommitOID(result.Candidate) {
		return fmt.Errorf("%w: the queue returned no valid landing candidate for %s",
			mergequeue.ErrPublishUnknown, shortSHA(task.ReviewedSHA))
	}
	// Native Git queue landing observed (#378). Submit may return a durable
	// proven prior result, so this is an honest observation boundary naming
	// the Git-proven candidate — it never claims a hosted CI wait, and the
	// queue keeps its own integration/publish phases.
	logPhaseTiming(task, "queue_landing_observed", started,
		"candidate", result.Candidate)
	return e.finalizeQueueLanding(ctx, task, repo)
}

// queuedRowSettling reports whether this task's durable queue row on the
// request's lane is already publishing or merged: the queue owns that
// settlement, and only the idempotent Submit may reconcile or observe it.
func (e *Engine) queuedRowSettling(ctx context.Context, req mergequeue.Request) (bool, error) {
	entry, err := e.Store.MergeQueueEntry(ctx, req.Lane, req.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return entry.State == store.MergePublishing || entry.State == store.MergeMerged, nil
}

// routeQueueOutcome turns typed queue failures into bounded, actionable
// routes. No route performs a remote merge write, and no route introduces a
// base-drift-specific manual pause: base movement is the queue's concern.
func (e *Engine) routeQueueOutcome(ctx context.Context, task *store.Task, repo config.Repo,
	req mergequeue.Request, cause error) error {
	switch {
	case errors.Is(cause, mergequeue.ErrApprovalRequired):
		// CheckQueuedReviewIssue already routed this exact task to the human
		// approval flow; the remaining queue outcome is a lane advancement
		// conflict, not a daemon failure. Adopt the routed row so the Run
		// loop stops without pausing or re-submitting, and without poisoning
		// neighboring tasks in the lane.
		current, err := e.Store.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		if current.State != store.ReadyToMerge {
			return fmt.Errorf("%w: task %s is %s, not routed to ready_to_merge", cause, task.ID, current.State)
		}
		*task = current
		return nil
	case errors.Is(cause, mergequeue.ErrTargetMissing):
		branch := summarizeExecutionError(req.Branch)
		detail := fmt.Sprintf("Git merge queue target branch %q is missing. Restore the original branch before resuming.", branch)
		if errors.Is(cause, mergequeue.ErrPublishUnknown) {
			detail = fmt.Sprintf("Git merge queue publish outcome is unknown and target branch %q is missing. Restore the original branch so the queue can inspect the recorded candidate.", branch)
		}
		return audit.FreshCause{Detail: detail}
	case errors.Is(cause, mergequeue.ErrAuthorizationRevoked):
		current, err := e.Store.Task(ctx, task.ID)
		if err != nil {
			return err
		}
		*task = current
		return nil
	case errors.Is(cause, mergequeue.ErrNeedsRepair):
		// An owned Git conflict or failed CheckCommand is candidate work.
		return e.routeQueueRepair(ctx, task, repo, req, cause, queueRepairReason)
	case errors.Is(cause, mergequeue.ErrChangeMoved):
		// The reviewed head moved externally: the approval is stale. Clear
		// it and rerun the Lead/review on the moved head.
		return e.routeQueueRepair(ctx, task, repo, req, cause, queueMovedReason)
	default:
		// Unknown outcome: never blind retry, never journal a new intent.
		// The reconcile pause carries the structured, bounded cause and the
		// resume revisits the idempotent Submit.
		return cause
	}
}

const (
	queueRepairReason = "合并队列集成失败：请根据下方原因核对任务分支与目标基线，修复后运行仓库集成验证再交付。"
	queueMovedReason  = "已审查的分支头被外部移动，过期批准已清除。请将任务分支与远程最新状态同步后重走独立审查。"
)

// routeQueueRepair routes a queue-owned failure back to the Lead with an
// explicit git_merge_queue_repair mailbox event. All three review identity
// fields are cleared under the managed CAS, so no stale approval survives.
// The candidate/CI repair budget bounds the automatic repairs; at the limit
// the task pauses for a human with both diagnostics. No route performs a
// remote write and none introduces a base-drift pause.
func (e *Engine) routeQueueRepair(ctx context.Context, task *store.Task, repo config.Repo,
	req mergequeue.Request, cause error, reason string) error {
	limit := repo.MaxCIRepairRounds
	summary := summarizeExecutionError(cause.Error())
	var diagnostic *gitQueueDiagnostic
	if path := runlog.MergeCheckDiagnosticPath(e.LogRoot, task.ID, mergequeue.RepairDiagnosticID(cause)); path != "" {
		diagnostic = &gitQueueDiagnostic{Path: path}
	}
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Merging || current.PendingEffect != task.PendingEffect ||
			current.ReviewedSHA != task.ReviewedSHA || current.Branch != task.Branch ||
			current.ReviewedBaseSHA != task.ReviewedBaseSHA {
			return store.ErrConflict
		}
		automatic := errors.Is(cause, mergequeue.ErrNeedsRepair) && current.CIRepairRounds < limit
		moved := errors.Is(cause, mergequeue.ErrChangeMoved)
		current.ReviewedSHA, current.ApprovedSHA, current.ReviewedBaseSHA = "", "", ""
		current.ReconcileReason, current.ReconcileAction = "", ""
		switch {
		case automatic:
			current.CIRepairRounds++
			current.State, current.ResumeState = store.Queued, store.Running
		case moved:
			// A moved head never consumes the repair budget: the stale
			// approval is external, not candidate rework.
			current.State, current.ResumeState = store.Queued, store.Running
		default:
			current.State, current.ResumeState = store.NeedsInput, store.Running
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		updated = current
		if !automatic && !moved {
			budget := "自动修复额度已用完"
			if limit == 0 {
				budget = "此仓库已禁用自动修复"
			}
			prompt := fmt.Sprintf("合并队列集成失败。HEAD %s。原因：%s。%s。请处理外部阻断或回复修复指示，Lead 将继续开发。",
				shortSHA(req.Head), summary, budget)
			if diagnostic != nil {
				prompt += fmt.Sprintf(" 检查日志：%q。", diagnostic.Path)
			}
			return tx.NewAttention(current, store.NeedsInput, prompt)
		}
		// The event lands only on an existing Lead actor: a missing actor is
		// a recoverable failure, not a reason to fabricate queue-side state.
		lead, err := tx.Actor(task.ID, store.LeadActorID(task.ID))
		if err != nil {
			return err
		}
		payload, err := json.Marshal(gitQueueRepairEvent{
			Lane: req.Lane, Branch: req.Branch, Ref: req.Ref, Head: req.Head,
			Reason: reason, Summary: summary, Diagnostic: diagnostic,
		})
		if err != nil {
			return err
		}
		_, err = tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: lead.ID, Kind: mailboxGitQueueRepair, Payload: payload,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("route merge queue repair to Lead: %w (cause: %v)", err, cause)
	}
	*task = updated
	return nil
}

// finalizeQueueLanding is the queue landing finalization. The proof gate is
// the queue's own Git-proven Candidate — the hosted PR shape is never
// consulted, and no synthetic hosted merge proof is formed. The local
// PR identity is audit metadata only. Source-issue closure runs inside the
// hot-exit effect barrier and reuses the journaled close_issue recovery:
// an open issue with an existing marker never repeats CloseIssue and asks
// the human to confirm the issue state before /resume; a fresh successful
// Submit journals the closure intent before the single CloseIssue and its
// authoritative readback; a closed issue completes without any write. No
// verify_merge marker is written: Submit reopens the queue's durable
// result safely after an inspection error. A partial delivery skips the
// Issue entirely: the human agreed that the landing leaves it open.
func (e *Engine) finalizeQueueLanding(ctx context.Context, task *store.Task, repo config.Repo) error {
	if task.State != store.Merging {
		return fmt.Errorf("%w: queue landing finalization requires the merging phase", store.ErrConflict)
	}
	// Local audit metadata only: never treated as hosted merge evidence.
	pr := merge.PullRequest{Number: task.PRNumber, URL: task.PRURL, HeadSHA: task.ReviewedSHA}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if task.PartialDelivery != nil {
		// A partial delivery leaves the source Issue open by the human's
		// decision: no Issue read, no closure journal, no write.
		return e.commitMergedTask(ctx, task, pr)
	}
	state, err := e.sourceIssueState(ctx, task, repo)
	if err != nil {
		return fmt.Errorf("inspect source issue after queue landing: %w", err)
	}
	if state == "closed" {
		// Already closed (e.g. confirmed manually after a paused closure):
		// complete without any Issue write.
		return e.commitMergedTask(ctx, task, pr)
	}
	if strings.HasPrefix(task.PendingEffect, "close_issue:") {
		// A journaled closure attempt already ran and the issue is still
		// open: no repeat CloseIssue. The human confirms the issue state
		// before /resume; the queue's durable landing result is unaffected.
		return fmt.Errorf("source issue #%d is still open after the journaled closure attempt; confirm the issue state on GitHub before /resume — the queue landing stays durable and Submit re-verifies safely",
			task.IssueNumber)
	}
	// Fresh successful landing: journal the closure intent before the one
	// CloseIssue, then confirm with the authoritative readback.
	if err := e.recordIssueClosure(ctx, task); err != nil {
		return fmt.Errorf("record source issue closure intent: %w", err)
	}
	if err := e.GitHub.CloseIssue(ctx, repo, task.IssueNumber); err != nil {
		return fmt.Errorf("close source issue after queue landing: %w", err)
	}
	state, err = e.sourceIssueState(ctx, task, repo)
	if err != nil {
		return fmt.Errorf("read back source issue after closure: %w", err)
	}
	if state != "closed" {
		return fmt.Errorf("read back source issue after closure: GitHub did not confirm it closed")
	}
	return e.commitMergedTask(ctx, task, pr)
}
