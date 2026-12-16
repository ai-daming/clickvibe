package intake

import (
	"slices"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// discussionActions reports the agent actions allowed for the last user
// message and whether a create-only (仅建单) decision is permitted.
func discussionActions(r record, bearer bool) ([]string, bool) {
	if r.Origin == nil || len(r.Messages) == 0 {
		return nil, false
	}
	m := r.Messages[len(r.Messages)-1]
	if m.Role != intakeagent.RoleUser ||
		m.Actor != r.Origin.Requester ||
		r.UnanalyzedInputs <= 0 ||
		r.Writing {
		return nil, false
	}

	actions := []string{"cancel"}
	if r.DiscussionControlStatus != "" && len(r.Messages) > 1 && len(m.Attachments) == 0 && m.ReplacesMessageID == "" {
		if r.DiscussionControlStatus == statusPaused {
			return append(actions, "resume"), false
		}
		return append(actions, "pause"), false
	}

	direct := false
	if len(r.Messages) == 1 && !r.ExplicitBranch {
		if _, selected, _ := intakeagent.ParseTargetBranch(m.Text); !selected {
			actions = append(actions, "direct")
			direct = true
		}
	}
	if !direct {
		if len(m.Attachments) > 0 || m.ReplacesMessageID != "" || r.UnanalyzedInputs > 1 {
			return actions, false
		}
	}

	snap := r.Proposal
	if !snap.empty() && r.restoreAllowed(snap) {
		switch snap.Status {
		case statusPaused:
			actions = append(actions, "resume")
		case statusProcessing, statusRetrying:
			actions = append(actions, "pause")
		case statusAwaitingConfirmation, statusAwaitingDuplicate:
			r.restoreProposal(snap, &store.IntakeRow{})
			in := Input{
				ParentMessageID: m.ParentMessageID,
				SentAt:          m.SentAt,
			}
			if (!bearer || r.followsDelivery(in)) && confirmsCurrentPrompt(&r, in) {
				if snap.Status == statusAwaitingConfirmation {
					actions = append(actions, "confirm")
				} else if r.DuplicateNumber > 0 {
					actions = append(actions, "new")
					if !r.BindingConflict {
						actions = append(actions, "reuse")
					}
				}
			}
		}
	}

	allowCreateOnly := r.SpecEnabled &&
		(slices.Contains(actions, "direct") || slices.Contains(actions, "confirm"))
	return actions, allowCreateOnly
}

// applyAgentAction applies an agent decision inside the CAS transaction.
func applyAgentAction(r *record, row *store.IntakeRow, result intakeagent.Result) error {
	actions, allowCreateOnly := discussionActions(*r, row.Owner == "")
	if !slices.Contains(actions, result.Action) {
		return store.ErrConflict
	}
	if result.CreateOnly && !allowCreateOnly {
		return store.ErrConflict
	}
	if len(r.Messages) == 0 {
		return store.ErrConflict
	}
	m := r.Messages[len(r.Messages)-1]
	if result.DecisionMessageID != m.ID || result.DecisionSenderOpenID != m.Actor {
		return store.ErrConflict
	}

	if r.DiscussionControlStatus != "" && (result.Action == "pause" || result.Action == "resume") {
		// Manual resume must leave the original unprocessed message last with
		// its identity and references intact; the control message itself is not authorization.
		r.recordDecision(decisionExternal, result.Action, r.SpecRevision, m.ID, m.Actor)
		r.Messages = r.Messages[:len(r.Messages)-1]
		r.UnanalyzedInputs--
		r.DiscussionControlStatus = ""
		if r.Proposal.Status == statusPaused && r.Proposal.Pending == pendingDiscussion {
			r.Proposal = proposalSnapshot{}
		}
		r.Status = statusPaused
		r.Pending = pendingDiscussion
		row.NextAt = 0
		if result.Action == "resume" {
			r.Status = statusProcessing
			row.NextAt = nowMilli()
		}
		return nil
	}

	if result.Action == "direct" {
		r.ScopeRevision = 1
		r.ApprovedID = m.ID
		r.ApprovedRevision = r.Revision
		r.Pending = pendingSummary
		r.UnanalyzedInputs = 0
		r.Status = statusProcessing
		r.CreateOnly = r.CreateOnly || result.CreateOnly
		r.authorizeScope(m.ID, m.Actor)
		row.NextAt = nowMilli()
		return nil
	}

	if result.Action == "cancel" {
		r.UnanalyzedInputs = 0
		r.DiscussionControlStatus = ""
	}

	if result.Action != "cancel" {
		if !resolveDiscussionScope(r, row, true) {
			return store.ErrConflict
		}
	}

	return applyCurrentDecision(r, row, Input{
		Kind:            result.Action,
		ID:              m.ID,
		Actor:           m.Actor,
		Text:            m.Text,
		SentAt:          m.SentAt,
		ParentMessageID: m.ParentMessageID,
		Revision:        r.Revision,
		CreateOnly:      result.CreateOnly,
	}, row.Owner == "", true)
}
