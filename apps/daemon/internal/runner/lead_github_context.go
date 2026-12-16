package runner

import (
	"context"
	"errors"
	"fmt"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// leadGitHubEditContext seeds the Lead with current remote text only on a
// human-input round that may authorize an explicit metadata change.
func (e *Engine) leadGitHubEditContext(ctx context.Context, task *store.Task, repo config.Repo) string {
	var attention store.Attention
	var eligible bool
	var authorizationID int64
	var carried string
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Task(task.ID)
		if err != nil {
			return err
		}
		if current.Revision != task.Revision {
			return store.ErrConflict
		}
		scope, err := tx.LatestGitHubScopeDecision(task.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err == nil {
			for _, field := range []string{store.LeadEditIssueBody, store.LeadEditPRTitle} {
				if carriedGitHubScope(tx, *task, scope.TurnID, field) == nil {
					carried += fmt.Sprintf("\nAccepted GitHub authorization turn %d covers %s.", scope.TurnID, field)
				}
			}
		}
		attention, err = tx.LatestLeadGitHubAttention(task.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		pending, err := tx.HasPendingLeadReply(task.ID)
		if err != nil {
			return err
		}
		if pending {
			reply, err := tx.LatestLeadReply(task.ID)
			if err != nil {
				return err
			}
			if attention.Status == "open" && matchesLeadReplyAttention(attention, current, reply) {
				authorizationID = attention.ID
			}
			eligible = authorizationID != 0 || (attention.Kind != store.AttentionReviewTakeover &&
				reply.Message != "" && (reply.Channel == hitl.ChannelControlAPI || reply.Channel == hitl.ChannelGitHubComment))
		}
		if attention.Status == "resolved" && validateLeadGitHubAuthorization(tx, attention, current, attention.ID) == nil {
			eligible = true
			authorizationID = attention.ID
		}
		return nil
	})
	if err != nil || (!eligible && carried == "") {
		return ""
	}
	var prTitleContext string
	if task.PRNumber > 0 {
		if reader, ok := e.GitHub.(interface {
			GetPRMetadata(context.Context, config.Repo, int) (merge.PullRequest, error)
		}); ok {
			pr, err := reader.GetPRMetadata(ctx, repo, task.PRNumber)
			if err == nil {
				err = verifyPRIdentity(task, repo, pr)
			}
			if err == nil && pr.State == "open" {
				prTitleContext = fmt.Sprintf("\nCurrent GitHub PR title (read back): %q.\n%s",
					pr.Title, leadSnapshotProofContext(task.ID, store.LeadEditPRTitle, repo.Repo, task.PRNumber, pr.Title))
			} else if err != nil {
				prTitleContext = "\nThe current PR title could not be verified: " + summarizeExecutionError(err.Error())
			}
		}
	}
	attentionContext := ""
	if authorizationID > 0 {
		attentionContext = fmt.Sprintf("Task attention for this human reply: %d. ", authorizationID)
	}
	return "\n\n" + attentionContext + prTitleContext + carried +
		"\nOn an answer to a newly delivered human reply that authorizes metadata changes, run cv-worker decide answer and repeat --github-authorization FIELD only for explicitly confirmed fields (issue_body, pr_title). " +
		"Use --clear-github-authorization on an answer interpreting human input that withdraws that authorization. Omit both flags for ordinary dialogue. " +
		"For a later done decision use --github-edits-file FILE containing the github_edits object with the applicable authorization_turn_id. Tasks without a recorded scope can cite attention_id for an immediate change explicitly authorized by this turn's linked Attention reply. " +
		"For each field include an expected and desired string, using the current GitHub text as expected. The PR description is not one of these fields: the daemon writes it from your pr_body, so propose no edit to it here. " +
		"Verify any claim that GitHub content already changed and keep private replies out of GitHub writes.\n"
}

// A Lead controller can stay alive with Workers while it awaits a human
// decision. Re-read the affected GitHub evidence on that later turn rather
// than relying on the Issue snapshot from controller creation.
func (e *Engine) refreshLeadGitHubReplyContext(ctx context.Context, taskID string, repo config.Repo) (string, *workerIssueSnapshot) {
	task, err := e.Store.Task(ctx, taskID)
	if err != nil {
		return "\nCould not read the current task for the human reply: " + summarizeExecutionError(err.Error()), &workerIssueSnapshot{}
	}
	metadata := e.leadGitHubEditContext(ctx, &task, repo)
	if metadata == "" {
		return "", nil
	}
	current, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return metadata + "\nThe current Issue body could not be verified: " + summarizeExecutionError(err.Error()), &workerIssueSnapshot{}
	}
	var snapshot workerIssueSnapshot
	proof := ""
	// Only an identity-valid read is authoritative: its snapshot proof may
	// be published and cited. An invalid read keeps the body display for
	// context but publishes no proof, so no plan can bind this delivery to
	// an unverified snapshot.
	if validateReviewIssue(current, &task, repo) == nil {
		snapshot = workerIssueSnapshot{digest: issueReviewDigest(current.Body), text: workerIssueText(current)}
		proof = leadSnapshotProofContext(taskID, store.LeadEditIssueBody, repo.Repo, task.IssueNumber, current.Body)
	}
	return metadata + "\nCurrent GitHub Issue title (read back): " + current.Title + "\nCurrent GitHub Issue body (read back):\n" + current.Body + "\n" + proof + "\n", &snapshot
}

// leadIssueSnapshotProofContext publishes the opaque baseline proof for the
// initial Lead Issue snapshot next to the same text in the prompt, so a plan
// interpreted against the startup snapshot can cite it too. It runs only on
// an eligible metadata round, never as an extra remote read.
func (e *Engine) leadIssueSnapshotProofContext(task *store.Task, repo config.Repo, body string) string {
	return "\n" + leadSnapshotProofContext(task.ID, store.LeadEditIssueBody, repo.Repo, task.IssueNumber, body) + "\n"
}
