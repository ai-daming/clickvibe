package intakeagent

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	confirmIssueText    = "确认建单"
	targetBranchHeading = "【目标分支】"
)

func decisionText(text string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(text), "。！!"))
}

func concreteChange(text string) bool {
	text = strings.ToLower(strings.TrimSpace(text))
	if len(strings.Fields(text)) == 0 || isGenericAuthorizationExcerpt(text) {
		return false
	}
	for _, verb := range []string{"修复", "替换", "更换", "更新", "新增", "移除", "优化", "调整", "fix ", "add ", "change ", "replace ", "remove ", "update ", "show "} {
		if strings.HasPrefix(text, verb) && len([]rune(text)) > len([]rune(verb))+1 {
			return true
		}
	}
	for _, predicate := range []string{
		"换成", "换掉", "改成", "改为", "加一个", "坏了", "报错", "失效", "打不开", "不能", "无法", "有bug", "fails", "broken",
		"帮我修复", "请修复", "请支持", "还要支持", "需要支持", "希望支持", "希望增加", "缺少",
	} {
		if strings.Contains(text, predicate) && len([]rune(text)) > len([]rune(predicate))+1 {
			return true
		}
	}
	return false
}

func hasConcreteChange(turns []Turn) bool {
	for _, turn := range turns {
		if turn.Role == RoleUser && concreteChange(turn.Text) {
			return true
		}
	}
	return false
}

type summaryAuthority struct {
	messageID   string
	choice      string
	issueNumber int
}

func explicitCancellation(text string) bool {
	switch decisionText(text) {
	case "取消", "取消需求", "确认取消", "确认关闭", "不用建了", "那算了，就按已满足关闭吧",
		"不用建了，关闭吧", "好的，不用建了，关闭吧", "刚看到了，不用建了，关闭吧",
		"再确认一次，不用建了，关闭吧", "看到了，不用建了，关闭吧", "刚看到补发的结果了，不用建了，关闭吧",
		"cancel", "cancel this request":
		return true
	}
	return false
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
		var override string
		if req.explicitBranch {
			override = req.BaseBranch
		}
		if res.ScopeRestatement != "" && (res.Intent != IntentSupplement ||
			scopeProse(res.ScopeRestatement) == "" || scopeProse(res.Reply) == "" ||
			utf8.RuneCountInString(targetBranchScopePrefix(override)+scopeReplyText(res)) > 3500) {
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
	return scopeProse(res.ScopeRestatement) + "\n\n" + scopeProse(res.Reply) +
		"\n请需求提出人核对以上范围，确认后回复「" + confirmIssueText + "」。"
}

var targetBranchDirective = regexp.MustCompile(`^(?:/base-branch(?:[ \t]+|$)|目标分支[ \t]*[:：][ \t]*|请将目标分支设为[ \t]*)`)

// An explicit declaration occupies the first line of a requester text message.
// Additional lines can describe the request.
func parseTargetBranch(text string) (branch string, selected, malformed bool) {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.TrimSpace(line)
	directive := targetBranchDirective.FindString(line)
	if directive == "" {
		return "", false, false
	}
	branch = strings.TrimSpace(line[len(directive):])
	if !strings.HasPrefix(directive, "/base-branch") {
		branch = strings.TrimSpace(strings.TrimSuffix(branch, "。"))
	}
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

const documentedScopeConfirmation = "按刚才说的范围建 issue"

// scopeConfirmation matches the canonical and documented whole replies only.
// decisionText normalizes casing and trailing sentence punctuation; anything
// else (quotes, prefixes, negations, extra words) fails closed.
func scopeConfirmation(text string) bool {
	switch decisionText(text) {
	case confirmIssueText, "确认创建 issue", "就按这个范围建单", "按这个范围新建 issue",
		documentedScopeConfirmation, "confirm issue creation":
		return true
	}
	return false
}
