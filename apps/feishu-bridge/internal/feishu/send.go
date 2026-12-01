package feishu

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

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

// React adds an emoji reaction to a message. The same bot adding the same
// emoji to the same message is already idempotent on the Feishu side; no
// non-documented "already applied" code is special-cased here.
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
	req := larkim.NewCreateMessageReactionReqBuilder().
		MessageId(messageID).
		Body(larkim.NewCreateMessageReactionReqBodyBuilder().
			ReactionType(larkim.NewEmojiBuilder().EmojiType(emoji).Build()).
			Build()).
		Build()
	resp, err := c.api.MessageReaction.Create(ctx, req)
	if err != nil {
		return fmt.Errorf("%s: transport error", op)
	}
	if !resp.Success() || resp.ApiResp == nil || resp.ApiResp.StatusCode != 200 {
		return fmt.Errorf("%s: semantic code=%d", op, resp.Code)
	}
	return nil
}
