package intake

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	confirmIssueText = "确认建单"
	scopeIntent      = "scope_confirmation"
	duplicateIntent  = "duplicate_confirmation"
)

func decisionText(text string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(text), "。！!"))
}

var creationVetoPattern = regexp.MustCompile(
	`(?:不要|别|暂缓|暂停|推迟|延后|暂不|先不|不必|不用|无需|不)\s*(?:急着|立即|马上|现在|去|帮我|真的)?\s*(?:建单|提单|开单|(?:提交|创建|新建|开|建)\s*(?:个|一个|这个|任何)?\s*(?:issue|工单))` +
		`|(?:建单|开单|提单|创建\s*(?:个\s*)?(?:issue|工单)|新建\s*(?:个\s*)?(?:issue|工单))\s*(?:先等等|先等|等我|之后再说|延后|推迟|晚点|稍后|暂缓)` +
		`|(?:等我确认|等待确认|等确认|确认后|以后|回头|晚点|稍后|待我确认)[^，。；！？,;.!?\r\n]{0,12}再\s*(?:建单|提单|开单|创建|新建)` +
		`|\b(?:don['’]?t|do\s+not|never|not|without|avoid|defer|delay|postpone|hold\s+off(?:\s+(?:on|before))?|wait\s+(?:to|before))\s+(?:(?:actually|immediately|yet|now)\s+)?(?:creat(?:e|ing|ion)|fil(?:e|ing)|open(?:ing)?|submit(?:ting)?)\s+(?:(?:an?|the|this|any|a\s+new|a\s+github)\s+)?(?:issues?|tickets?|it)\b` +
		`|\b(?:no\s+(?:(?:github|new)\s+)*issues?\s+(?:yet|for\s+now)|(?:create|file|open|submit)\s+(?:it|(?:an?|the)\s+issue)\s+(?:only\s+)?(?:later|after\s+(?:i|we)\s+confirm|once\s+(?:i|we)\s+confirm))\b`,
)

// A reference to "it" or a bare deferral can veto an otherwise direct
// command. In ordinary discussion these phrases can describe the product.
var directDeferralPattern = regexp.MustCompile(
	`(?:^|[，。；！？,;.!?\n（(]|但(?:是)?)\s*(?:先等等|先等一下|先等一等|先缓缓|先不急|先放一放|稍等|暂不|等我确认|让我再想想)` +
		`|(?:^|[，。；！？,;.!?\n（(]|但(?:是)?)\s*(?:暂时|现在|先)?\s*(?:不要|别|不|不用|不必)\s*(?:急着|立即|马上|现在|真的)?\s*(?:创建|新建|提交|建|开单)\s*(?:它|了|吧)?\s*(?:$|[，。；！？,;.!?\n）)]|等我|直到)` +
		`|(?:^|[,;.!?\n(]|\b(?:but|though)\b)\s*(?:(?:but|actually|please|though)[,\s]+)*(?:wait\b|not\s+yet\b|hold\s+off\b|let\s+me\s+(?:think|confirm|check)\b|(?:don['’]?t|do\s+not)\s+(?:create|file|open|submit)\s*(?:$|[,;.!?\n)]|yet\b|until\b|for\s+now\b)|(?:defer|delay|postpone)\s+(?:(?:the|this)\s+)?(?:issue|ticket)\b)`,
)

func creationVeto(text string) bool {
	return creationVetoPattern.MatchString(strings.ToLower(text))
}

func ownerCreationVeto(batch []store.Message, requester string) bool {
	var directSeen bool
	for _, row := range batch {
		if row.SenderOpenID != requester || requester == "" {
			continue
		}
		scope, direct := directScope(strings.TrimSpace(row.Text))
		if direct {
			directSeen = true
		} else {
			scope = row.Text
		}
		if creationVeto(row.Text) || (directSeen && directDeferralPattern.MatchString(strings.ToLower(scope))) {
			return true
		}
	}
	return false
}

func directScope(text string) (string, bool) {
	lower := strings.ToLower(text)
	for _, prefix := range []string{
		"请新建 issue：", "请新建 issue:", "新建 issue：", "请直接创建 issue：", "请创建 issue：",
		"create an issue: ", "create issue: ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return text[len(prefix):], true
		}
	}
	return "", false
}

// Direct creation uses an anchored command with an explicit scope on the
// same line. Quoted commands, code and generic acknowledgements fail closed.
func directCreate(text string) bool {
	text = strings.TrimSpace(text)
	if strings.ContainsAny(text, "\r\n`>「」『』“”\"") || creationVeto(text) {
		return false
	}
	scope, ok := directScope(text)
	return ok && !directDeferralPattern.MatchString(strings.ToLower(scope)) && concreteChange(scope)
}

// The repository-read gate is conservative. Unknown formulations stay in
// conversation so the requester can clarify the requested change.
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

