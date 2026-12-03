package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// maxOutgoingRunes is the last-guard cap on outgoing user text. The lifecycle
// layer normally truncates earlier; transport refuses anything longer.
const maxOutgoingRunes = 3500

// issueURLTailRe matches a GitHub issue/PR URL so a clipped lifecycle
// message can keep the link the user must click.
var issueURLTailRe = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(?:issues|pull)/\d+`)

// clipOutgoing clips text so the full outgoing payload (text plus one newline
// per trusted mention tag) fits maxOutgoingRunes, cutting on rune boundaries.
// When the text contains a GitHub issue/PR URL that clipping would drop, the
// URL is preserved as a trailing tail so the actionable link always survives.
func clipOutgoing(text string, mentionCount int) string {
	// Reserve a generous fixed budget per mention tag (~57 runes plus a
	// newline); mentions are appended after the text and must never be
	// truncated away.
	const perMention = 64
	budget := maxOutgoingRunes - mentionCount*perMention
	if budget < 0 {
		budget = 0
	}
	r := []rune(text)
	if len(r) <= budget {
		return text
	}
	suffix := ""
	if m := issueURLTailRe.FindString(text); m != "" {
		if mr := []rune(m); len(mr)+1 <= budget {
			suffix = "\n" + m
		}
	}
	keep := budget - len([]rune(suffix)) - 1 // room for the ellipsis rune
	if keep < 0 {
		keep = 0
		suffix = ""
	}
	return string(r[:keep]) + "…" + suffix
}

// openIDRe matches the Feishu open_id identifier format. Only OpenIDs that
// exactly match this format are turned into native <at> markup; anything
// else from untrusted text is ignored.
var openIDRe = regexp.MustCompile(`^ou_[0-9a-zA-Z]{32}$`)

// messageIDRe matches the Feishu im message id format (om_ + base62/[-_]).
// Obviously invalid message ids never reach the reply/reaction API.
var messageIDRe = regexp.MustCompile(`^om_[0-9a-zA-Z_-]{1,64}$`)

// reactionIDRe matches Feishu reaction ids as documented by the im/v1 SDK:
// base64url-style strings of alphanumerics, '-' and '_' (example shape
// "ZCaCIjUBVVWSrm5L-3ZTw...sNa8dHVplEzzSfJVUVLMLcS_"). The id is
// interpolated into the DELETE path by the SDK, so path-hostile values
// (slashes, dots/dot-dot traversal, percent encodings, whitespace, control
// bytes, oversized lengths) are refused before any request is issued. The
// 128-char bound is generous versus documented examples, so legitimate
// SDK id formats are never excluded.
var reactionIDRe = regexp.MustCompile(`^[0-9A-Za-z_-]{1,128}$`)

// idempotencyUUID derives a stable, non-revealable request dedup UUID from the
// caller-supplied idempotency key: SHA-256 hex, truncated to 50 characters.
func idempotencyUUID(key string) string {
	sum := sha256.Sum256([]byte(key))
	uuid := hex.EncodeToString(sum[:])
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}
	return uuid
}

// escapeAtMarkup neutralizes any at-markup the caller text may already
// contain by visibly escaping "<" to full-width "＜". Ordinary strings stay
// readable; forged `<at user_id="...">` sequences become plain text and can
// no longer inject native mentions. Only explicitly trusted OpenIDs passed
// via SendTextWithMentions are rendered as real at markup, appended last.
func escapeAtMarkup(text string) string {
	return strings.ReplaceAll(text, "<", "＜")
}

// validOpenID reports whether s is an explicitly trusted Feishu open_id.
func validOpenID(s string) bool { return openIDRe.MatchString(s) }

// validMessageID reports whether s is a plausible Feishu im message id.
func validMessageID(s string) bool { return messageIDRe.MatchString(s) }

// validReactionID reports whether s is a plausible Feishu reaction id that
// is safe to interpolate into the delete-reaction URL path.
func validReactionID(s string) bool { return reactionIDRe.MatchString(s) }

// transportError wraps an SDK request failure so callers can still inspect
// the underlying cause via errors.Is/errors.As (context cancellation, SDK
// typed timeout errors), while the rendered message stays bounded,
// single-line and secret-redacted: SDK and net/http error text embeds full
// request URLs (query included), dial details and sometimes raw response
// bodies, so it is never echoed into our error strings.
type transportError struct {
	op     string
	reason string
	err    error
}

func (e *transportError) Error() string { return e.op + ": " + e.reason }
func (e *transportError) Unwrap() error { return e.err }

// transportCause classifies an SDK request failure into a fixed, bounded,
// single-line reason. Only trustworthy typed details (context errors, SDK
// timeout/dial error types, net.Error timeouts) map to a cause; anything
// else stays a bare "transport failure".
func transportCause(err error) string {
	switch {
	case err == nil:
		return "unknown transport failure"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	}
	var ce *larkcore.ClientTimeoutError
	if errors.As(err, &ce) {
		return "client timeout"
	}
	var se *larkcore.ServerTimeoutError
	if errors.As(err, &se) {
		return "server timeout"
	}
	var de *larkcore.DialFailedError
	if errors.As(err, &de) {
		return "connection failed"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "network timeout"
	}
	return "transport failure"
}

// dedupeMentions keeps only well-formed, order-preserved unique open_ids.
func dedupeMentions(ids []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range ids {
		if !validOpenID(id) || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// SendText sends text to a group, or replies in-thread when rootMessageID is
// non-empty (reply_in_thread=true), with no mentions.
func (c *Client) SendText(ctx context.Context, chatID, rootMessageID, text, key string) (SentMessage, error) {
	return c.SendTextWithMentions(ctx, chatID, rootMessageID, text, key, nil)
}

// SendTextWithMentions sends text to a group, or replies in-thread when
// rootMessageID is non-empty, appending native Feishu at-markup for each
// explicitly trusted mention OpenID. Raw text is at-markup-escaped first, so
// it can never inject mentions. key is a mandatory stable idempotency key; it
// is hashed before being sent, so the raw key never leaves the process.
// Errors report only operation, HTTP status or semantic code — never raw
// remote descriptions, recipient content, credentials or URLs.
func (c *Client) SendTextWithMentions(ctx context.Context, chatID, rootMessageID, text, key string, mentionOpenIDs []string) (SentMessage, error) {
	const op = "feishu send text"
	if chatID == "" {
		return SentMessage{}, fmt.Errorf("%s: empty chat id", op)
	}
	if key == "" {
		return SentMessage{}, fmt.Errorf("%s: empty idempotency key", op)
	}
	if rootMessageID != "" && !validMessageID(rootMessageID) {
		return SentMessage{}, fmt.Errorf("%s: invalid reply message id", op)
	}

	// Trusted mention tags are appended after clipping, so they are never
	// truncated away and the total stays within maxOutgoingRunes.
	trusted := dedupeMentions(mentionOpenIDs)
	content := escapeAtMarkup(clipOutgoing(text, len(trusted)))
	// Trusted mentions only: each must match the exact Feishu open_id format.
	var tags []string
	for _, id := range trusted {
		tags = append(tags, fmt.Sprintf("\n<at user_id=%q></at>", id))
	}
	full := content + strings.Join(tags, "")

	payload, err := json.Marshal(map[string]string{"text": full})
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: encode content", op)
	}
	uuid := idempotencyUUID(key)

	if rootMessageID == "" {
		req := larkim.NewCreateMessageReqBuilder().
			ReceiveIdType("chat_id").
			Body(larkim.NewCreateMessageReqBodyBuilder().
				ReceiveId(chatID).
				MsgType("text").
				Content(string(payload)).
				Uuid(uuid).
				Build()).
			Build()
		resp, err := c.api.Message.Create(ctx, req)
		if err != nil {
			return SentMessage{}, fmt.Errorf("%s: transport error", op)
		}
		if !resp.Success() || resp.ApiResp == nil || resp.ApiResp.StatusCode != 200 {
			return SentMessage{}, fmt.Errorf("%s: semantic code=%d", op, resp.Code)
		}
		if resp.Data == nil || ptrStr(resp.Data.MessageId) == "" {
			return SentMessage{}, fmt.Errorf("%s: missing message id in reply", op)
		}
		return SentMessage{
			MessageID: ptrStr(resp.Data.MessageId),
			RootID:    ptrStr(resp.Data.RootId),
			ThreadID:  ptrStr(resp.Data.ThreadId),
		}, nil
	}

	req := larkim.NewReplyMessageReqBuilder().
		MessageId(rootMessageID).
		Body(larkim.NewReplyMessageReqBodyBuilder().
			MsgType("text").
			Content(string(payload)).
			ReplyInThread(true).
			Uuid(uuid).
			Build()).
		Build()
	resp, err := c.api.Message.Reply(ctx, req)
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp == nil || resp.ApiResp.StatusCode != 200 {
		return SentMessage{}, fmt.Errorf("%s: semantic code=%d", op, resp.Code)
	}
	if resp.Data == nil || ptrStr(resp.Data.MessageId) == "" {
		return SentMessage{}, fmt.Errorf("%s: missing message id in reply", op)
	}
	return SentMessage{
		MessageID: ptrStr(resp.Data.MessageId),
		RootID:    ptrStr(resp.Data.RootId),
		ThreadID:  ptrStr(resp.Data.ThreadId),
	}, nil
}

// createReactionDo issues the im/v1 create-reaction POST request
// ("/open-apis/im/v1/messages/:message_id/reactions" with body
// {"reaction_type":{"emoji_type":...}}). Shared by the legacy static-OK
// React wrapper and the dynamic CreateReaction API so both stay on the
// confirmed endpoint/request shape.
func (c *Client) createReactionDo(ctx context.Context, messageID, emoji string) (*larkim.CreateMessageReactionResp, error) {
	req := larkim.NewCreateMessageReactionReqBuilder().
		MessageId(messageID).
		Body(larkim.NewCreateMessageReactionReqBodyBuilder().
			ReactionType(larkim.NewEmojiBuilder().EmojiType(emoji).Build()).
			Build()).
		Build()
	return c.api.MessageReaction.Create(ctx, req)
}

// React adds an emoji reaction to a message. The same bot adding the same
// emoji to the same message is already idempotent on the Feishu side; no
// non-documented "already applied" code is special-cased here. Kept
// compatible with callers/test fakes whose successful response carries no
// reaction_id: only code==0 plus HTTP 200 are required (static OK).
func (c *Client) React(ctx context.Context, messageID, emoji string) error {
	const op = "feishu react"
	if messageID == "" {
		return fmt.Errorf("%s: empty message id", op)
	}
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid message id", op)
	}
	if emoji == "" {
		return fmt.Errorf("%s: empty emoji", op)
	}
	resp, err := c.createReactionDo(ctx, messageID, emoji)
	if err != nil {
		return fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp == nil || resp.ApiResp.StatusCode != 200 {
		return fmt.Errorf("%s: semantic code=%d", op, resp.Code)
	}
	return nil
}

// CreateReaction adds an emoji reaction to a message and returns the
// server-assigned reaction_id needed for later targeted deletion. Unlike
// React it enforces the dynamic contract: a code==0/HTTP 200 envelope
// without a non-empty reaction_id acknowledgement is a failure. Errors are
// bounded single-line secret-redacted strings carrying the HTTP status and
// numeric Feishu code for semantic rejections, and a typed transport cause
// (still errors.Is-inspectable for cancellation/timeouts) otherwise. The
// request is issued at most once; no write is ever retried here.
func (c *Client) CreateReaction(ctx context.Context, messageID, emoji string) (string, error) {
	const op = "feishu create reaction"
	if messageID == "" {
		return "", fmt.Errorf("%s: empty message id", op)
	}
	if !validMessageID(messageID) {
		return "", fmt.Errorf("%s: invalid message id", op)
	}
	if emoji == "" {
		return "", fmt.Errorf("%s: empty emoji", op)
	}
	resp, err := c.createReactionDo(ctx, messageID, emoji)
	if err != nil {
		return "", &transportError{op: op, reason: transportCause(err), err: err}
	}
	status := 0
	if resp.ApiResp != nil {
		status = resp.ApiResp.StatusCode
	}
	if !resp.Success() || status != 200 {
		return "", fmt.Errorf("%s: rejected status=%d code=%d", op, status, resp.Code)
	}
	if resp.Data == nil || ptrStr(resp.Data.ReactionId) == "" {
		return "", fmt.Errorf("%s: missing reaction id in reply", op)
	}
	return ptrStr(resp.Data.ReactionId), nil
}

// DeleteReaction removes one reaction by its bot-owned reaction_id (as
// returned by CreateReaction or listed for this bot); Feishu only permits a
// bot to delete reactions it added itself. Unsafe path ids are refused
// before any request. No delete write is ever retried here, and error
// redaction/boundedness follow CreateReaction.
func (c *Client) DeleteReaction(ctx context.Context, messageID, reactionID string) error {
	const op = "feishu delete reaction"
	if messageID == "" {
		return fmt.Errorf("%s: empty message id", op)
	}
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid message id", op)
	}
	if reactionID == "" {
		return fmt.Errorf("%s: empty reaction id", op)
	}
	if !validReactionID(reactionID) {
		return fmt.Errorf("%s: invalid reaction id", op)
	}
	req := larkim.NewDeleteMessageReactionReqBuilder().
		MessageId(messageID).
		ReactionId(reactionID).
		Build()
	resp, err := c.api.MessageReaction.Delete(ctx, req)
	if err != nil {
		return &transportError{op: op, reason: transportCause(err), err: err}
	}
	status := 0
	if resp.ApiResp != nil {
		status = resp.ApiResp.StatusCode
	}
	if !resp.Success() || status != 200 {
		return fmt.Errorf("%s: rejected status=%d code=%d", op, status, resp.Code)
	}
	return nil
}
