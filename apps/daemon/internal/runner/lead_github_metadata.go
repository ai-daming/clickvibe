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
// except as the exact GitHub write payload. Baseline optionally cites the
// opaque snapshot proof the Lead context delivered next to that text; the
// citation lets delivery restore credential-like redactions from the
// authoritative field and re-verify the exact baseline. Older plans without
// a citation keep the exact-match contract.
type githubTextEdit struct {
	Expected string `json:"expected"`
	Desired  string `json:"desired"`
	Baseline string `json:"baseline,omitempty"`
}

// leadGitHubEdits cites either a previously accepted scope or the linked
// human Attention for immediate delivery. Only the named fields can change.
type leadGitHubEdits struct {
	AttentionID         int64           `json:"attention_id,omitempty"`
	AuthorizationTurnID int64           `json:"authorization_turn_id,omitempty"`
	IssueBody           *githubTextEdit `json:"issue_body,omitempty"`
	PRTitle             *githubTextEdit `json:"pr_title,omitempty"`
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

// persistLeadGitHubEdits is the v14 journal entry point for an already
// resolved reply. Current decisions supply their accepting turn.
func persistLeadGitHubEdits(tx *store.Tx, task store.Task, edits *leadGitHubEdits) error {
	return checkLeadGitHubEdits(tx, task, edits, 0, true, nil)
}

// checkLeadGitHubEdits validates the plan and, when persist is set, journals
// it. baselines carries the accepted per-field snapshot proofs recorded with
// the decision (empty on validation-only and legacy entry points).
func checkLeadGitHubEdits(tx *store.Tx, task store.Task, edits *leadGitHubEdits, turnID int64, persist bool,
	baselines map[string]string) error {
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
		if edit.Baseline != "" && !isLeadBaselineProof(edit.Baseline) {
			return fmt.Errorf("%w: %s cites a malformed snapshot proof", errInvalidLeadGitHubEdits, name)
		}
	}
	if edits.PRTitle != nil && task.PRNumber <= 0 {
		return fmt.Errorf("%w: a PR title edit requires a recorded PR number", errInvalidLeadGitHubEdits)
	}
	if edits.IssueBody != nil && (task.IssueNumber <= 0 || strings.TrimSpace(task.Repo) == "") {
		return fmt.Errorf("%w: an issue body edit requires the task's source issue identity", errInvalidLeadGitHubEdits)
	}
	if edits.AuthorizationTurnID != 0 {
		if edits.AuthorizationTurnID >= turnID || edits.AttentionID != 0 || edits.AuthorizationTurnID < 1 {
			return fmt.Errorf("%w: cite one earlier accepted authorization turn", errInvalidLeadGitHubEdits)
		}
		if edits.IssueBody != nil {
			if err := carriedGitHubScope(tx, task, edits.AuthorizationTurnID, store.LeadEditIssueBody); err != nil {
				return err
			}
		}
		if edits.PRTitle != nil {
			if err := carriedGitHubScope(tx, task, edits.AuthorizationTurnID, store.LeadEditPRTitle); err != nil {
				return err
			}
		}
	} else {
		if _, err := tx.LatestGitHubScopeDecision(task.ID); err == nil {
			return fmt.Errorf("%w: cite the accepted GitHub scope or record new authorization", errInvalidLeadGitHubEdits)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err := checkImmediateGitHubReply(tx, task, edits.AttentionID, turnID); err != nil {
			return err
		}
	}
	if !persist {
		return nil
	}
	plan := store.LeadGitHubPlan{
		TaskID: task.ID, Repo: task.Repo, AttentionID: edits.AttentionID,
		AuthorizationTurnID: edits.AuthorizationTurnID, PRNumber: task.PRNumber, IssueNumber: task.IssueNumber,
	}
	if edits.IssueBody != nil {
		plan.Edits = append(plan.Edits, store.LeadGitHubEdit{
			Field: store.LeadEditIssueBody, Expected: edits.IssueBody.Expected, Desired: edits.IssueBody.Desired,
			BaselineProof: baselines[store.LeadEditIssueBody],
		})
	}
	if edits.PRTitle != nil {
		plan.Edits = append(plan.Edits, store.LeadGitHubEdit{
			Field: store.LeadEditPRTitle, Expected: edits.PRTitle.Expected, Desired: edits.PRTitle.Desired,
			BaselineProof: baselines[store.LeadEditPRTitle],
		})
	}
	return tx.PutLeadGitHubEdits(plan)
}

func checkImmediateGitHubReply(tx *store.Tx, task store.Task, attentionID, turnID int64) error {
	attention, err := tx.LatestLeadGitHubAttention(task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("%w: the cited human authorization does not exist", errInvalidLeadGitHubEdits)
	}
	if err != nil {
		return err
	}
	if turnID != 0 {
		reply, err := consumedMetadataReply(tx, task.ID, turnID)
		if err != nil {
			return err
		}
		if reply.Message == "" && attention.Status == "resolved" {
			reply, err = tx.LegacyLeadReplyForTurn(task.ID, turnID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if attention.ID != attentionID || !matchesLeadReplyAttention(attention, task, reply) {
			return fmt.Errorf("%w: the cited attention is not the task's latest resolved human reply or a live reply consumed by this turn", errInvalidLeadGitHubEdits)
		}
		if attention.Status == "open" {
			return nil
		}
	}
	return validateLeadGitHubAuthorization(tx, attention, task, attentionID)
}

// A linked reply supplies the same scoped evidence as the v14 resolved
// reply. The blocker itself has no authority to grant writes.
func matchesLeadReplyAttention(attention store.Attention, task store.Task, reply store.LeadReply) bool {
	if reply.AttentionID == nil || attention.ID != *reply.AttentionID ||
		strings.TrimSpace(reply.Message) == "" || reply.Message != task.ReplyText ||
		(reply.Channel != hitl.ChannelControlAPI && reply.Channel != hitl.ChannelGitHubComment) {
		return false
	}
	switch attention.Kind {
	case hitl.KindNeedsInput, hitl.KindReadyToMerge:
		return reply.Phase == attention.Kind
	case store.AttentionReviewTakeover:
		detail := attention.ReviewTakeover()
		return reply.Phase == store.NeedsInput && detail != nil && detail.PRNumber > 0 && detail.PRNumber == task.PRNumber
	default:
		return false
	}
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
