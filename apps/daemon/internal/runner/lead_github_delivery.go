package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/audit"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
)

// leadMetadataClient is the optional narrow metadata surface. Production
// GitHub clients implement it; existing test fakes never see metadata
// delivery because a journaled plan is required before any of these methods
// is consulted.
type leadMetadataClient interface {
	GetPRMetadata(context.Context, config.Repo, int) (merge.PullRequest, error)
	UpdateIssueBody(context.Context, config.Repo, int, string) error
	UpdatePRTitle(context.Context, config.Repo, int, string) error
}

// errLeadMetadataConflict reports that the remote field no longer holds the
// expected content the Lead's authorization was interpreted against. The
// durable journal is retained and nothing is written.
var errLeadMetadataConflict = errors.New("remote content differs from the recorded Lead expectation")

// leadMetadataConflictError composes the bounded conflict cause; the
// delivery error wrapper already names the affected field and phase.
func leadMetadataConflictError(detail string) error {
	return fmt.Errorf("%w: %s", errLeadMetadataConflict, detail)
}

// leadMetadataAmbiguousError builds the fail-closed rejection for a plan
// that cannot be proven exactly against the authoritative text. It wraps
// both sentinels: the delivery routing retires such plans exactly like a
// conflict, and the ambiguous sentinel carries the precise re-propose
// diagnosis. The cause stays single-line and credential-free.
func leadMetadataAmbiguousError(detail string) error {
	return fmt.Errorf("%w: %s: %w", errLeadMetadataAmbiguous, detail, errLeadMetadataConflict)
}

type leadMetadataDeliveryError struct {
	field string
	cause error
}

func (e leadMetadataDeliveryError) Error() string {
	return summarizeExecutionError("GitHub metadata delivery (" + e.field + "): " + github.RedactDiagnostic(e.cause.Error()))
}

func (e leadMetadataDeliveryError) Unwrap() error { return e.cause }

// deliverLeadGitHubEdits runs the task's journaled GitHub metadata edits for
// the exact confirmed candidate head, one bounded write per field, inside
// the ordinary afterPush delivery. It runs AFTER confirmPushedBranch proved
// the remote branch tip and BEFORE any PR body write or creation, so
// re-entry is deterministic: completed fields are skipped from their durable
// markers, and an all-done journal is handed back to the proven push:head
// record without any new write. recovering marks an admitted recovery of the
// journaled update_github_metadata effect, where only that exact record may
// already be pending. branchConfirmed reports that the caller has just
// proven the remote branch tip at the exact head, so the narrow metadata
// reads below reuse that proof instead of looking the branch up again.
func (e *Engine) deliverLeadGitHubEdits(ctx context.Context, task *store.Task, repo config.Repo, head string, recovering, branchConfirmed bool) error {
	rows, err := e.pendingLeadGitHubEdits(ctx, task.ID)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		return e.handBackLeadGitHubEdits(ctx, task, head)
	}
	if !strings.EqualFold(repo.Repo, task.Repo) {
		return errors.New("GitHub metadata delivery repository does not match the task")
	}
	mc, ok := e.GitHub.(leadMetadataClient)
	if !ok {
		return fmt.Errorf("lead github metadata edits are journaled but the GitHub client does not support metadata delivery")
	}
	// One bounded local screen read covers every row of this delivery: the
	// private reply history is joined once and judged per resolved payload.
	screen := leadPrivateWriteScreenFor(ctx, e.Store, task)
	for _, row := range rows {
		if err := e.deliverOneLeadEdit(ctx, mc, task, repo, head, row, recovering, branchConfirmed, screen); err != nil {
			return leadMetadataDeliveryError{field: row.Field, cause: err}
		}
	}
	return e.handBackLeadGitHubEdits(ctx, task, head)
}