func (s *Service) authorizeSummary(ctx context.Context, in store.Intake, req Request, rows []store.Message, batch []store.Message) summaryAuthority {
	last := batch[len(batch)-1]
	if last.SenderOpenID != in.RequesterOpenID || in.RequesterOpenID == "" {
		return summaryAuthority{}
	}
	var userCount int
	for _, row := range rows {
		if row.Role == RoleUser {
			userCount++
		}
	}
	for _, turn := range req.Turns {
		if turn.MessageID == last.MessageID && (!isRequesterTurn(turn, in.RequesterOpenID) ||
			(req.PendingPreflight && !turn.AfterPreflight)) {
			return summaryAuthority{}
		}
	}
	auth := summaryAuthority{messageID: last.MessageID}
	expectedPrefix := ""
	if req.explicitBranch {
		expectedPrefix = targetBranchScopePrefix(req.BaseBranch)
	}
	repeat := s.repeatSummaryDecision(ctx, in, req, rows, batch)
	if expectedPrefix == "" && in.DuplicateIssueKey == "" && directCreate(last.Text) &&
		((userCount == 1 && len(batch) == 1) || (repeat && userCount == len(batch))) {
		return auth
	}
	for _, turn := range req.Turns {
		if turn.Role == RoleUser && turn.MessageID == last.MessageID && len(turn.Attachments) > 0 {
			return summaryAuthority{}
		}
	}
	decision := decisionText(last.Text)
	switch {
	case scopeConfirmation(last.Text):
		if in.DuplicateIssueKey != "" {
			return summaryAuthority{}
		}
	case decision == "沿用", decision == "沿用已有 issue":
		auth.choice = DupChoiceReuse
		auth.issueNumber = issueNumberFromKey(in.DuplicateIssueKey)
		if auth.issueNumber <= 0 {
			return summaryAuthority{}
		}
	case decision == "新建", decision == "新建 issue":
		auth.choice = DupChoiceNew
	default:
		return summaryAuthority{}
	}
	wantIntent := scopeIntent
	if auth.choice != "" {
		if in.DuplicateIssueKey == "" {
			return summaryAuthority{}
		}
		wantIntent = duplicateIntent
	}
	firstDecision := last
	if repeat {
		firstDecision = batch[0]
	}
	// Choose only the latest public assistant response before the decision.
	// Intervening user turns make that snapshot stale unless they form a
	// verified sequence of repeats of a timed-out decision. The receipt
	// supplies both bounds: admission position and sender-side time.
	receiptPositions := make(map[string]int)
	lastPosition := -1
	for i, row := range rows {
		if row.MessageID == firstDecision.MessageID {
			lastPosition = i
			break
		}
		if row.Role == RoleAssistant && row.Intent == store.IntakeScopeReceiptIntent && row.Handled {
			receiptPositions[row.MessageID] = i
		}
	}
	for i := lastPosition - 1; i >= 0; i-- {
		row := rows[i]
		if row.Role == RoleAssistant && (row.Intent == store.IntakeScopeReceiptIntent || row.Intent == store.PreflightReceiptIntent) {
			continue
		}
		if row.Role != RoleAssistant || row.Intent != wantIntent {
			break
		}
		if expectedPrefix != "" && !strings.HasPrefix(row.Text, expectedPrefix) {
			break
		}
		through, ok := strings.CutPrefix(row.MessageID, "assistant:")
		if !ok {
			break
		}
		for j := i - 1; j >= 0; j-- {
			if rows[j].Role == RoleUser {
				if rows[j].MessageID != through {
					return summaryAuthority{}
				}
				break
			}
		}
		key := "notice:intake:" + in.ID + ":scope:" + through
		receipt, ok := receiptPositions[store.IntakeScopeReceiptMessageID(key)]
		if !ok || !sentAfterReceipt(firstDecision, rows[receipt].CreatedAt.UnixMilli()) ||
			!sentAfterReceipt(last, rows[receipt].CreatedAt.UnixMilli()) {
			break
		}
		item, err := s.be.OutboxItem(ctx, key)
		if err != nil && !errors.Is(err, store.ErrNotFound) && ctx.Err() == nil {
			slog.Warn("could not read intake confirmation delivery", "intake", in.ID, "phase", "需求确认",
				"error", ghDiagnostic(err.Error()))
		}
		var payload store.OutboundPayload
		if err == nil && item.Status == store.OutboxSent && strings.TrimSpace(item.MessageID) != "" &&
			item.Bot == in.Bot && item.ChatID == in.ChatID &&
			json.Unmarshal(item.Payload, &payload) == nil && payload.IntakeCard == nil &&
			payload.ReplyTo == in.RootMessageID && payload.Text == row.Text {
			return auth
		}
		break
	}
	return summaryAuthority{}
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

func (s *Service) recordScopeReply(ctx context.Context, in *store.Intake, text, through, intent string) {
	if _, err := s.be.AddMessage(ctx, store.Message{
		IntakeID: in.ID, MessageID: "assistant:" + through, Role: RoleAssistant,
		Text: text, Intent: intent, CreatedAt: time.Now(),
	}); err != nil {
		s.finishIntakeCard(ctx, in, through, "scope-record", "需求确认回复未记录（"+ghDiagnostic(err.Error())+"），点点会重试。")
		s.deferFailure(in.ID)
		return
	}
	s.deliverScopeReply(ctx, in, through, text)
}

func (s *Service) deliverScopeReply(ctx context.Context, in *store.Intake, through, text string) {
	if err := s.enqueueNotice(ctx, in, "scope:"+through, text, in.RootMessageID); err != nil {
		cause := ghDiagnostic(err.Error())
		if ctx.Err() == nil {
			slog.Warn("could not enqueue intake scope reply", "intake", in.ID, "phase", "需求确认", "error", cause)
		}
		s.analysisFailure(ctx, in, through, "需求确认回复未排入发送队列（"+cause+"），点点会重试。")
		return
	}
	if err := s.be.MarkMessagesHandled(ctx, in.ID, through); err != nil {
		s.deferFailure(in.ID)
		return
	}
	s.finishIntakeCard(ctx, in, through, "scope", "")
	s.clearFailure(in.ID)
}

func (s *Service) replayScopeReply(ctx context.Context, in *store.Intake, rows, batch []store.Message) bool {
	for _, row := range rows {
		if row.Role != RoleAssistant || (row.Intent != scopeIntent && row.Intent != duplicateIntent) {
			continue
		}
		for _, user := range batch {
			if row.MessageID == "assistant:"+user.MessageID {
				s.deliverScopeReply(ctx, in, user.MessageID, row.Text)
				return true
			}
		}
	}
	return false
}
