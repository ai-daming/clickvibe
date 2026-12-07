package intake

import (
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
)

// Discussion has its own wire format so draft and duplicate fields are
// rejected even if Pi sends them as null or empty.
type discussionResult struct {
	Intent               string              `json:"intent"`
	Reply                string              `json:"reply"`
	ScopeRestatement     string              `json:"scope_restatement,omitempty"`
	DecisionMessageID    string              `json:"decision_message_id,omitempty"`
	DecisionSenderOpenID string              `json:"decision_sender_open_id,omitempty"`
	PreflightEvidence    []PreflightEvidence `json:"preflight_evidence,omitempty"`
}

func parseIntakePhaseResult(out []byte, phase intakePhase) (Result, error) {
	if phase == phaseSummary {
		var res Result
		err := parseBoundedJSON(out, &res)
		return res, err
	}
	var res discussionResult
	if err := parseBoundedJSON(out, &res); err != nil {
		return Result{}, err
	}
	return Result{
		Intent: res.Intent, Reply: res.Reply, ScopeRestatement: res.ScopeRestatement,
		DecisionMessageID: res.DecisionMessageID, DecisionSenderOpenID: res.DecisionSenderOpenID,
		PreflightEvidence: res.PreflightEvidence,
	}, nil
}

func validatePhaseResult(res Result, req Request) error {
	if !validIntent(res.Intent) {
		return errors.New("invalid intake intent")
	}
	if err := validatePreflightResult(res, req); err != nil {
		return err
	}
	if res.Intent == IntentAlreadySatisfied && !req.checkRepo {
		return errors.New("preflight evidence without a concrete requested change")
	}
	if req.phase != phaseSummary {
		if res.Intent == IntentComplete || res.Draft != nil || res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("discussion cannot draft or authorize issue creation")
		}
		if res.ScopeRestatement != "" && (res.Intent != IntentSupplement || !req.checkRepo ||
			strings.TrimSpace(res.ScopeRestatement) == "" || strings.TrimSpace(res.Reply) == "" ||
			!feishu.FitsPlainOutgoingBudget(scopeReplyText(res))) {
			return errors.New("invalid scope restatement")
		}
		if res.Intent == IntentCancel {
			return decisionEvidence(&res, req, IntentCancel)
		}
		if res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" {
			return errors.New("unexpected discussion decision evidence")
		}
		return nil
	}

	if req.authority.messageID == "" || res.ScopeRestatement != "" {
		return errors.New("invalid summary authorization or scope restatement")
	}
	switch res.Intent {
	case IntentAlreadySatisfied:
		return nil
	case IntentUnclear:
		if res.Draft != nil || strings.TrimSpace(res.Reply) == "" ||
			res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" ||
			res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("invalid blocking question")
		}
	case IntentComplete:
		if res.DecisionMessageID != req.authority.messageID || res.DecisionSenderOpenID != req.RequesterOpenID {
			return errors.New("summary decision does not match the authorized message")
		}
		if !validDraft(res.Draft) || strings.TrimSpace(res.Draft.ProblemEvidence+res.Draft.Background) == "" ||
			strings.TrimSpace(res.Draft.NonGoals) == "" ||
			len(res.Draft.DesignModuleAnchors) > 0 || len(res.Draft.TechnicalConstraints) > 0 ||
			utf8.RuneCountInString(strings.TrimSpace(res.Draft.Title)) > 50 ||
			strings.ContainsFunc(res.Draft.Title, unicode.IsControl) {
			return errors.New("summary requires a minimum business draft")
		}
		if res.DuplicateChoice != req.authority.choice || res.DuplicateIssue != req.authority.issueNumber {
			return errors.New("duplicate answer does not match the authorized choice")
		}
	default:
		return errors.New("invalid summary intent")
	}
	return validateIntakeResult(&res, req)
}

func scopeReplyText(res Result) string {
	return strings.TrimSpace(SanitizeSecretsKeepLinks(res.ScopeRestatement)) + "\n\n" + strings.TrimSpace(SanitizeSecretsKeepLinks(res.Reply)) +
		"\n请需求提出人核对以上范围，确认后回复「" + confirmIssueText + "」。"
}
