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

func intakeCardJSON(timeline []string, result, issueURL string, finished bool) string {
	plain := func(text string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": text}
	}
	progress := map[string]any{
		"tag": "collapsible_panel", "expanded": !finished,
		"background_color": "grey", "padding": "8px",
		"header": map[string]any{"title": plain("处理过程")},
		"elements": []any{map[string]any{
			"tag": "div", "text": plain(strings.Join(timeline, "\n")),
		}},
	}
	title, color := "点点正在处理", "blue"
	elements := []any{progress}
	if finished {
		title, color = "本轮处理结束", "grey"
		if result != "" {
			if issueURL != "" {
				result = strings.Trim(strings.ReplaceAll(result, issueURL, ""), " ：:\n")
			}
			resultBlock := map[string]any{"tag": "div", "text": plain(clipOutgoing(result, 0))}
			elements = append([]any{resultBlock}, elements...)
		}
		if issueURL != "" {
			elements = append([]any{map[string]any{"tag": "markdown", "content": "[查看 Issue](" + issueURL + ")"}}, elements...)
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
func (c *Client) ReplyIntakeCard(ctx context.Context, root, key string, timeline []string) (SentMessage, error) {
	const op = "feishu reply intake card"
	if !validMessageID(root) || key == "" {
		return SentMessage{}, fmt.Errorf("%s: invalid topic or idempotency key", op)
	}
	req := larkim.NewReplyMessageReqBuilder().MessageId(root).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType("interactive").
			Content(intakeCardJSON(timeline, "", "", false)).ReplyInThread(true).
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
func (c *Client) UpdateIntakeCard(ctx context.Context, messageID string, timeline []string, result, issueURL string, finished bool) error {
	const op = "feishu update intake card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	req := larkim.NewPatchMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(intakeCardJSON(timeline, result, issueURL, finished)).Build()).Build()
	resp, err := c.api.Message.Patch(ctx, req)
	if err != nil || resp == nil || resp.ApiResp == nil {
		return fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp.StatusCode != 200 {
		return intakeCardAPIError(op, resp.ApiResp.StatusCode, resp.Code)
	}
	return nil
}
