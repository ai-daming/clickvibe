package runner

import (
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// githubTextEdit is one field-level Lead metadata edit: the expected remote
// content the Lead's authorization was interpreted against, and the desired
// replacement. Both are private delivery data and never leave the daemon
// except as the exact GitHub write payload.
type githubTextEdit struct {
	Expected string `json:"expected"`
	Desired  string `json:"desired"`
}

// leadGitHubEdits is the narrow GitHub metadata plan a Lead outcome may
// carry. It references the resolved human attention whose reply the Lead
// interpreted; the daemon validates that reference before anything is
// journaled. nil fields mean no edit for that target.
type leadGitHubEdits struct {
	AttentionID int64           `json:"attention_id"`
	IssueBody   *githubTextEdit `json:"issue_body,omitempty"`
	PRTitle     *githubTextEdit `json:"pr_title,omitempty"`
}

// errInvalidLeadGitHubEdits marks a malformed or unauthorized Lead metadata
// request: a bad model payload, a missing or non-human authorization, or an
// edit whose target identity the task does not carry. It is a rejected
// request, never a delivery failure — nothing was journaled or written.
var errInvalidLeadGitHubEdits = errors.New("invalid lead github edits request")

// validateLeadGitHubAuthorization checks the latest relevant attention at
// prompt construction, outcome acceptance and write binding. A takeover can
// also carry a structured verdict, so require the bound natural Lead reply.
func validateLeadGitHubAuthorization(tx *store.Tx, attention store.Attention, task store.Task, attentionID int64) error {
	rejected := fmt.Errorf("%w: the cited attention is not the task's latest resolved human reply", errInvalidLeadGitHubEdits)
	if attention.ID != attentionID || attention.TaskID != task.ID ||
		attention.Status != "resolved" ||
		(attention.ResolvedByChannel != hitl.ChannelControlAPI &&
			attention.ResolvedByChannel != hitl.ChannelGitHubComment) ||
		strings.TrimSpace(attention.Response) == "" || attention.Response != task.ReplyText {
		return rejected
	}
	switch attention.Kind {
	case hitl.KindNeedsInput, hitl.KindReadyToMerge:
		return nil
	case store.AttentionReviewTakeover:
		detail := attention.ReviewTakeover()
		if detail == nil || detail.PRNumber <= 0 || detail.PRNumber != task.PRNumber {
			return rejected
		}
		matches, err := tx.MatchesLatestLeadReply(attention)
		if err != nil {
			return err
		}
		if matches {
			return nil
		}
	}
	return rejected
}

// persistLeadGitHubEdits journals the accepted Lead GitHub metadata edits
// inside the caller's transaction, atomically with the outcome acceptance.
// A nil plan is a no-op. Every edit must cite the task's actual latest
// resolved human attention and bind to the task's own remote
// identities (the exact candidate is pinned later at execution); a PR title edit additionally
// requires a recorded PR number. Re-accepting the same accepted plan is
// idempotent; retargeting or conflicting duplicates fail with
// store.ErrLeadEditConflict and journal nothing. This function performs no
// remote I/O: execution happens in the ordinary delivery path.
func persistLeadGitHubEdits(tx *store.Tx, task store.Task, edits *leadGitHubEdits) error {
	if edits == nil {
		return nil
	}
	if edits.IssueBody == nil && edits.PRTitle == nil {
		return fmt.Errorf("%w: the metadata plan carries no field edits", errInvalidLeadGitHubEdits)
	}
	for name, edit := range map[string]*githubTextEdit{"issue_body": edits.IssueBody, "pr_title": edits.PRTitle} {
		if edit == nil {
			continue
		}
		if strings.TrimSpace(edit.Desired) == "" {
			return fmt.Errorf("%w: %s edit has an empty desired value", errInvalidLeadGitHubEdits, name)
		}
	}
	if edits.PRTitle != nil && task.PRNumber <= 0 {
		return fmt.Errorf("%w: a PR title edit requires a recorded PR number", errInvalidLeadGitHubEdits)
	}
	if edits.IssueBody != nil && (task.IssueNumber <= 0 || strings.TrimSpace(task.Repo) == "") {
		return fmt.Errorf("%w: an issue body edit requires the task's source issue identity", errInvalidLeadGitHubEdits)
	}
	attention, err := tx.LatestLeadGitHubAttention(task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: the cited human authorization does not exist", errInvalidLeadGitHubEdits)
	}
	if err != nil {
		return err
	}
	if err := validateLeadGitHubAuthorization(tx, attention, task, edits.AttentionID); err != nil {
		return err
	}
	// The candidate is bound at execution time inside afterPush, never from
	// a prior ReviewedSHA: only the exact proven candidate head authorizes a
	// metadata write.
	plan := store.LeadGitHubPlan{
		TaskID:      task.ID,
		AttentionID: attention.ID,
		PRNumber:    task.PRNumber,
		IssueNumber: task.IssueNumber,
	}
	if edits.IssueBody != nil {
		plan.Edits = append(plan.Edits, store.LeadGitHubEdit{
			Field: store.LeadEditIssueBody, Expected: edits.IssueBody.Expected, Desired: edits.IssueBody.Desired,
		})
	}
	if edits.PRTitle != nil {
		plan.Edits = append(plan.Edits, store.LeadGitHubEdit{
			Field: store.LeadEditPRTitle, Expected: edits.PRTitle.Expected, Desired: edits.PRTitle.Desired,
		})
	}
	return tx.PutLeadGitHubEdits(plan)
}
