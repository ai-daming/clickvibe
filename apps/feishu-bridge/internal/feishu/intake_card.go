package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
// acknowledgement contract. Ordinary intake creation/updates keep using the
// SDK-backed ReplyIntakeCard/UpdateIntakeCard paths.
func (c *Client) PatchExecutionCard(ctx context.Context, messageID string, card IntakeCardContent) error {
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
	res, err := c.exchange(ctx, op, http.MethodPatch, path, payload)
	if err != nil {
		return err
	}
	return executionCardPatchCheck(op, res)
}

// cardReadEnvelope decodes only the code and raw data of one GET
// /im/v1/messages/{message_id} envelope, so the numeric Feishu code survives
// failures even when the payload itself is unusable.
type cardReadEnvelope struct {
	Code *int            `json:"code"`
	Data json.RawMessage `json:"data"`
}

func decodeCardRead(body []byte) (cardReadEnvelope, bool) {
	var env cardReadEnvelope
	if json.Unmarshal(body, &env) != nil {
		return cardReadEnvelope{}, false
	}
	return env, true
}

// cardReadItem is one message item of a read response.
type cardReadItem struct {
	MessageID *string `json:"message_id"`
	MsgType   *string `json:"msg_type"`
	Deleted   *bool   `json:"deleted"`
	Body      *struct {
		Content *string `json:"content"`
	} `json:"body"`
}

// decodeCardItems strictly decodes the data payload of a code=0 read; a
// wrong-typed field leaves the read inconclusive (nil, false).
func decodeCardItems(data []byte) ([]cardReadItem, bool) {
	var payload struct {
		Items []cardReadItem `json:"items"`
	}
	if json.Unmarshal(data, &payload) != nil {
		return nil, false
	}
	return payload.Items, true
}

// cardReadSchema probes the top-level "schema" of returned card content.
// With card_msg_content_type=user_card_content the API returns the raw card
// JSON as sent; the default response is a lossy transformed structure, so a
// missing schema (ours is always "2.0") fails the read closed instead of
// concluding a false mismatch.
func cardReadSchema(content []byte) (string, bool) {
	var probe struct {
		Schema *string `json:"schema"`
	}
	if json.Unmarshal(content, &probe) != nil || probe.Schema == nil {
		return "", false
	}
	return *probe.Schema, true
}

// executionCardContentEqual reports full-document JSON equality ignoring
// whitespace and key order, via canonical re-encoding. Never equal on
// invalid JSON or any nested difference (not even a title-only match).
func executionCardContentEqual(sent, got []byte) bool {
	sc, ok := canonicalJSON(sent)
	if !ok {
		return false
	}
	gc, ok := canonicalJSON(got)
	if !ok {
		return false
	}
	return bytes.Equal(sc, gc)
}

// canonicalJSON re-encodes a JSON document with sorted object keys and no
// whitespace. Numbers are preserved as json.Number literals (UseNumber), so
// distinct large integers can never round to the same float64 and falsely
// match.
func canonicalJSON(doc []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v, extra any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false // trailing garbage is not a document
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	return out, true
}

// ExecutionCardMatches reports whether the stored card at messageID already
// equals the given execution-progress card. Strictly read-only (never a
// PATCH): one GET with card_msg_content_type=user_card_content, exactly one
// item whose message_id is the requested message and whose interactive
// body.content is the raw 2.0 card JSON, semantically equal (whitespace and
// key order ignored). (true,nil) matches; (false,nil) definitively differs
// (including a deleted message); (false,err) is inconclusive — transport,
// non-200/nonzero code, malformed/oversized/truncated, wrong item/message/
// msg_type, missing content, or the documented default lossy representation
// (fail closed via cardReadSchema). Never infer a mismatch from an error.
func (c *Client) ExecutionCardMatches(ctx context.Context, messageID string, card IntakeCardContent) (bool, error) {
	const op = "feishu read execution card"
	if !validMessageID(messageID) {
		return false, fmt.Errorf("%s: invalid card message id", op)
	}
	// user_card_content asks for the raw card JSON as sent; the default
	// response shape is a lossy transformed structure, failed closed below.
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID) +
		"?card_msg_content_type=user_card_content"
	res, err := c.exchange(ctx, op, http.MethodGet, path, nil)
	if err != nil {
		return false, err
	}
	env, ok := decodeCardRead(res.body)
	code := "unknown"
	if ok && env.Code != nil {
		code = fmt.Sprint(*env.Code)
	}
	if res.status != http.StatusOK || res.truncated || !ok || env.Code == nil || *env.Code != 0 || env.Data == nil {
		return false, fmt.Errorf("%s: inconclusive card read status=%d code=%s", op, res.status, code)
	}
	items, ok := decodeCardItems(env.Data)
	if !ok {
		return false, fmt.Errorf("%s: inconclusive card read status=%d code=%s", op, res.status, code)
	}
	if len(items) != 1 {
		return false, fmt.Errorf("%s: inconclusive card read: %d items", op, len(items))
	}
	item := items[0]
	if item.MessageID == nil || *item.MessageID != messageID {
		return false, fmt.Errorf("%s: inconclusive card read: response does not match requested message", op)
	}
	if item.MsgType == nil || *item.MsgType != "interactive" {
		return false, fmt.Errorf("%s: inconclusive card read: response is not an interactive message", op)
	}
	if item.Deleted != nil && *item.Deleted {
		return false, nil // recalled message: definitively gone
	}
	if item.Body == nil || item.Body.Content == nil || *item.Body.Content == "" {
		return false, fmt.Errorf("%s: inconclusive card read: response carries no card content", op)
	}
	got := []byte(*item.Body.Content)
	if schema, ok := cardReadSchema(got); !ok || schema != "2.0" {
		return false, fmt.Errorf("%s: inconclusive card read: response content is not the raw 2.0 card JSON", op)
	}
	return executionCardContentEqual([]byte(intakeCardJSON(card)), got), nil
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
