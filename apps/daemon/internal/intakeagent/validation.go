package intakeagent

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

const targetBranchHeading = "【目标分支】"

type summaryAuthority struct {
	messageID   string
	choice      string
	issueNumber int
}

func targetBranchScopePrefix(branch string) string {
	if branch == "" {
		return ""
	}
	return targetBranchHeading + branch + "\n"
}

// Keep the confirmed target heading reserved for the server.
func scopeProse(text string) string {
	var lines []string
	for line := range strings.SplitSeq(SanitizeSecretsKeepLinks(text), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), targetBranchHeading) {
			lines = append(lines, line)
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func validateMaterialRequest(res Result, req Request) error {
	if len(req.MaterialDirectory) == 0 {
		return errors.New("material request without a server directory")
	}
	if res.Intent != "" || res.Reply != "" || res.ScopeRestatement != "" || res.ScopeUnchanged ||
		res.Investigate || len(res.Artifacts) != 0 || res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" ||
		res.Draft != nil || res.DuplicateChoice != "" || res.DuplicateIssue != 0 ||
		len(res.PreflightEvidence) > 0 || res.PreflightDifferenceMessageID != "" || res.PreflightDifference != "" {
		return errors.New("material request must be the only output")
	}
	if len(res.MaterialIDs) < 1 || len(res.MaterialIDs) > maxAttachmentFiles {
		return errors.New("material request requires 1 to 8 distinct ids")
	}
	seen := make(map[string]bool, len(res.MaterialIDs))
	for _, id := range res.MaterialIDs {
		if id == "" || id != strings.TrimSpace(id) ||
			strings.ContainsFunc(id, unicode.IsControl) || seen[id] {
			return errors.New("invalid material id")
		}
		seen[id] = true
	}
	return nil
}

func validatePhaseResult(res Result, req Request) error {
	if res.MaterialIDs != nil {
		return validateMaterialRequest(res, req)
	}
	if req.phase == phaseSummary {
		if res.Investigate || res.ScopeUnchanged {
			return errors.New("summary must not carry discussion flags")
		}
		if res.Intent != "" && !validIntent(res.Intent) {
			return errors.New("invalid intake intent")
		}
	} else if res.Intent != "" && !validIntent(res.Intent) {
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
		if res.Intent == "" {
			if strings.TrimSpace(res.Reply) == "" {
				return errors.New("an intent-less discussion reply must not be blank")
			}
			if (res.ScopeUnchanged && res.ScopeRestatement != "") || res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" ||
				res.DuplicateChoice != "" || res.DuplicateIssue != 0 || len(res.PreflightEvidence) > 0 {
				return errors.New("an intent-less discussion reply is a plain answer only")
			}
			return nil
		}
		if res.ScopeUnchanged && (res.ScopeRestatement != "" || res.Intent == IntentCancel ||
			res.Intent == IntentAlreadySatisfied || res.Intent == IntentHold || strings.TrimSpace(res.Reply) == "") {
			return errors.New("scope_unchanged is a plain unverified explanation only")
		}
		if res.ScopeRestatement != "" && (res.Intent != IntentSupplement ||
			scopeProse(res.ScopeRestatement) == "" || scopeProse(res.Reply) == "") {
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
		if res.Draft != nil {
			return errors.New("unclear must not carry a draft")
		}
		if res.DecisionMessageID != "" || res.DecisionSenderOpenID != "" ||
			res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
			return errors.New("invalid blocking question")
		}
		if strings.TrimSpace(res.Reply) == "" {
			return errors.New("blocking question requires a reply")
		}
	case IntentComplete:
		if (res.DecisionMessageID != "" && res.DecisionMessageID != req.authority.messageID) ||
			(res.DecisionSenderOpenID != "" && res.DecisionSenderOpenID != req.RequesterOpenID) {
			return errors.New("summary decision does not match the authorized message")
		}
		if res.DuplicateChoice != "" && res.DuplicateChoice != req.authority.choice ||
			res.DuplicateIssue != 0 && res.DuplicateIssue != req.authority.issueNumber {
			return errors.New("duplicate answer does not match the authorized choice")
		}
		if res.DecisionMessageID != "" && res.DecisionSenderOpenID != "" {
			if err := decisionEvidence(&res, req, IntentComplete); err != nil {
				return errors.New("summary decision does not match an authorized requester turn")
			}
		}
		if !validDraft(res.Draft) || strings.TrimSpace(res.Draft.ProblemEvidence+res.Draft.Background) == "" ||
			strings.TrimSpace(res.Draft.NonGoals) == "" ||
			len(res.Draft.DesignModuleAnchors) > 0 || len(res.Draft.TechnicalConstraints) > 0 ||
			utf8.RuneCountInString(strings.TrimSpace(res.Draft.Title)) > 50 ||
			strings.ContainsFunc(res.Draft.Title, unicode.IsControl) {
			return errors.New("summary requires a minimum business draft")
		}
		if req.authority.choice != "" && res.DuplicateChoice == "" {
			return errors.New("summary complete requires a duplicate answer")
		}
		if draftLeaksMaterial(res.Draft, req) {
			return errors.New("summary draft must not echo attachment paths or the material directory")
		}
	default:
		return errors.New("invalid summary intent")
	}
	if err := validateIntakeResult(&res, req); err != nil {
		return err
	}
	return nil
}

func draftLeaksMaterial(draft *Draft, req Request) bool {
	if draft == nil {
		return false
	}
	text := draft.Title + "\n" + BuildIssueBody(draft, "")
	for _, turn := range req.Turns {
		for _, attachment := range turn.Attachments {
			if filepath.IsAbs(attachment.Path) && strings.Contains(text, attachment.Path) {
				return true
			}
		}
	}
	if len(req.MaterialDirectory) == 0 {
		return false
	}
	encoded, _ := json.Marshal(req.MaterialDirectory)
	return strings.Contains(text, string(encoded))
}

const scopeOfferHint = "\n\n可按此范围建单，也可以继续补充。"

// DiscussionOffer renders the scope-ready message: the answer first, then the
// system-provided explicit branch heading and the scope restatement. Model
// branch headings are stripped, and the closing hint stays an optional
// reminder instead of demanding a fixed passphrase.
func DiscussionOffer(override string, res Result) string {
	answer := scopeProse(res.Reply)
	scope := scopeProse(res.ScopeRestatement)
	if scope == "" {
		return strings.TrimSpace(answer)
	}
	if answer != "" {
		answer += "\n\n"
	}
	return strings.TrimSpace(answer+targetBranchScopePrefix(override)+scope) + scopeOfferHint
}

// PlainReply is the sanitized display text of a discussion answer with model
// branch headings removed.
func PlainReply(text string) string {
	return scopeProse(text)
}

// Only the explicit slash command is interpreted outside the conversation.
func parseTargetBranch(text string) (branch string, selected, malformed bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	const command = "/base-branch"
	tail, ok := strings.CutPrefix(line, command)
	if !ok || (tail != "" && tail[0] != ' ' && tail[0] != '\t') {
		return "", false, false
	}
	branch = strings.TrimSpace(tail)
	switch branch {
	case "--default", "默认":
		return "", true, false
	}
	// The value must survive the Issue metadata reader, which strips HTML
	// comments. Repository preparation validates Git ref syntax separately.
	if branch == "" || !utf8.ValidString(branch) || strings.Contains(branch, "<!--") ||
		strings.ContainsFunc(branch, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return "", true, true
	}
	return branch, true, false
}
