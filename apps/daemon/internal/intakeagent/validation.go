package intakeagent

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/issue"
)

const targetBranchHeading = "【目标分支】"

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
	correction := req.ArtifactFeedback != ""
	if correction && (res.Intent != "" || res.MaterialIDs != nil) {
		return errors.New("an artifact round only accepts a corrected artifact or a plain reply")
	}
	if res.MaterialIDs != nil {
		return validateMaterialRequest(res, req)
	}
	if res.Intent != "" && !validIntent(res.Intent) {
		return errors.New("invalid intake intent")
	}
	if err := validatePreflightResult(res, req); err != nil {
		return err
	}
	if res.Intent == IntentAlreadySatisfied && !req.checkRepo {
		return errors.New("preflight evidence without a concrete requested change")
	}

	if res.Intent == IntentComplete || res.Draft != nil || res.DuplicateChoice != "" || res.DuplicateIssue != 0 {
		return errors.New("discussion cannot draft or authorize issue creation")
	}
	if res.Intent == "" {
		blank := strings.TrimSpace(res.Reply) == ""
		if blank && len(res.Artifacts) == 0 {
			return errors.New("an intent-less discussion reply must not be blank")
		}
		// Only a plain answer or an attachment may be returned on a correction.
		if (blank || correction) && (res.ScopeUnchanged || res.ScopeRestatement != "" || res.TargetBranch != nil ||
			res.Action != "" || res.Investigate || res.SearchIssues || res.Design != nil) {
			return errors.New("an artifact round only accepts a corrected artifact or a plain reply")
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

// validateBusinessDraft checks the public Issue fields supplied by Lead.
func validateBusinessDraft(draft *Draft, req Request) error {
	if !validDraft(draft) || strings.TrimSpace(draft.ProblemEvidence+draft.Background) == "" ||
		strings.TrimSpace(draft.NonGoals) == "" ||
		len(draft.DesignModuleAnchors) > 0 || len(draft.TechnicalConstraints) > 0 ||
		utf8.RuneCountInString(strings.TrimSpace(draft.Title)) > 50 ||
		strings.ContainsFunc(draft.Title, unicode.IsControl) {
		return errors.New("intake requires a minimum business draft")
	}
	if len(draft.Labels) > 1 || (len(draft.Labels) == 1 && draft.Labels[0] != issue.IgnoreLabel) {
		return errors.New("unsupported issue labels")
	}
	if draftLeaksMaterial(draft, req) {
		return errors.New("draft must not echo attachment paths or the material directory")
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
