package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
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

// deliverLeadGitHubEdits runs the task's journaled GitHub metadata edits for
// the exact confirmed candidate head, one bounded write per field, inside
// the ordinary afterPush delivery. It runs AFTER confirmPushedBranch proved
// the remote branch tip and BEFORE any PR body write or creation, so
// re-entry is deterministic: completed fields are skipped from their durable
// markers, and an all-done journal is handed back to the proven push:head
// record without any new write. recovering marks an admitted recovery of the
// journaled update_github_metadata effect, where only that exact record may
// already be pending.
func (e *Engine) deliverLeadGitHubEdits(ctx context.Context, task *store.Task, repo config.Repo, head string, recovering bool) error {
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
	for _, row := range rows {
		if err := e.deliverOneLeadEdit(ctx, mc, task, repo, head, row, recovering); err != nil {
			return err
		}
	}
	return e.handBackLeadGitHubEdits(ctx, task, head)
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
		if current.PendingEffect != "update_github_metadata:"+head {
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
	repo config.Repo, head string, row store.LeadGitHubEditRow, recovering bool) error {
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
		pr, err := mc.GetPRMetadata(ctx, repo, row.PRNumber)
		if err != nil {
			return "", err
		}
		if pr.Number != row.PRNumber || !pr.SameRepositoryHead || pr.HeadBranch != task.Branch ||
			pr.BaseBranch != repo.BaseBranch || pr.URL == "" || pr.State != "open" || pr.HeadSHA != head {
			return "", fmt.Errorf("PR #%d does not match the recorded task identity and the pushed candidate", row.PRNumber)
		}
		return pr.Title, nil
	}

	actual, err := readActual()
	if err != nil {
		return err
	}
	if deliveredBodyMatches(actual, row.Desired) {
		return e.markLeadEditDone(ctx, task.ID, row.Field)
	}
	if !deliveredBodyMatches(actual, row.Expected) {
		return fmt.Errorf("%w: %s changed on GitHub since the recorded Lead authorization", errLeadMetadataConflict, row.Field)
	}
	if err := e.bindLeadEdit(ctx, task, head, row, recovering); err != nil {
		return err
	}
	ctx, leave, err := e.beginEffect(ctx)
	if err != nil {
		return err
	}
	defer leave()

	var writeErr error
	if row.Field == store.LeadEditIssueBody {
		writeErr = mc.UpdateIssueBody(ctx, repo, row.IssueNumber, row.Desired)
	} else {
		writeErr = mc.UpdatePRTitle(ctx, repo, row.PRNumber, row.Desired)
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
	if deliveredBodyMatches(actual, row.Desired) {
		// Proven delivery, including a lost write response: record progress.
		return e.markLeadEditDone(ctx, task.ID, row.Field)
	}
	if writeErr != nil {
		return fmt.Errorf("could not reconcile the %s update: %w (the read-back still shows the previous content)",
			row.Field, writeErr)
	}
	return fmt.Errorf("GitHub did not confirm the %s update", row.Field)
}

// bindLeadEdit journals the write intent durably BEFORE the write: one
// transaction compare-and-sets the task row onto the exact
// update_github_metadata:<head> effect (never overwriting a pending effect
// other than the confirmed push handoff) and pins the row's candidate. A
// row already bound to a candidate is an uncertain earlier attempt: the
// replay proceeds only under the exact live explicit recovery authorization.
func (e *Engine) bindLeadEdit(ctx context.Context, task *store.Task, head string,
	row store.LeadGitHubEditRow, recovering bool) error {
	effect := reconcile.Effect{Kind: reconcile.UpdateGitHubMetadata, Identity: head}
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.State != store.Running || current.Branch != task.Branch || current.PRNumber != task.PRNumber {
			return store.ErrConflict
		}
		allowed := current.PendingEffect == "" || current.PendingEffect == "push:"+head || current.PendingEffect == effect.Record()
		if !allowed || (recovering && current.PendingEffect != effect.Record()) {
			return store.ErrConflict
		}
		turnID, err := firstLeadDeliveryEffect(ctx, tx, current)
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
		if bound == nil || *bound != row {
			return fmt.Errorf("%w: %s edit is no longer journaled as pending with the accepted content",
				store.ErrLeadEditConflict, row.Field)
		}
		if bound.Candidate != "" {
			if bound.Candidate != head {
				return fmt.Errorf("%w: %s edit is bound to a different candidate", store.ErrLeadEditConflict, row.Field)
			}
			if !effect.Authorizes(current.ReconcileAction) {
				return fmt.Errorf("replaying the uncertain %s write requires the explicit recovery confirmation", row.Field)
			}
		}
		attention, err := tx.LatestLeadGitHubAttention(task.ID)
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: the human authorization for this edit no longer exists", errInvalidLeadGitHubEdits)
		}
		if err != nil {
			return err
		}
		if err := validateLeadGitHubAuthorization(attention, current, bound.AttentionID); err != nil {
			return err
		}
		current.PendingEffect, current.ReconcileAction = effect.Record(), ""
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
		*task = current
		return nil
	})
	if err != nil {
		return recoveryConflict(err)
	}
	return nil
}

// markLeadEditDone records the durable per-field completion marker.
func (e *Engine) markLeadEditDone(ctx context.Context, taskID, field string) error {
	return e.Store.Change(ctx, func(tx *store.Tx) error {
		return tx.MarkLeadGitHubEditDone(taskID, field)
	})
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
		if current.State != store.Running || (current.PendingEffect != "" &&
			current.PendingEffect != "push:"+head && current.PendingEffect != "update_github_metadata:"+head) {
			return store.ErrConflict
		}
		routed, err = tx.RetireUnsentLeadGitHubEdits(task.ID)
		if err != nil || !routed {
			return err
		}
		body, err := json.Marshal(map[string]string{
			"message": "GitHub metadata delivery stopped before writing a changed field. " +
				summarizeExecutionError(cause.Error()) +
				" Recheck the remote text, preserve external changes, and update the delivery within the confirmed human authorization.",
		})
		if err != nil {
			return err
		}
		if _, err := tx.EnqueueActorMessage(store.ActorMessage{
			TaskID: task.ID, ToActorID: store.LeadActorID(task.ID), Kind: "system_nudge", Payload: body,
		}); err != nil {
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