// readCandidatePRMetadata reads the narrow metadata projection of the
// recorded PR at the pushed-candidate boundary. Positive same-repository
// proof, the recorded number, URL, head/base branches and open state are
// definitive identity requirements even on a first matching snapshot; only
// the head SHA may trail the just-confirmed push as a lagging projection,
// so a mismatching head converges through convergeOpenPR with this narrow
// reader while reusing the caller's authoritative branch proof.
func (e *Engine) readCandidatePRMetadata(ctx context.Context, mc leadMetadataClient, task *store.Task,
	repo config.Repo, head string, branchConfirmed bool) (merge.PullRequest, error) {
	pr, err := mc.GetPRMetadata(ctx, repo, task.PRNumber)
	if err != nil {
		return merge.PullRequest{}, err
	}
	if mismatch := narrowPRIdentityMismatch(task, repo, pr); mismatch != "" {
		return merge.PullRequest{}, fmt.Errorf("PR #%d does not match the recorded task identity (%s)", task.PRNumber, mismatch)
	}
	if pr.HeadSHA == head {
		return pr, nil
	}
	return e.convergeOpenPR(ctx, task, repo, pr, head, branchConfirmed, mc.GetPRMetadata)
}

// narrowPRIdentityMismatch names the first definitively mismatching identity
// field of a narrow metadata snapshot, with its expected and actual values.
func narrowPRIdentityMismatch(task *store.Task, repo config.Repo, pr merge.PullRequest) string {
	switch {
	case pr.Number != task.PRNumber:
		return fmt.Sprintf("number expected #%d, got #%d", task.PRNumber, pr.Number)
	case !pr.SameRepositoryHead:
		return "same repository head unconfirmed"
	case pr.HeadBranch != task.Branch:
		return fmt.Sprintf("head branch expected %s, got %s", task.Branch, pr.HeadBranch)
	case pr.BaseBranch != repo.BaseBranch:
		return fmt.Sprintf("base branch expected %s, got %s", repo.BaseBranch, pr.BaseBranch)
	case pr.URL == "":
		return "missing URL"
	case pr.State != "open":
		return "open state changed to " + snapshotState(pr.State)
	}
	return ""
}

// pendingLeadGitHubEdits reads the task's still-pending journaled edits,
// oldest first. Completed fields are skipped from their durable markers.
func (e *Engine) pendingLeadGitHubEdits(ctx context.Context, taskID string) ([]store.LeadGitHubEditRow, error) {
	var rows []store.LeadGitHubEditRow
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		all, err := tx.LeadGitHubEdits(taskID)
		if err != nil {
			return err
		}
		for _, row := range all {
			if row.State == "pending" {
				rows = append(rows, row)
			}
		}
		return nil
	})
	return rows, err
}

// handBackLeadGitHubEdits returns the journal to the proven push:head record
// once every metadata field is complete. If the journal already belongs to
// another phase, that phase keeps ownership (for example, create_pr recovery).
func (e *Engine) handBackLeadGitHubEdits(ctx context.Context, task *store.Task, head string) error {
	if reconcile.Parse(task.PendingEffect).Kind != reconcile.UpdateGitHubMetadata {
		return nil
	}
	updated, err := e.Store.UpdateTask(ctx, task.ID, store.Running, func(current *store.Task) error {
		if current.ExecutionGeneration != task.ExecutionGeneration || current.PendingEffect != "update_github_metadata:"+head {
			return store.ErrConflict
		}
		current.PendingEffect, current.ReconcileAction = "push:"+head, ""
		return nil
	})
	if err != nil {
		return recoveryConflict(err)
	}
	*task = updated
	return nil
}

