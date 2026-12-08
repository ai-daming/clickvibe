package runner

import (
	"encoding/json"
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

// validateLeadGitHubAuthorization is the shared check used at acceptance and
// again inside the write-binding transaction: the cited attention must be
// the task's actual resolved human reply from a recognized channel, carry a
// known natural reply kind, and its exact stored response text must equal
// the task's current ReplyText, so a stale or different reply can never
// authorize a metadata write.
func validateLeadGitHubAuthorization(attention store.Attention, task store.Task, attentionID int64) error {
	if attention.ID != attentionID ||
		(attention.Kind != hitl.KindNeedsInput && attention.Kind != hitl.KindReadyToMerge) ||
		attention.Status != "resolved" ||
		(attention.ResolvedByChannel != hitl.ChannelControlAPI &&
			attention.ResolvedByChannel != hitl.ChannelGitHubComment) ||
		attention.Response == "" || attention.Response != task.ReplyText {
		return fmt.Errorf("%w: the cited attention is not the task's latest resolved human reply",
			errInvalidLeadGitHubEdits)
	}
	return nil
}

// persistLeadGitHubEdits journals the accepted Lead GitHub metadata edits
// inside the caller's transaction, atomically with the outcome acceptance.
// A nil plan is a no-op. Every edit must cite the task's actual latest
// resolved human attention (a needs_input reply resolved through a real
// channel with a nonempty response) and bind to the task's own remote
// identities (the exact candidate is pinned later at execution); a PR title edit additionally
// requires a recorded PR number. Re-accepting the same accepted plan is
// idempotent; retargeting or conflicting duplicates fail with
// store.ErrLeadEditConflict and journal nothing. This function performs no
// remote I/O: execution happens in the ordinary delivery path.
func persistLeadGitHubEdits(tx *store.Tx, task store.Task, edits *leadGitHubEdits) error {
	return checkLeadGitHubEdits(tx, task, edits, 0, true)
}

func checkLeadGitHubEdits(tx *store.Tx, task store.Task, edits *leadGitHubEdits, turnID int64, persist bool) error {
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
	if attention.Status == "open" && turnID != 0 {
		reply, err := consumedMetadataReply(tx, task.ID, turnID)
		if err != nil {
			return err
		}
		if attention.ID != edits.AttentionID || !matchesLeadReplyAttention(attention, task, reply) {
			return fmt.Errorf("%w: the cited Attention does not match the human reply consumed by this turn", errInvalidLeadGitHubEdits)
		}
		if persist {
			if err := tx.ResolveLeadDecisionAttention(attention, reply.Channel, reply.Message); err != nil {
				return err
			}
		}
	} else if err := validateLeadGitHubAuthorization(attention, task, edits.AttentionID); err != nil {
		return err
	}
	if !persist {
		return nil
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

// A linked reply supplies the same scoped evidence as the v14 resolved
// reply. The blocker itself has no authority to grant writes.
func matchesLeadReplyAttention(attention store.Attention, task store.Task, reply store.LeadReply) bool {
	return reply.AttentionID != nil && attention.ID == *reply.AttentionID &&
		(attention.Kind == hitl.KindNeedsInput || attention.Kind == hitl.KindReadyToMerge) &&
		reply.Phase == attention.Kind && reply.Message != "" && reply.Message == task.ReplyText &&
		(reply.Channel == hitl.ChannelControlAPI || reply.Channel == hitl.ChannelGitHubComment)
}

func consumedMetadataReply(tx *store.Tx, taskID string, turnID int64) (store.LeadReply, error) {
	inputs, err := tx.LeadTurnInputs(taskID, turnID)
	if err != nil {
		return store.LeadReply{}, err
	}
	for i := len(inputs) - 1; i >= 0; i-- {
		if inputs[i].Kind == store.MailboxHumanReply {
			var reply store.LeadReply
			err := json.Unmarshal(inputs[i].Payload, &reply)
			return reply, err
		}
	}
	return store.LeadReply{}, nil
}
