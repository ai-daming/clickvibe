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

	reviewHandoff bool
}

func scopedHumanInput(tx *store.Tx, taskID string, turnID int64) (store.ActorMessage, bool, error) {
	inputs, err := tx.LeadTurnInputs(taskID, turnID)
	if err != nil {
		return store.ActorMessage{}, false, err
	}
	var reviewInputID int64
	for i := len(inputs) - 1; i >= 0; i-- {
		input := inputs[i]
		if input.Kind == store.MailboxReviewOutcome && input.Status == "delivered" && input.FromActorID == "" {
			var outcome struct {
				Coordinate   bool  `json:"lead_coordination"`
				HumanInputID int64 `json:"human_input_id"`
			}
			if err := json.Unmarshal(input.Payload, &outcome); err != nil {
				return store.ActorMessage{}, false, err
			}
			if outcome.Coordinate && reviewInputID == 0 {
				reviewInputID = outcome.HumanInputID
			}
		}
		if input.Kind != store.MailboxHumanReply && input.Kind != "steer" {
			continue
		}
		if trustedLeadReply(input) {
			return input, false, nil
		}
		return store.ActorMessage{}, false, errMissingScopedInput
	}
	if reviewInputID != 0 {
		input, err := tx.DeliveredLeadInput(taskID, reviewInputID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return store.ActorMessage{}, false, err
		}
		if trustedLeadReply(input) {
			return input, true, nil
		}
	}
	return store.ActorMessage{}, false, errMissingScopedInput
}

var errMissingScopedInput = fmt.Errorf("%w: scope requires a delivered human reply bound to the Lead turn", errInvalidLeadGitHubEdits)

func trustedLeadReply(input store.ActorMessage) bool {
	var reply store.LeadReply
	return input.Kind == store.MailboxHumanReply && input.FromActorID == "" && input.Status == "delivered" &&
		json.Unmarshal(input.Payload, &reply) == nil && strings.TrimSpace(reply.Message) != "" &&
		(reply.Channel == hitl.ChannelControlAPI || reply.Channel == hitl.ChannelGitHubComment)
}

// The Lead interprets intent. The daemon binds that interpretation to the
// received mailbox record and freezes the task's GitHub identities itself.
func captureGitHubScope(tx *store.Tx, task store.Task, verdict leadResult) (*leadGitHubScope, error) {
	if verdict.Status != "answer" || task.Repo == "" {
		return nil, fmt.Errorf("%w: GitHub authorization belongs on an answer to human input", errInvalidLeadGitHubEdits)
	}
	input, historical, err := scopedHumanInput(tx, task.ID, verdict.turnID)
	if err != nil {
		return nil, err
	}
	if historical {
		if task.ResumeState != store.Reviewing {
			return nil, fmt.Errorf("%w: the review handoff is no longer active", errInvalidLeadGitHubEdits)
		}
		latest, _, err := tx.WorkerInputBoundary(task.ID)
		if err != nil {
			return nil, err
		}
		if latest != input.ID {
			return nil, fmt.Errorf("%w: newer human input supersedes the review handoff", errInvalidLeadGitHubEdits)
		}
	}
	scope := &leadGitHubScope{InputID: input.ID, Repo: task.Repo, Fields: *verdict.GitHubAuthorization, reviewHandoff: historical}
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
	input, _, err := scopedHumanInput(tx, task.ID, turnID)
	if err != nil {
		return err
	}
	if input.ID != scope.InputID {
		return fmt.Errorf("%w: the accepting turn does not match the authorized input", errInvalidLeadGitHubEdits)
	}
	return nil
}