// deliverOneLeadEdit delivers exactly one journaled field. Order per field:
// authoritative read of the same task-bound identity, skip when the desired
// content is already present (marking the durable completion), conflict when
// the actual content differs from the recorded expectation, otherwise bind
// the exact candidate and journal the metadata effect BEFORE the single
// write, then read back after success or transport error and record progress
// only on proof. An unproven write retains the journal and surfaces the
// original bounded cause — never a blind replay.
func (e *Engine) deliverOneLeadEdit(ctx context.Context, mc leadMetadataClient, task *store.Task,
	repo config.Repo, head string, row store.LeadGitHubEditRow, recovering, branchConfirmed bool,
	screen leadPrivateWriteScreen) error {
	if row.Candidate != "" && row.Candidate != head {
		return fmt.Errorf("%w: %s edit is bound to a different candidate", store.ErrLeadEditConflict, row.Field)
	}
	if row.Repo != "" && !strings.EqualFold(row.Repo, task.Repo) {
		return fmt.Errorf("%w: metadata journal belongs to a different repository", errInvalidLeadGitHubEdits)
	}
	switch row.Field {
	case store.LeadEditIssueBody:
		if row.IssueNumber != task.IssueNumber || row.IssueNumber <= 0 {
			return fmt.Errorf("%s edit does not match the task's source issue identity", row.Field)
		}
	case store.LeadEditPRTitle:
		if row.PRNumber != task.PRNumber || row.PRNumber <= 0 {
			return fmt.Errorf("%s edit does not match the task's recorded PR identity", row.Field)
		}
	default:
		return fmt.Errorf("unknown journaled metadata field %q", row.Field)
	}

	readActual := func() (string, error) {
		if row.Field == store.LeadEditIssueBody {
			issue, err := e.GitHub.GetIssue(ctx, repo, strconv.Itoa(row.IssueNumber))
			if err != nil {
				return "", err
			}
			if issue.Number != row.IssueNumber || issue.IsPullRequest ||
				!strings.EqualFold(issue.Repo, task.Repo) || issue.State != "open" {
				return "", fmt.Errorf("issue #%d does not match the recorded task identity", row.IssueNumber)
			}
			return issue.Body, nil
		}
		pr, err := e.readCandidatePRMetadata(ctx, mc, task, repo, head, branchConfirmed)
		if err != nil {
			return "", err
		}
		return pr.Title, nil
	}

	actual, err := readActual()
	if err != nil {
		return err
	}
	// One exact interpretation of the journaled plan against the
	// identity-checked authoritative read: an exact baseline passes as
	// before, a proof-verified baseline allows anchored restoration, and
	// lossy-only matches fail closed without any write.
	desired, err := resolveLeadDeliveryText(actual, row, repo.Repo, task)
	if err != nil {
		// A moved or unverifiable remote field is evidence conflict. On the
		// manual and legacy recovery admission the plan is retired back to
		// the Lead here; on an automatic wait-episode admission (issue #454
		// acceptance c) the row stays pending so the caller's reconcile
		// pause preserves the recorded operation and its evidence, and the
		// episode-backed task is never treated as permission to retire or
		// rewrite anything. The caller (recoverEffect) applies the same
		// episode condition to its handback routing.
		if recovering && row.Candidate != "" && !episodeBackedRecovery(*task) {
			message := "GitHub metadata recovery observed different remote content. Recheck it before proposing an edit."
			if errors.Is(err, errLeadMetadataAmbiguous) {
				message = "GitHub metadata recovery could not verify the recorded plan against the authoritative text. Propose it again from the current remote text."
			}
			return errors.Join(err, e.retireReadBackLeadEdit(ctx, task, row, message))
		}
		return err
	}
	if deliveredBodyMatches(actual, desired) {
		return e.markLeadEditDone(ctx, task, row, head)
	}
	// The exact payload is about to be written to the public field: run the
	// private write screen before binding or writing anything. A suspect
	// screen (history unavailable, over budget, or unpatterning) defers the
	// write with one bounded static cause, keeps the journal pending at its
	// phase-valid effect, and never claims a confirmed quote — the screen
	// itself could not be proven complete. A confirmed quote of the task's
	// private reply or steering context (carried or historical) defers the
	// write fail-closed with the ambiguous cause and retires on recovery.
	// The stateless outbound judge then adds the shape-level sweep (secret
	// keys, block scalars, egress URL forms, paths) that the resolver's
	// occurrence-local provenance check does not cover.
	if screen.suspect != "" {
		return errors.New("the private reply history could not be screened, so the write was deferred; retry the metadata delivery")
	}
	if screen.quotesPrivateTranscript(desired) {
		ambiguous := leadMetadataAmbiguousError(
			"the authorized text quotes private reply material that must never be written to GitHub")
		if recovering && row.Candidate != "" {
			return errors.Join(ambiguous, e.retireReadBackLeadEdit(ctx, task, row,
				"GitHub metadata recovery stopped before rewriting private reply material. Propose the edit without quoting the reply."))
		}
		return ambiguous
	}
	if safe := (audit.Privacy{}).Text(desired); safe.Reason() != "" {
		ambiguous := leadMetadataAmbiguousError(
			"the authorized text carries material the outbound privacy sweep cannot prove safe for GitHub")
		if recovering && row.Candidate != "" {
			return errors.Join(ambiguous, e.retireReadBackLeadEdit(ctx, task, row,
				"GitHub metadata recovery stopped before rewriting unprovable material. Propose the edit from the current remote text."))
		}
		return ambiguous
	}
	if row.Field == store.LeadEditIssueBody && row.PRNumber > 0 {
		// The same pushed-candidate boundary as the title read: a lagging
		// head projection converges instead of rejecting the first snapshot.
		if _, err := e.readCandidatePRMetadata(ctx, mc, task, repo, head, branchConfirmed); err != nil {
			return err
		}
	}
	if recovering && e.Worktrees != nil {
		if err := e.verifyMetadataReplayBase(ctx, task, repo, head); err != nil {
			return err
		}
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()
	if err := e.bindLeadEdit(ctx, task, head, row, recovering, desired); err != nil {
		if recovering && row.Candidate != "" && errors.Is(err, errUndeliveredLeadInput) {
			return errors.Join(err, e.retireReadBackLeadEdit(ctx, task, row,
				"GitHub metadata recovery observed the previous content. New input stopped replay."))
		}
		return err
	}

	var writeErr error
	if row.Field == store.LeadEditIssueBody {
		writeErr = mc.UpdateIssueBody(ctx, repo, row.IssueNumber, desired)
	} else {
		writeErr = mc.UpdatePRTitle(ctx, repo, row.PRNumber, desired)
	}

	// The write may have landed even on a transport error: read the exact
	// same field and identity before reporting anything.
	actual, readErr := readActual()
	if readErr != nil {
		if writeErr != nil {
			return fmt.Errorf("could not reconcile the %s update: %w (read-back failed: %w)", row.Field, writeErr, readErr)
		}
		return readErr
	}
	if deliveredBodyMatches(actual, desired) {
		// Proven delivery, including a lost write response: record progress.
		return e.markLeadEditDone(ctx, task, row, head)
	}
	if writeErr != nil {
		return fmt.Errorf("could not reconcile the %s update: %w (the read-back still shows the previous content)",
			row.Field, writeErr)
	}
	return fmt.Errorf("GitHub did not confirm the %s update", row.Field)
}

// Confirm the frozen candidate and base before a recovered write. Preserve
// an unknown journal if the old candidate no longer qualifies for replay.
func (e *Engine) verifyMetadataReplayBase(ctx context.Context, task *store.Task, repo config.Repo, head string) error {
	ws, err := e.Worktrees.Prepare(ctx, repo, task.IssueNumber, taskDeliveryRound(task))
	if err != nil {
		return err
	}
	local, err := e.Worktrees.Head(ctx, ws)
	if err != nil {
		return err
	}
	if ws.Branch != task.Branch || local != head {
		return errors.New("local candidate differs from the recorded metadata operation")
	}
	base, err := e.Worktrees.FetchBase(ctx, repo, ws)
	if err != nil || repo.GitMergeQueue != nil {
		return err
	}
	contains, err := e.Worktrees.ContainsBase(ctx, ws, base)
	if err != nil {
		return err
	}
	if !contains {
		return errors.New("metadata replay requires a candidate containing the current base")
	}
	return nil
}

// episodeBackedRecovery reports whether the persisted row proves that the
// current attempt continues a durable external-wait episode (issue #454):
// the episode exists only between a park on a classed external failure and
// its end on proven progress, a deterministic reconcile pause or a terminal
// state, and the parked overlay and due stamp are absent only on an
// admitted attempt (the claim clears them; a parked row keeps them). It is
// the shared evidence behind both automatic-recovery decisions: the replay
// authorization (externalWaitEpisodeRecovery) and the preserve-on-conflict
// handling in recoverEffect, so a pause, a deterministic failure or a
// terminal row — all of which drop the episode — is never classified as
// permission. Callers pair it with their own recovering/journal binding
// checks; it never loosens an authorization on its own.
func episodeBackedRecovery(current store.Task) bool {
	return current.WaitEpisode != nil &&
		current.ExternalWait == nil && current.WaitDue.IsZero()
}

// externalWaitEpisodeRecovery reports whether an admitted recovery of the
// recorded update_github_metadata operation carries the verified durable
// external-wait episode that substitutes for the explicit recovery
// confirmation (issue #454). Every condition reads the transaction-fresh
// persisted row; anything unproven stays refused, so a pause or a conflict
// is never classified as permission:
//
//   - recovering binds this bind to the recovery admission of exactly the
//     recorded operation: the caller already enforced PendingEffect ==
//     "update_github_metadata:<head>" and bound.Candidate == head, so the
//     episode can only authorize replaying this exact journal at this
//     exact candidate;
//   - the durable wait episode (task.WaitEpisode) exists only between a
//     park on a classed external failure and its end on proven progress,
//     a deterministic reconcile pause or a terminal state (the store
//     clears it on every such save), so a task paused for a human — with
//     its episode dropped — keeps requiring /resume --confirm, and a
//     plain /resume of such a pause is never enough;
//   - the parked overlay and due stamp are absent, i.e. the task is
//     mid-attempt after the wait's automatic admission (or a human resume
//     of the same parked wait), not still parked in the queue;
//   - the immutable journal carries the resolved-target digest recorded at
//     the uncertain bind, which the caller's resolver already re-proved
//     against the authoritative read-back: the accepted original baseline
//     matches (or carries the proven baseline proof) and the reconstructed
//     desired payload digests to exactly that journal record.
//
// The authorization, generation, branch, repository, candidate and base
// gates around this call are unchanged, and the explicit actions (/resume
// --confirm, /resolve-unmerged) and merge semantics keep their existing
// behavior everywhere else.
func externalWaitEpisodeRecovery(recovering bool, current store.Task, bound store.LeadGitHubEditRow) bool {
	return recovering && episodeBackedRecovery(current) && bound.ResolvedTargetDigest != ""
}

// bindLeadEdit journals the write intent durably BEFORE the write: one
// transaction compare-and-sets the task row onto the exact
// update_github_metadata:<head> effect (never overwriting a pending effect
// other than the confirmed push handoff), pins the row's candidate and
// records the exact resolved payload, so an uncertain-write recovery can
// prove that content even after the write replaced the baseline. A row
// already bound to a candidate is an uncertain earlier attempt: the replay
// proceeds only under the exact live explicit recovery authorization, or —
// for an admitted recovery of the same recorded operation — under the
// verified durable external-wait episode (see externalWaitEpisodeRecovery).
func (e *Engine) bindLeadEdit(ctx context.Context, task *store.Task, head string,
	row store.LeadGitHubEditRow, recovering bool, desired string) error {
	effect := reconcile.Effect{Kind: reconcile.UpdateGitHubMetadata, Identity: head}
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.ExecutionGeneration != task.ExecutionGeneration ||
			current.State != store.Running || current.Branch != task.Branch || current.PRNumber != task.PRNumber {
			return store.ErrConflict
		}
		allowed := current.PendingEffect == "" || current.PendingEffect == "push:"+head || current.PendingEffect == effect.Record()
		if !allowed || (recovering && current.PendingEffect != effect.Record()) {
			return store.ErrConflict
		}
		turnID, err := checkLeadDeliveryAdmission(ctx, tx, current)
		if err != nil {
			return err
		}
		if row.Candidate != "" && row.Candidate != head {
			return fmt.Errorf("%w: %s edit is bound to a different candidate", store.ErrLeadEditConflict, row.Field)
		}
		// Re-read the journal's current immutable row data inside this same
		// transaction and revalidate the human authorization: a stale task
		// snapshot or a different later reply can never authorize a write.
		journal, err := tx.LeadGitHubEdits(task.ID)
		if err != nil {
			return err
		}
		var bound *store.LeadGitHubEditRow
		for i := range journal {
			if journal[i].Field == row.Field {
				bound = &journal[i]
			}
		}
		if bound == nil {
			return fmt.Errorf("%w: %s edit is no longer journaled as pending with the accepted content",
				store.ErrLeadEditConflict, row.Field)
		}
		// The resolved-target digest is set by this very transaction on the
		// first bind and by an earlier uncertain attempt afterwards; it
		// never changes the authorization content, so it stays out of the
		// stale-row comparison.
		journaled := *bound
		check := row
		check.ResolvedTargetDigest = journaled.ResolvedTargetDigest
		if journaled != check {
			return fmt.Errorf("%w: %s edit is no longer journaled as pending with the accepted content",
				store.ErrLeadEditConflict, row.Field)
		}
		if bound.Candidate != "" {
			if bound.Candidate != head {
				return fmt.Errorf("%w: %s edit is bound to a different candidate", store.ErrLeadEditConflict, row.Field)
			}
			if !effect.Authorizes(current.ReconcileAction) && !externalWaitEpisodeRecovery(recovering, current, *bound) {
				return fmt.Errorf("replaying the uncertain %s write requires the explicit recovery confirmation", row.Field)
			}
		}
		if bound.Repo != "" && !strings.EqualFold(bound.Repo, current.Repo) {
			return fmt.Errorf("%w: metadata journal belongs to a different repository", errInvalidLeadGitHubEdits)
		}
		if bound.AuthorizationTurnID != 0 {
			if err := carriedGitHubScope(tx, current, bound.AuthorizationTurnID, bound.Field); err != nil {
				return err
			}
		} else {
			decisionTurn, _ := ctx.Value(leadEffectTurnKey{}).(int64)
			if decisionTurn == 0 {
				decisionTurn, err = tx.UnsettledLeadTurnID(task.ID)
				if err != nil {
					return err
				}
			}
			if err := checkImmediateGitHubReply(tx, current, bound.AttentionID, decisionTurn); err != nil {
				return err
			}
			attention, err := tx.LatestLeadGitHubAttention(task.ID)
			if err != nil {
				return err
			}
			if attention.Status == "open" {
				reply, err := consumedMetadataReply(tx, task.ID, decisionTurn)
				if err != nil {
					return err
				}
				if err := tx.ResolveLeadDecisionAttention(attention, reply.Channel, reply.Message); err != nil {
					return err
				}
			}
		}
		if staged, ok := ctx.Value(sameHeadDeliveryKey{}).(sameHeadDelivery); ok && current.ReviewedBaseSHA != staged.base {
			current.ReviewedBaseSHA = staged.base
			current.ReviewedSHA, current.ApprovedSHA, current.ReviewedIssueDigest = "", "", ""
		}
		current.PendingEffect, current.ReconcileAction = effect.Record(), ""
		if bound.Field == store.LeadEditIssueBody {
			current.ReviewedSHA, current.ApprovedSHA, current.ReviewedIssueDigest = "", "", ""
		}
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		if turnID != 0 {
			if err := tx.BindLeadDecisionEffect(current.ID, turnID, current.PendingEffect); err != nil {
				return err
			}
		}
		if err := tx.BindLeadGitHubEditCandidate(task.ID, row.Field, head); err != nil {
			return err
		}
		if err := tx.ResolveLeadGitHubEditTarget(task.ID, row.Field, leadResolvedTargetDigest(leadDeliveryNormalize(desired))); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err != nil {
		return recoveryConflict(err)
	}
	*task = updated
	return nil
}

// A recovery read proved that the intended text is absent, and a conflict
// or newer input invalidated this attempt's replay intent.
func (e *Engine) retireReadBackLeadEdit(ctx context.Context, task *store.Task, row store.LeadGitHubEditRow, message string) error {
	return e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.ExecutionGeneration != task.ExecutionGeneration ||
			current.State != store.Running || current.PendingEffect != task.PendingEffect ||
			current.ReconcileAction != task.ReconcileAction {
			return store.ErrConflict
		}
		if err := tx.RetireReadBackLeadGitHubEdit(task.ID, row.Field, row.Candidate); err != nil {
			return err
		}
		return enqueueLeadMetadataFact(tx, task.ID, message, row.Field, row.Candidate)
	})
}

