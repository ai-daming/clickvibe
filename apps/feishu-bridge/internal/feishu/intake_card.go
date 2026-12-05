package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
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

// intakeCardCreateAck classifies one bounded create result. Success is
// exactly HTTP 200 with an explicitly parsed code=0 and a valid card message
// id. Definite refusals (400/403/404, or known card-refusal codes at HTTP 200)
// wrap ErrIntakeCardRejected. Every malformed or
// ambiguous reply — non-JSON bodies, 5xx, missing/wrong-typed/truncated
// code, missing receipt — stays a bounded "create not confirmed" failure
// keeping the HTTP status and semantic code when plainly available, never
// echoing body bytes, URLs or credentials (the row's stable UUID reconciles
// a later retry; nothing is replayed here). The cached credential is
// dropped only when this exact sent token was explicitly refused at 200.
func (c *Client) intakeCardCreateAck(op string, res exchangeResult) (SentMessage, error) {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	code := "unknown"
	if probeOK && probeCode != nil {
		code = fmt.Sprint(*probeCode)
	}
	rejected := func() error {
		return fmt.Errorf("%s: %w (status=%d code=%s)", op, ErrIntakeCardRejected, res.status, code)
	}
	notConfirmed := func() error {
		if !res.truncated && !probeOK && !json.Valid(res.body) {
			return fmt.Errorf("%s: create not confirmed status=%d code=%s: non-json reply", op, res.status, code)
		}
		return fmt.Errorf("%s: create not confirmed status=%d code=%s", op, res.status, code)
	}
	if res.status == http.StatusOK && probeOK && probeCode != nil && authInvalidCode(*probeCode) {
		c.tokens.invalidateIf(res.usedToken)
	}
	if intakeCardRejectedStatus(res.status) {
		return SentMessage{}, rejected()
	}
	if res.status != http.StatusOK || !probeOK || probeCode == nil {
		return SentMessage{}, notConfirmed()
	}
	if *probeCode != 0 {
		if intakeCardRejectedCode(*probeCode) {
			return SentMessage{}, rejected()
		}
		return SentMessage{}, notConfirmed()
	}
	var ack struct {
		Data *struct {
			MessageID *string `json:"message_id"`
		} `json:"data"`
	}
	if res.truncated || json.Unmarshal(res.body, &ack) != nil || ack.Data == nil ||
		ack.Data.MessageID == nil || !validMessageID(*ack.Data.MessageID) {
		return SentMessage{}, fmt.Errorf("%s: missing card message id status=%d code=%s", op, res.status, code)
	}
	return SentMessage{MessageID: *ack.Data.MessageID}, nil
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

// PatchExecutionCard updates an execution-progress card, and (as the one
// common strict card-update path) any other card content, with exactly one
// HTTP PATCH (no replay, no redirects); see executionCardPatchCheck for the
// acknowledgement contract. beforeDispatch is the caller's write gate: it
// runs after transport, tenant auth and request preparation, immediately
// before the write is sent (the app acquires its durable dispatch marker
// there); a gate failure returns without sending any PATCH, and no failed
// write is ever retried. The PATCH shares the ReplyIntakeCard tenant
// credential, so a normal cold-start create → PATCH sequence of one client
// authenticates exactly once. Ordinary text sends and SDK reactions keep
// using the same cache-disabled SDK service and the shared credential.
func (c *Client) PatchExecutionCard(ctx context.Context, messageID string, card IntakeCardContent, beforeDispatch func(context.Context) error) error {
	const op = "feishu patch execution card"
	return c.patchCard(ctx, op, messageID, card, beforeDispatch)
}

// patchCard is the single strict card-update path shared by every card
// update: exactly one HTTP PATCH through the exchange machinery (no SDK
// retry loop, no redirect following), classified by executionCardPatchCheck.
// There is deliberately no SDK PATCH path for card updates.
func (c *Client) patchCard(ctx context.Context, op, messageID string, card IntakeCardContent, beforeDispatch func(context.Context) error) error {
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

// ReplyIntakeCard creates one shared card inside the original topic with
// exactly one HTTP request over the shared one-shot exchange (no SDK retry
// loop, no redirect following): the same per-Client tenant credential is
// acquired first (a failed predispatch auth fetch sends nothing) and the
// reply carries the stable idempotency UUID from the row key, so Feishu's
// UUID deduplication reconciles a later retry of an ambiguous create. See
// intakeCardCreateAck for the acknowledgement contract.
func (c *Client) ReplyIntakeCard(ctx context.Context, root, key string, card IntakeCardContent) (SentMessage, error) {
	const op = "feishu reply intake card"
	if !validMessageID(root) || key == "" {
		return SentMessage{}, fmt.Errorf("%s: invalid topic or idempotency key", op)
	}
	payload, err := json.Marshal(map[string]any{
		"msg_type": "interactive", "content": intakeCardJSON(card),
		"reply_in_thread": true, "uuid": idempotencyUUID(key),
	})
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: encode card content", op)
	}
	// root is format-validated above; the escape is belt-and-braces so the
	// segment can never change URL structure.
	path := "/open-apis/im/v1/messages/" + url.PathEscape(root) + "/reply"
	res, err := c.exchange(ctx, op, http.MethodPost, path, payload, nil)
	if err != nil {
		return SentMessage{}, err
	}
	return c.intakeCardCreateAck(op, res)
}

// UpdateIntakeCard replaces the content of that same message. A finished
// state folds the timeline and puts the answer or Issue link outside it.
// Convenience wrapper for the ordinary (non-execution) card update: it
// delegates to the one strict predispatch-gated PATCH path with no gate —
// there is deliberately no SDK PATCH path for card updates. Callers that
// hold a durable dispatch marker (the app layer) call PatchExecutionCard
// directly and supply the gate.
func (c *Client) UpdateIntakeCard(ctx context.Context, messageID string, card IntakeCardContent) error {
	const op = "feishu update intake card"
	return c.patchCard(ctx, op, messageID, card, nil)
}
