package intake

import (
	"context"
	"encoding/json"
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

// Direct creation uses an anchored command with an explicit scope on the
// same line. Quoted commands, code and generic acknowledgements fail closed.
func directCreate(text string) bool {
	text = strings.TrimSpace(text)
	lower := strings.ToLower(text)
	for _, denied := range []string{"不要建单", "别建单", "不建单", "不要新建", "别新建", "暂不", "先等等", "don't create", "do not create", "not create", "without creating"} {
		if strings.Contains(lower, denied) {
			return false
		}
	}
	if strings.ContainsAny(text, "\r\n`>「」『』“”\"") {
		return false
	}
	for _, prefix := range []string{
		"请新建 issue：", "请新建 issue:", "新建 issue：", "请直接创建 issue：", "请创建 issue：",
		"create an issue: ", "create issue: ",
	} {
		if strings.HasPrefix(strings.ToLower(text), prefix) {
			return concreteChange(text[len(prefix):])
		}
	}
	return false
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
	if in.DuplicateIssueKey == "" && directCreate(last.Text) && userCount == 1 && len(batch) == 1 {
		return auth
	}
	for _, turn := range req.Turns {
		if turn.Role == RoleUser && turn.MessageID == last.MessageID && len(turn.Attachments) > 0 {
			return summaryAuthority{}
		}
	}
	switch decisionText(last.Text) {
	case confirmIssueText, "确认创建 issue", "就按这个范围建单", "按这个范围新建 issue", "confirm issue creation":
		if in.DuplicateIssueKey != "" {
			return summaryAuthority{}
		}
	case "沿用", "沿用已有 issue":
		auth.choice = DupChoiceReuse
		auth.issueNumber = issueNumberFromKey(in.DuplicateIssueKey)
		if auth.issueNumber <= 0 {
			return summaryAuthority{}
		}
	case "新建", "新建 issue":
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
	// Choose only the latest public assistant response before the decision.
	// Every intervening user turn (including a file-only supplement) makes
	// that earlier snapshot stale. The receipt supplies both independent
	// bounds: admission position and sender-side time.
	receiptPositions := make(map[string]int)
	lastPosition := -1
	for i, row := range rows {
		if row.MessageID == last.MessageID {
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
		if !ok || !sentAfterReceipt(last, rows[receipt].CreatedAt.UnixMilli()) {
			break
		}
		item, err := s.be.OutboxItem(ctx, key)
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
		s.analysisFailure(ctx, in, through, "需求确认回复未排入发送队列（"+ghDiagnostic(err.Error())+"），点点会重试。")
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
