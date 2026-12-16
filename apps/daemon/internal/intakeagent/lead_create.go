package intakeagent

import (
	"errors"
	"strings"
)

// A topic ID enables durable native workspace and session reuse.
func leadDiscussion(req Request) bool {
	return req.ConversationID != "" && req.phase == phaseDiscussion
}

type leadCreateArg struct {
	Draft
	Difference     string `json:"difference"`
	Source         int    `json:"source_turn"`
	DuplicateIssue *int   `json:"duplicate_issue"`
	Only           bool   `json:"create_only"`
}

// applyDraftArg applies Lead draft values with a bounded
// preflight citation source, rendered empty dependency list normalization and
// the server-owned confirmed goal override.
func applyDraftArg(req Request, res *Result, draft Draft, difference string, source int) (Draft, error) {
	if source < 0 || source > len(req.Turns) {
		return Draft{}, errors.New("invalid difference source")
	}
	if source > 0 {
		res.PreflightDifferenceMessageID = req.Turns[source-1].MessageID
	}
	res.PreflightDifference = difference
	// The public Issue contract renders an empty dependency list as None.
	// Preserve that representation when a backend sends the rendered value.
	if len(draft.Dependencies) == 1 && strings.EqualFold(strings.TrimSpace(draft.Dependencies[0]), "None") {
		draft.Dependencies = nil
	}
	if req.ConfirmedScope != "" {
		draft.Goal = req.ConfirmedScope
	}
	return draft, nil
}

// ValidateLeadDraft validates the new Lead create_issue Result contract for
// the service, independent of summary authority or phase. It uses the real
// turns and requester identity supplied by the service; it never checks
// IssueCandidates, which the service verifies against its own real query.
func ValidateLeadDraft(req Request, res Result) error {
	if res.Action != "direct" && res.Action != "confirm" {
		return errors.New("lead draft action must be direct or confirm")
	}
	if res.Intent != IntentComplete {
		return errors.New("lead draft requires complete intent")
	}
	if res.DuplicateChoice != "" {
		return errors.New("lead draft must not choose a duplicate answer")
	}
	if res.DuplicateIssue < 0 {
		return errors.New("negative duplicate_issue")
	}
	if res.Draft == nil {
		return errors.New("lead draft requires a business draft")
	}
	if res.TargetBranch != nil || res.Investigate || res.ScopeUnchanged || res.ScopeRestatement != "" ||
		res.SearchIssues || res.MaterialIDs != nil || len(res.Artifacts) != 0 || len(res.PreflightEvidence) != 0 {
		return errors.New("lead draft must not carry conflicting operations")
	}
	if req.RequesterOpenID == "" || res.DecisionMessageID == "" || res.DecisionSenderOpenID == "" ||
		res.DecisionSenderOpenID != req.RequesterOpenID {
		return errors.New("lead draft decision does not match the current requester")
	}
	if err := decisionEvidence(&res, req, IntentComplete); err != nil {
		return err
	}
	if err := validatePreflightResult(res, req); err != nil {
		return err
	}
	return validateBusinessDraft(res.Draft, req)
}