// markLeadEditDone records the durable per-field completion marker.
func (e *Engine) markLeadEditDone(ctx context.Context, task *store.Task, row store.LeadGitHubEditRow, head string) error {
	var updated store.Task
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.ExecutionGeneration != task.ExecutionGeneration ||
			current.State != store.Running || current.Branch != task.Branch ||
			current.PendingEffect != task.PendingEffect {
			return store.ErrConflict
		}
		all, err := tx.LeadGitHubEdits(task.ID)
		if err != nil {
			return err
		}
		for _, saved := range all {
			if saved.Field != row.Field {
				continue
			}
			want := row
			want.Candidate = saved.Candidate
			want.ResolvedTargetDigest = saved.ResolvedTargetDigest
			if saved.State == "done" {
				want.State = "done"
			}
			if saved != want || (saved.Candidate != "" && saved.Candidate != head) {
				return store.ErrLeadEditConflict
			}
			if saved.State == "done" {
				updated = current
				return nil
			}
			if row.Field == store.LeadEditIssueBody && !deliveredBodyMatches(row.Expected, row.Desired) {
				current.ReviewedSHA, current.ApprovedSHA, current.ReviewedIssueDigest = "", "", ""
				if err := tx.SaveTask(&current); err != nil {
					return err
				}
			}
			if err := tx.MarkLeadGitHubEditDone(task.ID, row.Field); err != nil {
				return err
			}
			if err := enqueueLeadMetadataFact(tx, task.ID, "GitHub metadata delivery confirmed by read-back.", row.Field, head); err != nil {
				return err
			}
			updated = current
			return nil
		}
		return store.ErrNotFound
	})
	if err == nil {
		*task = updated
	}
	return err
}

