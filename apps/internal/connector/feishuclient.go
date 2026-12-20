package connector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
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
		return "", causef(phase, append(c.secrets, tok), err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", causef(phase, append(c.secrets, tok), err)
	}
	if res.StatusCode != http.StatusOK {
		return "", failf(phase, "http %d", res.StatusCode)
	}
	var ack struct {
		fsAck
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return "", failf(phase, "响应不是有效 JSON")
	}
	if err := ack.check(phase); err != nil {
		return "", err
	}
	return ack.Data.MessageID, nil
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

// postTop sends one top-level group message that opens a new topic. The
// caller's stable key derives the dedup uuid, so Feishu returns the original
// message id instead of reposting when the same logical send is retried.
func (c *fsClient) postTop(ctx context.Context, chatID, key, msgType, content string) (string, error) {
	if chatID == "" || key == "" {
		return "", failf("feishu topic", "缺少目标群")
	}
	payload, _ := json.Marshal(map[string]any{
		"receive_id": chatID,
		"msg_type":   msgType,
		"content":    content,
		"uuid":       replyUUID(key),
	})
	return c.send(ctx, "feishu topic", http.MethodPost,
		"/open-apis/im/v1/messages?receive_id_type=chat_id", payload)
}

// reply posts one in-thread text reply.
func (c *fsClient) reply(ctx context.Context, rootID, key, text string) error {
	content, _ := json.Marshal(map[string]string{"text": clipRunes(text, fsMaxReply)})
	_, err := c.post(ctx, "feishu reply", rootID, key, "text", string(content))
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
