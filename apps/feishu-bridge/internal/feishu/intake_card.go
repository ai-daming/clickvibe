package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// ErrIntakeCardRejected allows the bridge to preserve the final text reply
// when Feishu definitively rejects a card write.
var ErrIntakeCardRejected = errors.New("Feishu rejected the intake card")

type IntakeCardContent struct {
	Summary, Timeline         []string
	Result, IssueURL          string
	Finished, WaitingForInput bool
	// Phase picks the header in intakeCardHeader's closed set; empty or
	// unknown values keep the legacy defaults.
	Phase string
}

// legacyFinishedTitle is the title a finished card had before phases; body
// result dedup keeps keying on it (see intakeCardJSON).
func legacyFinishedTitle(waiting bool) string {
	if waiting {
		return "等待补充信息"
	}
	return "本轮处理结束"
}

// intakeCardHeader resolves the header title and template together from the
// closed phase set; empty or unknown phases use the legacy defaults.
func intakeCardHeader(card IntakeCardContent) (title, template string) {
	switch card.Phase {
	case "intake":
		return "点点正在分析需求", "blue"
	case "running":
		return "点点正在开发中", "blue"
	case "reviewing":
		return "点点正在审查代码", "indigo"
	case "merging":
		return "点点正在合并 PR", "wathet"
	case "needs_input":
		return "等待补充信息", "orange"
	case "ready_to_merge":
		return "等待合并审批", "orange"
	case "reconcile":
		return "需要人工核对", "red"
	case "merged":
		return "已完成并合并", "green"
	case "cancelled":
		return "本轮处理结束", "grey"
	default:
		if card.Finished {
			return legacyFinishedTitle(card.WaitingForInput), "grey"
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
		// Dedup keys on the legacy finished title, not the phase header, so
		// body layout stays identical to the pre-phase renderer.
		if result != "" && result != legacyFinishedTitle(card.WaitingForInput) {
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

// intakeCardRejectedStatus reports the HTTP statuses under which Feishu has
// definitively processed and refused an intake-card write (client errors: a
// bad request, missing permission, or an unknown message). 5xx statuses are
// deliberately absent: the outcome is ambiguous there.
func intakeCardRejectedStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// intakeCardRejectedCode reports the Feishu semantic codes that definitively
// refuse an intake-card write. Any other explicit nonzero code stays a plain
// bounded failure — never ErrIntakeCardRejected.
func intakeCardRejectedCode(code int) bool {
	switch code {
	case 230001, 230099, 99991672:
		return true
	}
	return false
}

func intakeCardAPIError(op string, status, code int) error {
	if intakeCardRejectedStatus(status) || intakeCardRejectedCode(code) {
		return fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrIntakeCardRejected, status, code)
	}
	return fmt.Errorf("%s: status=%d code=%d", op, status, code)
}

// executionCardPatchCheck classifies one execution-progress PATCH response
// from a single probeSemanticCode pass. Success is exactly HTTP 200 with an
// explicitly parsed code=0; known 200 semantic refusals wrap
// ErrIntakeCardRejected, as do definite 400/403/404 refusals. 5xx (and any
// other) statuses stay ambiguous regardless of the body code — the card
// state is unknown and never reported as a rejection. Raw bytes are never
// echoed.
func executionCardPatchCheck(op string, res exchangeResult) error {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	code := "unknown"
	if probeOK && probeCode != nil {
		code = fmt.Sprint(*probeCode)
	}
	rejected := func(status int) error {
		return fmt.Errorf("%s: %w (status=%d code=%s)", op, ErrIntakeCardRejected, status, code)
	}
	notConfirmed := func(status int) error {
		return fmt.Errorf("%s: patch not confirmed status=%d code=%s", op, status, code)
	}
	if intakeCardRejectedStatus(res.status) {
		return rejected(res.status)
	}
	if res.status != http.StatusOK || !probeOK || probeCode == nil {
		// 5xx and unknown-code responses stay ambiguous whatever the body
		// contained; only an explicit code can speak at HTTP 200.
		return notConfirmed(res.status)
	}
	if *probeCode == 0 {
		return nil
	}
	if intakeCardRejectedCode(*probeCode) {
		return rejected(res.status)
	}
	return notConfirmed(res.status)
}

// PatchExecutionCard updates the execution-progress card with exactly one
// HTTP PATCH (no replay, no redirects); see executionCardPatchCheck for the
// acknowledgement contract. beforeDispatch is the caller's write gate: it
// runs after transport, tenant auth and request preparation, immediately
// before the write is sent (the app acquires its durable dispatch marker
// there); a gate failure returns without sending any PATCH, and no failed
// write is ever retried. The PATCH shares the ReplyIntakeCard tenant
// credential, so a normal cold-start create → PATCH sequence of one client
// authenticates exactly once. Ordinary text sends and SDK reactions keep
// using the SDK-backed service and the SDK's own token cache.
func (c *Client) PatchExecutionCard(ctx context.Context, messageID string, card IntakeCardContent, beforeDispatch func(context.Context) error) error {
	const op = "feishu patch execution card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	payload, err := json.Marshal(map[string]any{"content": intakeCardJSON(card)})
	if err != nil {
		return fmt.Errorf("%s: encode card content", op)
	}
	// messageID is format-validated above; the escape is belt-and-braces so
	// the segment can never change URL structure.
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	res, err := c.exchange(ctx, op, http.MethodPatch, path, payload, beforeDispatch)
	if err != nil {
		return err
	}
	// An explicit auth-invalid code at HTTP 200 means Feishu refused exactly
	// the credential this PATCH sent without processing the write: drop the
	// cache entry only if it is still that credential, so the next
	// independent call refreshes. 5xx (and any ambiguous body) never
	// invalidates, and the write is never retried here.
	if res.status == http.StatusOK {
		if code, ok := probeSemanticCode(res.body, res.truncated); ok && code != nil && authInvalidCode(*code) {
			c.tokens.invalidateIf(res.usedToken)
		}
	}
	return executionCardPatchCheck(op, res)
}

// ReplyIntakeCard creates one shared card inside the original topic. Like
// every card write it acquires the shared strict-write tenant credential
// first (a failed predispatch auth fetch keeps the bounded, redacted token
// cause and sends nothing) and passes it explicitly via
// larkcore.WithTenantAccessToken on the token-cache-disabled card service,
// so a create → update/PATCH sequence of one client authenticates exactly
// once and the SDK can never auto-replay a card write on a token-invalid
// semantic code. Such a reply drops the cached credential only if it is
// still the one refused; the failed create is never retried.
func (c *Client) ReplyIntakeCard(ctx context.Context, root, key string, card IntakeCardContent) (SentMessage, error) {
	const op = "feishu reply intake card"
	if !validMessageID(root) || key == "" {
		return SentMessage{}, fmt.Errorf("%s: invalid topic or idempotency key", op)
	}
	req := larkim.NewReplyMessageReqBuilder().MessageId(root).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType("interactive").
			Content(intakeCardJSON(card)).ReplyInThread(true).
			Uuid(idempotencyUUID(key)).Build()).Build()
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return SentMessage{}, fmt.Errorf("%s: %w", op, err)
	}
	resp, err := c.cardAPI.Message.Reply(ctx, req, larkcore.WithTenantAccessToken(token))
	if err != nil || resp == nil || resp.ApiResp == nil {
		return SentMessage{}, fmt.Errorf("%s: transport error", op)
	}
	if resp.ApiResp.StatusCode == http.StatusOK && authInvalidCode(resp.Code) {
		c.tokens.invalidateIf(token)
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
// state folds the timeline and puts the answer or Issue link outside it. It
// shares the ReplyIntakeCard/PatchExecutionCard credential and card service,
// so an ordinary intake create → update sequence also authenticates exactly
// once; invalid-token handling matches ReplyIntakeCard.
func (c *Client) UpdateIntakeCard(ctx context.Context, messageID string, card IntakeCardContent) error {
	const op = "feishu update intake card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	req := larkim.NewPatchMessageReqBuilder().MessageId(messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().Content(intakeCardJSON(card)).Build()).Build()
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return fmt.Errorf("%s: %w", op, err)
	}
	resp, err := c.cardAPI.Message.Patch(ctx, req, larkcore.WithTenantAccessToken(token))
	if err != nil || resp == nil || resp.ApiResp == nil {
		return fmt.Errorf("%s: transport error", op)
	}
	if resp.ApiResp.StatusCode == http.StatusOK && authInvalidCode(resp.Code) {
		c.tokens.invalidateIf(token)
	}
	if !resp.Success() || resp.ApiResp.StatusCode != 200 {
		return intakeCardAPIError(op, resp.ApiResp.StatusCode, resp.Code)
	}
	return nil
}