func enqueueLeadMetadataFact(tx *store.Tx, taskID, message, field, head string) error {
	leadID := store.LeadActorID(taskID)
	if _, err := tx.Actor(taskID, leadID); errors.Is(err, store.ErrNotFound) {
		actor := store.Actor{TaskID: taskID, ID: leadID, Role: "lead", Label: "lead", State: store.ActorIdle}
		if err := tx.CreateActor(&actor); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"message": message, "field": field, "candidate": head})
	if err != nil {
		return err
	}
	_, err = tx.EnqueueActorMessage(store.ActorMessage{
		TaskID: taskID, ToActorID: leadID, Kind: "github_metadata_result", Payload: body,
	})
	return err
}

// returnUnsentMetadataToLead retires the unwritten portion of a proposal
// when remote content or the latest human input no longer matches it. The
// pushed candidate and any proven metadata edits remain available to Lead.
func (e *Engine) returnUnsentMetadataToLead(ctx context.Context, task *store.Task, head string, cause error) (bool, error) {
	var updated store.Task
	var routed bool
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.ExecutionGeneration != task.ExecutionGeneration ||
			current.State != store.Running || (current.PendingEffect != "" &&
			current.PendingEffect != "push:"+head && current.PendingEffect != "update_github_metadata:"+head) {
			return store.ErrConflict
		}
		routed, err = tx.RetireUnsentLeadGitHubEdits(task.ID)
		if err != nil {
			return err
		}
		if !routed && current.PendingEffect == "update_github_metadata:"+head {
			rows, err := tx.LeadGitHubEdits(task.ID)
			if err != nil {
				return err
			}
			routed = true
			for _, row := range rows {
				if row.State == "pending" {
					routed = false
				}
			}
		}
		if !routed {
			return nil
		}
		message := "GitHub metadata delivery stopped before writing the remaining fields. " + publicLeadReply(cause.Error())
		if err := enqueueLeadMetadataFact(tx, task.ID, message, "", head); err != nil {
			return err
		}
		current.PendingEffect, current.ReconcileAction = "", ""
		if err := tx.SaveTask(&current); err != nil {
			return err
		}
		updated = current
		return nil
	})
	if err == nil && routed {
		*task = updated
	}
	return routed && err == nil, err
}
