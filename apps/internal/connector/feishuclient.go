package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	fsTokenPath   = "/open-apis/auth/v3/tenant_access_token/internal"
	fsHTTPTimeout = 10 * time.Second
	fsTokenGap    = 60 * time.Second
	fsMaxReply    = 3400 // plain-text reply budget, runes
)

// fsClient is a minimal Feishu REST client: tenant_access_token cache plus
// in-thread replies, card sends, card patches and attachment transfers.
// Every failure renders as a bounded, redacted, single-line cause; response
// bodies are never echoed.
type fsClient struct {
	base      string
	appID     string
	appSecret string
	secrets   []string
	http      *http.Client

	mu       sync.Mutex
	token    string
	tokenExp time.Time
	now      func() time.Time
}

func newFSClient(cfg FeishuConfig) *fsClient {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = "https://open.feishu.cn"
	}
	return &fsClient{
		base:      base,
		appID:     cfg.AppID,
		appSecret: cfg.AppSecret,
		secrets:   []string{cfg.AppSecret},
		http:      &http.Client{Timeout: fsHTTPTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:       time.Now,
	}
}

// Report Feishu's code without echoing arbitrary provider text.
type fsAck struct {
	Code *int `json:"code"`
}

func (a fsAck) check(phase string) error {
	if a.Code == nil {
		return failf(phase, "服务返回错误，缺少响应码")
	}
	if *a.Code != 0 {
		return failf(phase, "服务返回错误 %d", *a.Code)
	}
	return nil
}

type fsTokenAck struct {
	fsAck
	TenantAccessToken string `json:"tenant_access_token"`
	Expire            int64  `json:"expire"`
}

func (c *fsClient) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && c.now().Before(c.tokenExp) {
		return c.token, nil
	}
	payload, _ := json.Marshal(map[string]string{"app_id": c.appID, "app_secret": c.appSecret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+fsTokenPath, bytes.NewReader(payload))
	if err != nil {
		return "", failf("feishu token", "构造请求失败")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return "", causef("feishu token", c.secrets, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return "", causef("feishu token", c.secrets, err)
	}
	if res.StatusCode != http.StatusOK {
		return "", failf("feishu token", "http %d", res.StatusCode)
	}
	var ack fsTokenAck
	if err := json.Unmarshal(raw, &ack); err != nil {
		return "", failf("feishu token", "响应不是有效 JSON")
	}
	if err := ack.check("feishu token"); err != nil {
		return "", err
	}
	if ack.TenantAccessToken == "" {
		return "", failf("feishu token", "响应缺少 tenant_access_token")
	}
	expire := time.Duration(ack.Expire) * time.Second
	if expire <= fsTokenGap {
		expire = fsTokenGap
	}
	c.token = ack.TenantAccessToken
	c.tokenExp = c.now().Add(expire - fsTokenGap)
	return c.token, nil
}

// replyUUID derives the stable dedup UUID Feishu expects: a non-revealable
// SHA-256 hex digest of the caller's stable key, like the production bridge.
func replyUUID(key string) string {
	sum := sha256.Sum256([]byte(key))
	uuid := hex.EncodeToString(sum[:])
	if len(uuid) > 50 {
		uuid = uuid[:50]
	}
	return uuid
}

// validFsID bounds a Feishu message id used in a URL path segment.
func validFsID(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	if s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f || r == '%' {
			return false
		}
	}
	return !strings.ContainsAny(s, "/?#")
}

// fsUnknownErr marks a failure raised after the request may already have
// reached the provider — transport errors, response-read errors, malformed
// responses and any response the caller cannot interpret — so the send
// outcome is unknown rather than a definite non-send. An HTTP 4xx status or
// a non-zero Feishu code is an explicit refusal the provider reports before
// dispatch, so those failures stay definite and the caller may retry.
type fsUnknownErr struct{ *phaseErr }

// unknownFailf builds an outcome-unknown phase failure.
func unknownFailf(phase, format string, args ...any) error {
	pe, _ := failf(phase, format, args...).(*phaseErr)
	return &fsUnknownErr{phaseErr: pe}
}

func unknownf(phase string, secrets []string, err error) error {
	var pe *phaseErr
	if !errors.As(causef(phase, secrets, err), &pe) {
		return causef(phase, secrets, err)
	}
	return &fsUnknownErr{phaseErr: pe}
}

