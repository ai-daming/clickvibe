package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/hitl"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

type leadGitHubScope struct {
	InputID int64    `json:"input_id"`
	Repo    string   `json:"repo"`
	Issue   int      `json:"issue"`
	PR      int      `json:"pr"`
	Fields  []string `json:"fields"`
}

func latestScopedHumanInput(tx *store.Tx, taskID string, turnID int64) (store.ActorMessage, error) {
	inputs, err := tx.LeadTurnInputs(taskID, turnID)
	if err != nil {
		return store.ActorMessage{}, err
	}
	for i := len(inputs) - 1; i >= 0; i-- {
		input := inputs[i]
		if input.Kind != store.MailboxHumanReply && input.Kind != "steer" {
			continue
		}
		var reply store.LeadReply
		if err := json.Unmarshal(input.Payload, &reply); err != nil {
			return store.ActorMessage{}, err
		}
		if input.Kind == store.MailboxHumanReply && input.FromActorID == "" && input.Status == "delivered" &&
			(reply.Channel == hitl.ChannelControlAPI || reply.Channel == hitl.ChannelGitHubComment) &&
			strings.TrimSpace(reply.Message) != "" {
			return input, nil
		}
		break
	}
	return store.ActorMessage{}, fmt.Errorf("%w: scope requires a human reply delivered to its accepting turn", errInvalidLeadGitHubEdits)
}

// The Lead interprets intent. The daemon binds that interpretation to the
// received mailbox record and freezes the task's GitHub identities itself.
func captureGitHubScope(tx *store.Tx, task store.Task, verdict leadResult) (*leadGitHubScope, error) {
	if verdict.Status != "answer" || task.Repo == "" {
		return nil, fmt.Errorf("%w: GitHub authorization belongs on an answer to human input", errInvalidLeadGitHubEdits)
	}
	input, err := latestScopedHumanInput(tx, task.ID, verdict.turnID)
	if err != nil {
		return nil, err
	}
	scope := &leadGitHubScope{InputID: input.ID, Repo: task.Repo, Fields: *verdict.GitHubAuthorization}
	for _, field := range scope.Fields {
		switch {
		case field == store.LeadEditIssueBody && task.IssueNumber > 0:
			scope.Issue = task.IssueNumber
		case field == store.LeadEditPRTitle && task.PRNumber > 0:
			scope.PR = task.PRNumber
		default:
			return nil, fmt.Errorf("%w: authorization contains an unsupported field or missing task target", errInvalidLeadGitHubEdits)
		}
	}
	return scope, nil
}

func carriedGitHubScope(tx *store.Tx, task store.Task, turnID int64, field string) error {
	decision, err := tx.LatestGitHubScopeDecision(task.ID)
	if errors.Is(err, store.ErrNotFound) || err == nil && decision.TurnID != turnID {
		return fmt.Errorf("%w: the cited authorization is absent or superseded", errInvalidLeadGitHubEdits)
	}
	if err != nil {
		return err
	}
	plan, err := decodeLeadDecision(decision)
	if err != nil {
		return err
	}
	scope := plan.GitHubScope
	if scope == nil || !strings.EqualFold(scope.Repo, task.Repo) || !slices.Contains(scope.Fields, field) ||
		(field == store.LeadEditIssueBody && scope.Issue != task.IssueNumber) ||
		(field == store.LeadEditPRTitle && scope.PR != task.PRNumber) {
		return fmt.Errorf("%w: the field or target is outside the cited scope", errInvalidLeadGitHubEdits)
	}
	input, err := latestScopedHumanInput(tx, task.ID, turnID)
	if err != nil {
		return err
	}
	if input.ID != scope.InputID {
		return fmt.Errorf("%w: the accepting turn does not match the authorized input", errInvalidLeadGitHubEdits)
	}
	return nil
}
