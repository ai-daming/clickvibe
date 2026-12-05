package feishu

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrAttentionCardRefused identifies a definite rejection of the card
// request. A text reply can use the original topic with its own UUID.
var ErrAttentionCardRefused = errors.New("Feishu rejected the attention card")

// AttentionReplyThrottled reports a confirmed refusal before message delivery.
// Delay is the minimum wait before a later outbox pass can send the same reply.
type AttentionReplyThrottled struct {
	Delay        time.Duration
	status, code int
}

func (e *AttentionReplyThrottled) Error() string {
	return fmt.Sprintf("feishu attention reply throttled status=%d code=%d", e.status, e.code)
}

func attentionThrottleDelay(header string) time.Duration {
	const (
		defaultDelay = 2 * time.Second
		maxDelay     = time.Duration(1<<63 - 1)
	)
	header = strings.TrimSpace(header)
	if strings.Trim(header, "0123456789") != "" {
		return defaultDelay
	}
	seconds, err := strconv.ParseUint(header, 10, 64)
	switch {
	case errors.Is(err, strconv.ErrRange), seconds > uint64(maxDelay/time.Second):
		// The store will expire the row before this delay can elapse.
		return maxDelay
	case err != nil || seconds == 0:
		return defaultDelay
	default:
		return time.Duration(seconds) * time.Second
	}
}

// ReplyAttentionText sends the bounded fallback through the same gated
// exchange and acknowledgement rules as the attention card.
func (c *Client) ReplyAttentionText(ctx context.Context, root, key, text string, mentionOpenIDs []string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	const op = "feishu reply attention text"
	content, err := json.Marshal(map[string]string{"text": textWithMentions(text, mentionOpenIDs)})
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: encode content", op)
	}
	return c.replyAttention(ctx, op, root, key, "text", string(content), beforeDispatch)
}

// SendAttentionText creates a new topic root carrying the bounded fallback
// text: the create-path counterpart of ReplyAttentionText for issues that
// have no topic yet. Same gated one-POST exchange and acknowledgement
// classification; the receipt's message_id is the new root itself.
func (c *Client) SendAttentionText(ctx context.Context, chatID, key, text string, mentionOpenIDs []string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	const op = "feishu send attention text"
	content, err := json.Marshal(map[string]string{"text": textWithMentions(text, mentionOpenIDs)})
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: encode content", op)
	}
	return c.sendAttention(ctx, op, chatID, key, "text", string(content), beforeDispatch)
}

func (c *Client) replyAttention(ctx context.Context, op, root, key, msgType, content string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	res, err := c.exchangeThreadReply(ctx, op, root, key, msgType, content, beforeDispatch)
	if err != nil {
		return SentMessage{}, err
	}
	return c.attentionReplyAck(op, res, msgType == "interactive")
}

// sendAttention is the create-path counterpart of replyAttention: one strict
// gated POST on the root create endpoint, classified by the same shared
// attention acknowledgement rules (throttles, card refusals, receipts).
func (c *Client) sendAttention(ctx context.Context, op, chatID, key, msgType, content string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	res, err := c.exchangeThreadCreate(ctx, op, chatID, key, msgType, content, beforeDispatch)
	if err != nil {
		return SentMessage{}, err
	}
	return c.attentionReplyAck(op, res, msgType == "interactive")
}

func (c *Client) attentionReplyAck(op string, res exchangeResult, card bool) (SentMessage, error) {
	// Require a complete envelope with one explicit code before releasing
	// any journal. Strict decoding rejects duplicate keys, and the receipt
	// is decoded separately only when the status and code indicate success.
	var ack struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if res.truncated || jsonv2.Unmarshal(res.body, &ack) != nil || ack.Code == nil {
		return SentMessage{}, fmt.Errorf("%s: reply not confirmed status=%d code=unknown", op, res.status)
	}

	code := *ack.Code
	switch {
	case res.status == http.StatusBadRequest && code == 230020,
		(res.status == http.StatusTooManyRequests || res.status == http.StatusBadRequest) && code == 99991400:
		return SentMessage{}, &AttentionReplyThrottled{Delay: attentionThrottleDelay(res.rateLimitReset), status: res.status, code: code}
	case res.status == http.StatusOK && authInvalidCode(code):
		c.tokens.invalidateIf(res.usedToken)
	case card && (res.status == http.StatusOK || res.status == http.StatusBadRequest):
		switch code {
		case 230001, 230025, 230099:
			return SentMessage{}, fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrAttentionCardRefused, res.status, code)
		}
	}

	// Unrecognized status/code pairs, including 230049 (send in progress),
	// provide no evidence to release the dispatch checkpoint.
	if res.status != http.StatusOK || code != 0 {
		return SentMessage{}, fmt.Errorf("%s: reply not confirmed status=%d code=%d", op, res.status, code)
	}
	var receipt struct {
		MessageID string `json:"message_id"`
		RootID    string `json:"root_id"`
		ThreadID  string `json:"thread_id"`
	}
	if jsonv2.Unmarshal(ack.Data, &receipt) != nil || !validMessageID(receipt.MessageID) {
		kind := "message"
		if card {
			kind = "card message"
		}
		return SentMessage{}, fmt.Errorf("%s: missing %s id status=%d code=%d", op, kind, res.status, code)
	}
	return SentMessage{MessageID: receipt.MessageID, RootID: receipt.RootID, ThreadID: receipt.ThreadID}, nil
}