// fsOutcomeUnknown reports whether the provider may have processed the
// request despite the reported failure; only then may a retry reuse the
// original dedup uuid instead of starting a fresh request.
func fsOutcomeUnknown(err error) bool {
	var u *fsUnknownErr
	return errors.As(err, &u)
}

// send is the shared authenticated JSON transport for message endpoints: one
// attempt, cached tenant token, no redirect following (client-level policy),
// bounded response read, and a numeric-code-only receipt. Raw response text
// never reaches the caller; failures are bounded single-line phase errors.
// A successful message endpoint echoes its new message id, returned so the
// caller can patch the same message in place later.
func (c *fsClient) send(ctx context.Context, phase, method, apiPath string, body []byte) (string, error) {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+apiPath, bytes.NewReader(body))
	if err != nil {
		return "", failf(phase, "构造请求失败")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.http.Do(req)
	if err != nil {
		return "", unknownf(phase, append(c.secrets, tok), err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", unknownf(phase, append(c.secrets, tok), err)
	}
	if res.StatusCode != http.StatusOK {
		// 4xx is an explicit refusal: the provider received the request and
		// rejected it before dispatching the message, so the non-send is
		// provable and the caller may retry with a fresh uuid. 3xx and 5xx
		// stay outcome-unknown: an intermediary or the provider may have
		// processed the request before answering.
		if res.StatusCode >= 400 && res.StatusCode < 500 {
			return "", failf(phase, "http %d", res.StatusCode)
		}
		return "", unknownFailf(phase, "http %d", res.StatusCode)
	}
	var ack struct {
		fsAck
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return "", unknownFailf(phase, "响应不是有效 JSON")
	}
	if err := ack.check(phase); err != nil {
		var pe *phaseErr
		if !errors.As(err, &pe) {
			return "", err
		}
		// A message endpoint reports code 0 only for a message it actually
		// created; any other documented code refuses the request before
		// delivery, so the non-send is provable (a caller may retry with a
		// fresh uuid). A missing code — an uninterpretable response — could
		// hide either answer, so it stays outcome-unknown.
		if ack.Code != nil && *ack.Code != 0 {
			return "", pe
		}
		return "", &fsUnknownErr{phaseErr: pe}
	}
	return ack.Data.MessageID, nil
}

// fsHistMsg is one bounded history entry a reconciliation may match: the
// platform-assigned id, the thread root, the message type, the exact body
// content and the sender identity the history entry reports.
type fsHistMsg struct {
	MessageID, RootID, MsgType, Content, SenderType, SenderID string
}

// scanChatMessages paginates the chat's history newest-first from since,
// bounded to fsHistoryMaxPages, and returns the first entry the matcher
// accepts. A completed scan without a match returns ("", nil): within the
// scanned window the absence is proven. The page cap returns a distinct
// error instead — the target may exist but was not proven, so the caller
// logs the cap and keeps the request pending rather than resenting.
func (c *fsClient) scanChatMessages(ctx context.Context, phase, chatID string, since time.Time, match func(fsHistMsg) bool) (string, error) {
	if !validFsID(chatID) {
		return "", failf(phase, "非法的会话 ID")
	}
	tok, err := c.accessToken(ctx)
	if err != nil {
		return "", err
	}
	for page, pageToken := 0, ""; page < fsHistoryMaxPages; page++ {
		q := url.Values{}
		q.Set("container_id_type", "chat")
		q.Set("container_id", chatID)
		q.Set("start_time", strconv.FormatInt(since.Unix(), 10))
		q.Set("end_time", strconv.FormatInt(time.Now().Unix()+60, 10))
		q.Set("sort", "ByCreateTimeDesc")
		q.Set("page_size", "50")
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/open-apis/im/v1/messages?"+q.Encode(), nil)
		if err != nil {
			return "", failf(phase, "构造请求失败")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := c.http.Do(req)
		if err != nil {
			return "", causef(phase, append(c.secrets, tok), err)
		}
		raw, err := func() ([]byte, error) {
			defer res.Body.Close()
			return io.ReadAll(io.LimitReader(res.Body, 1<<20))
		}()
		if err != nil {
			return "", causef(phase, append(c.secrets, tok), err)
		}
		if res.StatusCode != http.StatusOK {
			return "", failf(phase, "http %d", res.StatusCode)
		}
		var ack struct {
			fsAck
			Data struct {
				Items []struct {
					MessageID string `json:"message_id"`
					RootID    string `json:"root_id"`
					MsgType   string `json:"msg_type"`
					Body      struct {
						Content string `json:"content"`
					} `json:"body"`
					Sender struct {
						ID         string `json:"id"`
						SenderType string `json:"sender_type"`
					} `json:"sender"`
				} `json:"items"`
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			return "", failf(phase, "响应不是有效 JSON")
		}
		if err := ack.check(phase); err != nil {
			return "", err
		}
		for _, it := range ack.Data.Items {
			if !validFsID(it.MessageID) {
				continue
			}
			m := fsHistMsg{MessageID: it.MessageID, RootID: it.RootID, MsgType: it.MsgType,
				Content: it.Body.Content, SenderType: it.Sender.SenderType, SenderID: it.Sender.ID}
			if match(m) {
				return m.MessageID, nil
			}
		}
		if !ack.Data.HasMore || ack.Data.PageToken == "" {
			return "", nil
		}
		pageToken = ack.Data.PageToken
	}
	// The bounded scan ran out of pages while the API still reported more:
	// the original may exist but was not proven, so this is not a clean
	// "not found". Return a distinct error so the caller logs the cap and
	// keeps the request pending — the next notification re-enters
	// reconciliation and nothing is ever resent.
	return "", failf(phase, "核对翻页达到上限(%d)", fsHistoryMaxPages)
}

// fsSentByThisBot reports whether a history entry was sent by this very bot:
// the original POST carried this app's credentials, so its history entry
// reports sender_type app and this app id. A group member forwarding the
// same content stays a user and never matches.
func (c *fsClient) fsSentByThisBot(m fsHistMsg) bool {
	return m.SenderType == "app" && m.SenderID == c.appID
}

// findChatMessage scans the bound chat's history for a top-level text
// message sent by this very bot whose body content matches want — the exact
// saved JSON body — created no earlier than since. It paginates the whole
// relevant time range (newest first) instead of trusting only the latest
// page, so a group member's message with a copied body can never be bound
// as the topic root; it returns "" without error when nothing qualifies.
func (c *fsClient) findChatMessage(ctx context.Context, phase, chatID, want string, since time.Time) (string, error) {
	if want == "" {
		return "", failf(phase, "非法的会话 ID")
	}
	return c.scanChatMessages(ctx, phase, chatID, since, func(m fsHistMsg) bool {
		return m.MsgType == "text" && m.RootID == "" &&
			c.fsSentByThisBot(m) &&
			// body.content is the JSON string exactly as the send carried it;
			// the saved body is byte-identical, so compare it directly.
			m.Content == want
	})
}

// findThreadCard scans the bound chat's history for an interactive card
// (msg_type interactive) in the thread rooted at rootID, sent by this very
// bot, whose body content matches want — the exact card JSON the send
// carried. It is the fact-check a lost or unknown receipt needs before any
// resend: a found id proves the card was delivered and may be bound; a
// completed scan without a match proves it was not delivered within the
// window; a page cap or read failure proves nothing.
func (c *fsClient) findThreadCard(ctx context.Context, phase, chatID, rootID, want string, since time.Time) (string, error) {
	if !validFsID(rootID) || want == "" {
		return "", failf(phase, "非法的消息 ID")
	}
	return c.scanChatMessages(ctx, phase, chatID, since, func(m fsHistMsg) bool {
		return m.MsgType == "interactive" && m.RootID == rootID &&
			c.fsSentByThisBot(m) && m.Content == want
	})
}

// post is the single in-thread reply transport shared by text replies and
// interactive cards. One attempt; the caller's stable key derives the dedup
// uuid so a redelivery of the same logical message never posts twice. The
// echoed message id lets callers patch the message in place later.
func (c *fsClient) post(ctx context.Context, phase, rootID, key, msgType, content string) (string, error) {
	if !validFsID(rootID) || key == "" {
		return "", failf(phase, "非法的消息 ID")
	}
	payload, _ := json.Marshal(map[string]any{
		"msg_type":        msgType,
		"content":         content,
		"reply_in_thread": true,
		"uuid":            replyUUID(key),
	})
	return c.send(ctx, phase, http.MethodPost,
		"/open-apis/im/v1/messages/"+url.PathEscape(rootID)+"/reply", payload)
}

// postRoot sends one top-level group message that anchors a new topic, with
// the same single-attempt, stable-uuid transport as in-thread replies. The
// caller owns the uuid validity window: Feishu only guarantees uuid
// uniqueness for one hour, so a retry outside the saved request's window
// must never reuse the key.
func (c *fsClient) postRoot(ctx context.Context, phase, chatID, key, msgType, content string) (string, error) {
	if !validFsID(chatID) || key == "" {
		return "", failf(phase, "非法的会话 ID")
	}
	payload, _ := json.Marshal(map[string]any{
		"receive_id": chatID,
		"msg_type":   msgType,
		"content":    content,
		"uuid":       replyUUID(key),
	})
	return c.send(ctx, phase, http.MethodPost,
		"/open-apis/im/v1/messages?receive_id_type=chat_id", payload)
}

// postOpenID sends one direct message addressed by the authenticated user's
// open_id (a private Feishu chat with this bot) rather than the original
// topic. It is used only for private archive delivery to the original
// proposer identity; a group never sees the body, original bytes or link.
func (c *fsClient) postOpenID(ctx context.Context, phase, openID, key, msgType, content string) (string, error) {
	if !validFsID(openID) || key == "" {
		return "", failf(phase, "非法的 OPEN_ID")
	}
	payload, _ := json.Marshal(map[string]any{
		"receive_id": openID,
		"msg_type":   msgType,
		"content":    content,
		"uuid":       replyUUID(key),
	})
	return c.send(ctx, phase, http.MethodPost,
		"/open-apis/im/v1/messages?receive_id_type=open_id", payload)
}

// sendTextOpenID posts one bounded private text message to the user.
func (c *fsClient) sendTextOpenID(ctx context.Context, openID, key, text string) (string, error) {
	content, _ := json.Marshal(map[string]string{"text": clipRunes(text, fsMaxReply)})
	return c.postOpenID(ctx, "feishu direct", openID, key, "text", string(content))
}

// PATCH takes the clicked message ID, not the topic root.
func (c *fsClient) patchCard(ctx context.Context, messageID string, card any) error {
	raw, err := json.Marshal(card)
	if err != nil {
		return failf("feishu card patch", "卡片渲染失败")
	}
	if !validFsID(messageID) {
		return failf("feishu card patch", "非法的消息 ID")
	}
	payload, _ := json.Marshal(map[string]any{"content": string(raw)})
	_, err = c.send(ctx, "feishu card patch", http.MethodPatch,
		"/open-apis/im/v1/messages/"+url.PathEscape(messageID), payload)
	return err
}

// react adds one emoji reaction to a message (Feishu IM Reactions API,
// POST /open-apis/im/v1/messages/{message_id}/reactions). The API carries no
// dedup uuid, so idempotency belongs to the caller: persist the intent
// before this call and never call it twice for the same fact. One bounded
// attempt; failures render as bounded single-line phase errors.
func (c *fsClient) react(ctx context.Context, phase, messageID, emoji string) error {
	if !validFsID(messageID) {
		return failf(phase, "非法的消息 ID")
	}
	payload, _ := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emoji},
	})
	_, err := c.send(ctx, phase, http.MethodPost,
		"/open-apis/im/v1/messages/"+url.PathEscape(messageID)+"/reactions", payload)
	return err
}

