package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// ErrIntakeCardRejected allows the bridge to preserve the final text reply
// when Feishu definitively rejects a card write.
var ErrIntakeCardRejected = errors.New("Feishu rejected the intake card")

type IntakeCardContent struct {
	Summary, Timeline         []string
	Result, IssueURL          string
	Finished, WaitingForInput bool
	// Phase selects the card header from the closed set below. Empty or
	// unknown values keep the legacy defaults, so a title/template pair can
	// never be customized freely by callers.
	Phase string
}

// Card lifecycle phases. Each known phase fixes both the header title and
// the Feishu card template color together; there is no free-form override.
const (
	CardPhaseIntake       = "intake"
	CardPhaseRunning      = "running"
	CardPhaseReviewing    = "reviewing"
	CardPhaseMerging      = "merging"
	CardPhaseNeedsInput   = "needs_input"
	CardPhaseReadyToMerge = "ready_to_merge"
	CardPhaseReconcile    = "reconcile"
	CardPhaseMerged       = "merged"
	CardPhaseCancelled    = "cancelled"
)

// intakeCardHeader resolves the header title and template for a card. Known
// phases map to their fixed title/template pair; empty or unknown phases fall
// back to the legacy defaults, where a finished card turns grey and a legacy
// WaitingForInput card keeps the 等待补充信息 title under the grey template.
func intakeCardHeader(card IntakeCardContent) (title, template string) {
	switch card.Phase {
	case CardPhaseIntake:
		return "点点正在分析需求", "blue"
	case CardPhaseRunning:
		return "点点正在开发中", "blue"
	case CardPhaseReviewing:
		return "点点正在审查代码", "indigo"
	case CardPhaseMerging:
		return "点点正在合并 PR", "wathet"
	case CardPhaseNeedsInput:
		return "等待补充信息", "orange"
	case CardPhaseReadyToMerge:
		return "等待合并审批", "orange"
	case CardPhaseReconcile:
		return "需要人工核对", "red"
	case CardPhaseMerged:
		return "已完成并合并", "green"
	case CardPhaseCancelled:
		return "本轮处理结束", "grey"
	default:
		if card.Finished {
			if card.WaitingForInput {
				return "等待补充信息", "grey"
			}
			return "本轮处理结束", "grey"
		}
		return "点点正在处理", "blue"
	}
}

func intakeCardJSON(card IntakeCardContent) string {
	plain := func(text string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": text}
	}
	progress := map[string]any{
		"tag": "collapsible_panel", "expanded": !card.Finished,
		"background_color": "grey", "padding": "8px",
		"header": map[string]any{"title": plain("处理过程")},
		"elements": []any{map[string]any{
			"tag": "div", "text": plain(strings.Join(card.Timeline, "\n")),
		}},
	}
	title, color := intakeCardHeader(card)
	elements := make([]any, 0, 4)
	if len(card.Summary) > 0 {
		elements = append(elements, map[string]any{"tag": "div", "text": plain(strings.Join(card.Summary, "\n"))})
	}
	elements = append(elements, progress)
	if card.Finished {
		result := card.Result
		if card.IssueURL != "" {
			result = strings.Trim(strings.ReplaceAll(result, card.IssueURL, ""), " ：:\n")
		}
		if result != "" && result != title {
			resultBlock := map[string]any{"tag": "div", "text": plain(clipOutgoing(result, 0))}
			elements = append([]any{resultBlock}, elements...)
		}
		if card.IssueURL != "" {
			elements = append([]any{map[string]any{"tag": "markdown", "content": "[查看 Issue](" + card.IssueURL + ")"}}, elements...)
		}
	}
	data, _ := json.Marshal(map[string]any{
		"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"header": map[string]any{"title": plain(title), "template": color},
		"body":   map[string]any{"elements": elements},
	})
	return string(data)
}

func intakeCardAPIError(op string, status, code int) error {
	if status == 400 || status == 403 || status == 404 || code == 230001 || code == 230099 || code == 99991672 {
		return fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrIntakeCardRejected, status, code)
	}
	return fmt.Errorf("%s: status=%d code=%d", op, status, code)
}

// ReplyIntakeCard creates one shared card inside the original topic.
func (c *Client) ReplyIntakeCard(ctx context.Context, root, key string, card IntakeCardContent) (SentMessage, error) {
	const op = "feishu reply intake card"
	if !validMessageID(root) || key == "" {
		return SentMessage{}, fmt.Errorf("%s: invalid topic or idempotency key", op)
	}
	req := larkim.NewReplyMessageReqBuilder().MessageId(root).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType("interactive").
			Content(intakeCardJSON(card)).ReplyInThread(true).
			Uuid(idempotencyUUID(key)).Build()).Build()
	resp, err := c.api.Message.Reply(ctx, req)
	if err != nil || resp == nil || resp.ApiResp == nil {
		return SentMessage{}, fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp.StatusCode != 200 {
		return SentMessage{}, intakeCardAPIError(op, resp.ApiResp.StatusCode, resp.Code)
	}
	if resp.Data == nil || !validMessageID(ptrStr(resp.Data.MessageId)) {
		return SentMessage{}, fmt.Errorf("%s: missing card message id", op)
	}
	return SentMessage{MessageID: ptrStr(resp.Data.MessageId)}, nil
}

// UpdateIntakeCard replaces the content of that same message. A finished
// state folds the timeline and puts the answer or Issue link outside it.
func (c *Client) UpdateIntakeCard(ctx context.Context, messageID string, card IntakeCardContent) error {
	const op = "feishu update intake card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	req := larkim.NewPatchMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(intakeCardJSON(card)).Build()).Build()
	resp, err := c.api.Message.Patch(ctx, req)
	if err != nil || resp == nil || resp.ApiResp == nil {
		return fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp.StatusCode != 200 {
		return intakeCardAPIError(op, resp.ApiResp.StatusCode, resp.Code)
	}
	return nil
}
