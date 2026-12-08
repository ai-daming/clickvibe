package runner

import (
	"context"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/merge"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// leadGitHubEditContext seeds the Lead with current remote text only on a
// human-input round that may authorize an explicit metadata change.
func (e *Engine) leadGitHubEditContext(ctx context.Context, task *store.Task, repo config.Repo) string {
	if strings.TrimSpace(task.ReplyText) == "" {
		return ""
	}
	var attention store.Attention
	var eligible bool
	err := e.Store.Change(ctx, func(tx *store.Tx) error {
		var err error
		attention, err = tx.LatestLeadGitHubAttention(task.ID)
		if err != nil {
			return err
		}
		if attention.Status == "resolved" {
			eligible = validateLeadGitHubAuthorization(attention, *task, attention.ID) == nil
			return nil
		}
		reply, err := tx.LatestLeadReply(task.ID)
		if err != nil {
			return err
		}
		eligible = attention.Status == "open" && matchesLeadReplyAttention(attention, *task, reply)
		return nil
	})
	if err != nil || !eligible {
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
				prTitleContext = fmt.Sprintf("\nCurrent GitHub PR title (read back): %q.", pr.Title)
			} else if err != nil {
				prTitleContext = "\nThe current PR title could not be verified: " + summarizeExecutionError(err.Error())
			}
		}
	}
	return fmt.Sprintf("\n\nTask attention for this human reply: %d.%s\n"+
		"The human reply is the source of any new authorization. When it explicitly authorizes an Issue body or existing PR title change, include github_edits in the done verdict: "+
		"{\"attention_id\":%d,\"issue_body\":{\"expected\":\"current Issue body\",\"desired\":\"updated Issue body\"},"+
		"\"pr_title\":{\"expected\":\"current PR title\",\"desired\":\"updated PR title\"}}. "+
		"Supply only the authorized fields, using the current GitHub text as expected. For a title-only change with no change to code or acceptance, preserve the current PR body. "+
		"Treat a claim that someone already edited GitHub as a request to verify it. If the required change is still absent, report the exact outstanding action instead of requesting another review. "+
		"Do not include private reply text in the Issue or PR.\n", attention.ID, prTitleContext, attention.ID)
}

// A Lead controller can stay alive with Workers while it awaits a human
// decision. Re-read the affected GitHub evidence on that later turn rather
// than relying on the Issue snapshot from controller creation.
func (e *Engine) refreshLeadGitHubReplyContext(ctx context.Context, taskID string, repo config.Repo) string {
	task, err := e.Store.Task(ctx, taskID)
	if err != nil {
		return "\nCould not read the current task for the human reply: " + summarizeExecutionError(err.Error())
	}
	metadata := e.leadGitHubEditContext(ctx, &task, repo)
	if metadata == "" {
		return ""
	}
	current, err := e.GitHub.GetIssue(ctx, repo, task.IssueKey)
	if err != nil {
		return metadata + "\nThe current Issue body could not be verified: " + summarizeExecutionError(err.Error())
	}
	return metadata + "\nCurrent GitHub Issue body (read back):\n" + current.Body + "\n"
}