// recallMessage deletes one message this bot sent — Feishu's native recall
// of its own messages, allowed within one day of sending. The caller uses it
// only as the last-resort fold degrade: removing a progress card that can no
// longer be patched is more honest than leaving it loading forever.
func (c *fsClient) recallMessage(ctx context.Context, messageID string) error {
	if !validFsID(messageID) {
		return failf("feishu recall", "非法的消息 ID")
	}
	_, err := c.send(ctx, "feishu recall", http.MethodDelete,
		"/open-apis/im/v1/messages/"+url.PathEscape(messageID), nil)
	return err
}

// fsMembersMaxPages bounds the member-list walk: 100 per page is the
// provider maximum, so 10 pages cap a group at 1000 members — far above
// any discussion topic this connector serves; beyond the bound the lookup
// degrades to tail-only labels instead of an unbounded walk.
const fsMembersMaxPages = 10

// chatMembers fetches the group's member list from the official
// GET /open-apis/im/v1/chats/{chat_id}/members API and returns open_id →
// display name. This is the only trusted display-name source: the platform
// itself owns the mapping, names are matched by exact open_id, and the bot
// must already be in the chat (same-group boundary by construction). It
// needs the im:chat read permission; when the tenant has not granted it,
// the API refuses and the caller degrades to tail-only labels. Names are
// display facts for speaker labels only — never authorization inputs.
func (c *fsClient) chatMembers(ctx context.Context, chatID string) (map[string]string, error) {
	if !validFsID(chatID) {
		return nil, failf("feishu members", "非法的会话 ID")
	}
	tok, err := c.accessToken(ctx)
	if err != nil {
		return nil, err
	}
	members := map[string]string{}
	for page, pageToken := 0, ""; page < fsMembersMaxPages; page++ {
		q := url.Values{}
		q.Set("member_id_type", "open_id")
		q.Set("page_size", "100")
		if pageToken != "" {
			q.Set("page_token", pageToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			c.base+"/open-apis/im/v1/chats/"+url.PathEscape(chatID)+"/members?"+q.Encode(), nil)
		if err != nil {
			return nil, failf("feishu members", "构造请求失败")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := c.http.Do(req)
		if err != nil {
			return nil, causef("feishu members", append(c.secrets, tok), err)
		}
		raw, err := func() ([]byte, error) {
			defer res.Body.Close()
			return io.ReadAll(io.LimitReader(res.Body, 1<<20))
		}()
		if err != nil {
			return nil, causef("feishu members", append(c.secrets, tok), err)
		}
		if res.StatusCode != http.StatusOK {
			// A 403/permission refusal is an explicit, bounded degrade: the
			// caller reports the phase and renders tail-only labels.
			return nil, failf("feishu members", "http %d", res.StatusCode)
		}
		var ack struct {
			fsAck
			Data struct {
				Items []struct {
					MemberID string `json:"member_id"`
					Name     string `json:"name"`
				} `json:"items"`
				HasMore   bool   `json:"has_more"`
				PageToken string `json:"page_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			return nil, failf("feishu members", "响应不是有效 JSON")
		}
		if err := ack.check("feishu members"); err != nil {
			return nil, err
		}
		for _, it := range ack.Data.Items {
			if it.MemberID != "" && clipRunes(it.Name, 100) != "" {
				members[it.MemberID] = clipRunes(it.Name, 100)
			}
		}
		if !ack.Data.HasMore || ack.Data.PageToken == "" {
			return members, nil
		}
		pageToken = ack.Data.PageToken
	}
	return members, nil
}

// fsReplyText is the exact plain-text payload the reply transport can send
// (and therefore the only text a provider confirmation can prove was shown).
func fsReplyText(text string) string {
	return clipRunes(text, fsMaxReply)
}

// replyReceipt posts one in-thread text reply and returns Feishu's echoed
// platform message id (the receipt #638 preserves for a segment) alongside
// the bounded, redacted failure that may leave the outcome unknown. A code-0
// response with a missing or unusable echoed message id is an incomplete
// receipt: the message may have landed, so it is reported as outcome-unknown
// rather than confirmed.
func (c *fsClient) replyReceipt(ctx context.Context, rootID, key, text string) (string, error) {
	content, _ := json.Marshal(map[string]string{"text": fsReplyText(text)})
	id, err := c.post(ctx, "feishu reply", rootID, key, "text", string(content))
	if err != nil {
		return "", err
	}
	if !validFsID(id) || id == rootID {
		return "", unknownFailf("feishu reply", "服务返回缺失或非法的 message_id")
	}
	return id, nil
}

// reply posts one in-thread text reply.
func (c *fsClient) reply(ctx context.Context, rootID, key, text string) error {
	_, err := c.replyReceipt(ctx, rootID, key, text)
	return err
}

// sendCard posts one interactive card JSON (schema 2.0) into the thread with
// the same single-attempt, stable-uuid transport as text replies, and returns
// the new message id for callers that keep patching the card in place.
func (c *fsClient) sendCard(ctx context.Context, rootID, key string, card any) (string, error) {
	raw, err := json.Marshal(card)
	if err != nil {
		return "", failf("feishu card", "卡片渲染失败")
	}
	return c.post(ctx, "feishu card", rootID, key, "interactive", string(raw))
}
