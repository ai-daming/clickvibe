package feishu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrArtifactRejected identifies a definite refusal of an artifact write:
// Feishu explicitly refused the request with an explicit business rejection
// (a plainly decodable nonzero semantic code at HTTP 200) or an HTTP 4xx
// status, so the artifact is known not to have been sent. Timeouts, 5xx
// replies and malformed acknowledgements are unknown outcomes — they must
// never be classified as rejections; callers reconcile unknown outcomes by
// read-only verification (FindArtifactReply) instead of resending.
var ErrArtifactRejected = errors.New("feishu artifact rejected")

const (
	// artifactUploadTimeout bounds each artifact upload request even when
	// the caller context carries no deadline; uploads of the accepted
	// maximum size need more headroom than small JSON acks.
	artifactUploadTimeout = 60 * time.Second
	// artifactReadTimeout bounds each read-only verification request.
	artifactReadTimeout = 30 * time.Second
	// maxArtifactBytes is the strict payload cap for one artifact upload.
	maxArtifactBytes = 30 << 20
	// maxArtifactNameBytes bounds the display filename accepted for upload.
	maxArtifactNameBytes = 255
)

// artifactResult is one completed strict artifact HTTP exchange, mirroring
// exchangeResult without the reaction-specific fields. usedToken is the
// tenant credential that was sent; callers invalidate the cache only when
// this exact credential was explicitly refused.
type artifactResult struct {
	status    int
	body      []byte
	truncated bool   // body exceeded the bounded read
	usedToken string // credential on this exchange's Authorization header
}

// artifactItem is one message record as the im/v1 read endpoints return it.
// CreateTime stays the raw millisecond string the API carries.
type artifactItem struct {
	MessageID  string `json:"message_id"`
	RootID     string `json:"root_id"`
	ThreadID   string `json:"thread_id"`
	MsgType    string `json:"msg_type"`
	CreateTime string `json:"create_time"`
	Deleted    bool   `json:"deleted"`
	Updated    bool   `json:"updated"`
	ChatID     string `json:"chat_id"`
	Sender     struct {
		ID         string `json:"id"`
		IDType     string `json:"id_type"`
		SenderType string `json:"sender_type"`
	} `json:"sender"`
	Body struct {
		Content string `json:"content"`
	} `json:"body"`
}

// artifactExchange issues exactly one HTTP request against the configured
// domain over the dedicated single-write client derived by
// dynamicReactionClient (HTTP/1.1 only, no keep-alive, redirects refused),
// reusing the shared tenant token cache. Exactly one request is ever sent,
// under a finite caller-independent timeout; the response read is bounded
// and failures surface as transportError values with typed, single-line,
// secret-redacted causes — raw URLs, bodies and credentials are never
// echoed. Shared by the artifact upload (multipart POST) and the read-only
// verification GETs, which all need strict one-request semantics.
func (c *Client) artifactExchange(ctx context.Context, op, method, path, contentType string, body []byte, timeout time.Duration) (artifactResult, error) {
	// Derive and validate the dedicated client before any network call, so
	// an unsupported transport policy fails closed with zero requests.
	noRedirect, err := dynamicReactionClient(c.httpClient)
	if err != nil {
		return artifactResult{}, fmt.Errorf("%s: %w", op, err)
	}
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return artifactResult{}, fmt.Errorf("%s: %w", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.domain, "/")+path, reader)
	if err != nil {
		return artifactResult{}, fmt.Errorf("%s: bad request", op)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" && len(body) > 0 {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return artifactResult{}, &transportError{op: op, reason: reactionTransportCause(err), err: err}
	}
	defer resp.Body.Close()
	res := artifactResult{status: resp.StatusCode, usedToken: token}
	res.body, err = io.ReadAll(io.LimitReader(resp.Body, maxReactionAckBytes+1))
	if err != nil {
		// A response arrived, so the known status survives the read failure.
		return artifactResult{}, &transportError{op: op, reason: "read failed: " + reactionTransportCause(err), status: res.status, err: err}
	}
	res.truncated = len(res.body) > maxReactionAckBytes
	return res, nil
}

// UploadArtifact uploads one artifact payload and returns its transport kind
// ("image" or "file") plus the server-assigned resource key. Real
// PNG/JPEG/GIF/WebP payloads (content-sniffed, never by display name) go to
// the im/v1 images endpoint as image_type=message; everything else — HTML,
// Markdown, … — goes to the im/v1 files endpoint as file_type=stream with
// the display name. The upload is exactly one multipart POST (no redirect
// following, no replay) and success requires an explicit code==0 plus a
// well-formed resource key; anything else is a bounded, redacted error.
func (c *Client) UploadArtifact(ctx context.Context, name, contentType string, data []byte) (kind, resourceKey string, err error) {
	const op = "feishu upload artifact"
	if name == "" {
		return "", "", fmt.Errorf("%s: empty name", op)
	}
	if len(name) > maxArtifactNameBytes {
		return "", "", fmt.Errorf("%s: name too long", op)
	}
	if len(data) == 0 {
		return "", "", fmt.Errorf("%s: empty payload", op)
	}
	if len(data) > maxArtifactBytes {
		return "", "", fmt.Errorf("%s: payload too large (%d bytes)", op, len(data))
	}
	// Sniff the real content: only genuine PNG/JPEG/GIF/WebP bytes may use
	// the image endpoint; mislabeled arbitrary bytes upload as a file.
	head := data
	if len(head) > sniffLen {
		head = head[:sniffLen]
	}
	if _, isImage := canonicalImageExt(http.DetectContentType(head)); isImage {
		kind = "image"
	} else {
		kind = "file"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	appendPart := func(field, filename string) error {
		part, err := mw.CreateFormFile(field, filename)
		if err != nil {
			return err
		}
		_, err = part.Write(data)
		return err
	}
	if kind == "image" {
		if err := mw.WriteField("image_type", "message"); err != nil {
			return "", "", fmt.Errorf("%s: encode form", op)
		}
		if err := appendPart("image", name); err != nil {
			return "", "", fmt.Errorf("%s: encode form", op)
		}
	} else {
		for _, f := range [][2]string{{"file_type", "stream"}, {"file_name", name}} {
			if err := mw.WriteField(f[0], f[1]); err != nil {
				return "", "", fmt.Errorf("%s: encode form", op)
			}
		}
		if err := appendPart("file", name); err != nil {
			return "", "", fmt.Errorf("%s: encode form", op)
		}
	}
	if err := mw.Close(); err != nil {
		return "", "", fmt.Errorf("%s: encode form", op)
	}
	path := "/open-apis/im/v1/files"
	if kind == "image" {
		path = "/open-apis/im/v1/images"
	}
	res, err := c.artifactExchange(ctx, op, http.MethodPost, path, mw.FormDataContentType(), buf.Bytes(), artifactUploadTimeout)
	if err != nil {
		return "", "", err
	}
	key, err := c.artifactUploadAck(op, res)
	if err != nil {
		return "", "", err
	}
	return kind, key, nil
}

// artifactUploadAck classifies one upload acknowledgement. A definite
// refusal is an HTTP 4xx status or an explicit nonzero semantic code at
// HTTP 200 — both wrap ErrArtifactRejected. 5xx, transport timeouts and
// malformed, oversized or code-less acknowledgements stay "not confirmed"
// unknown outcomes and must never claim a rejection. Success requires
// explicit code==0 plus a well-formed image_key/file_key.
func (c *Client) artifactUploadAck(op string, res artifactResult) (string, error) {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	codeStr := "unknown"
	if probeOK && probeCode != nil {
		codeStr = strconv.Itoa(*probeCode)
	}
	var ack struct {
		Code *int `json:"code"`
		Data *struct {
			ImageKey *string `json:"image_key"`
			FileKey  *string `json:"file_key"`
		} `json:"data"`
	}
	strictOK := !res.truncated && json.Unmarshal(res.body, &ack) == nil && ack.Code != nil
	if res.status >= 400 && res.status < 500 {
		// The remote explicitly refused the upload at HTTP level.
		return "", fmt.Errorf("%s: %w status=%d code=%s", op, ErrArtifactRejected, res.status, codeStr)
	}
	if res.status != http.StatusOK {
		return "", fmt.Errorf("%s: upload not confirmed status=%d code=%s", op, res.status, codeStr)
	}
	if res.truncated || !strictOK {
		if probeOK && probeCode != nil && *probeCode != 0 {
			return "", fmt.Errorf("%s: %w status=%d code=%d", op, ErrArtifactRejected, res.status, *probeCode)
		}
		return "", fmt.Errorf("%s: upload not confirmed status=%d code=%s", op, res.status, codeStr)
	}
	code := *ack.Code
	if authInvalidCode(code) {
		c.tokens.invalidateIf(res.usedToken)
	}
	if code != 0 {
		return "", fmt.Errorf("%s: %w status=%d code=%d", op, ErrArtifactRejected, res.status, code)
	}
	key := ""
	if ack.Data != nil {
		if ack.Data.ImageKey != nil {
			key = *ack.Data.ImageKey
		}
		if ack.Data.FileKey != nil {
			key = *ack.Data.FileKey
		}
	}
	if key == "" || !validResourceSegment(key) {
		return "", fmt.Errorf("%s: no resource key in reply status=%d code=%d", op, res.status, code)
	}
	return key, nil
}

// ReplyArtifact delivers one artifact into the original topic as a single
// gated thread reply. kind selects the payload: "text" sends value as the
// message text exactly as SendText would render it (at-markup escaped,
// length-clipped); "image" and "file" send value as the previously uploaded
// image_key / file_key. The dispatch is the same strict one-request gated
// exchange as every other write (no SDK retry loop, no redirects), and
// success requires an explicit code==0, a well-formed message_id and a
// receipt whose root_id equals the requested topic root; the thread id and
// the server delivery time are recorded in the returned receipt. A definite
// refusal (explicit business rejection at HTTP 200 or an HTTP 4xx status)
// wraps ErrArtifactRejected; timeouts, 5xx and malformed acknowledgements
// are unknown outcomes — never rejections — and are settled by read-only
// verification, not by resending.
func (c *Client) ReplyArtifact(ctx context.Context, root, key, kind, value string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	const op = "feishu reply artifact"
	if value == "" {
		return SentMessage{}, fmt.Errorf("%s: empty value", op)
	}
	var content string
	switch kind {
	case "text":
		payload, err := json.Marshal(map[string]string{"text": textWithMentions(value, nil)})
		if err != nil {
			return SentMessage{}, fmt.Errorf("%s: encode content", op)
		}
		content = string(payload)
	case "image", "file":
		if !validResourceSegment(value) {
			return SentMessage{}, fmt.Errorf("%s: invalid resource key", op)
		}
		field := "image_key"
		if kind == "file" {
			field = "file_key"
		}
		payload, err := json.Marshal(map[string]string{field: value})
		if err != nil {
			return SentMessage{}, fmt.Errorf("%s: encode content", op)
		}
		content = string(payload)
	default:
		return SentMessage{}, fmt.Errorf("%s: unsupported kind %q", op, kind)
	}
	res, err := c.exchangeThreadReply(ctx, op, root, key, kind, content, beforeDispatch)
	if err != nil {
		return SentMessage{}, err
	}
	return c.artifactReplyAck(op, root, res)
}

// artifactReplyAck classifies one thread-reply acknowledgement for an
// artifact. Definite refusals wrap ErrArtifactRejected; everything else is
// an unknown outcome ("not confirmed") that never claims the message was or
// was not sent. Success additionally requires a well-formed message_id and
// a receipt root identical to the requested topic root.
func (c *Client) artifactReplyAck(op, root string, res exchangeResult) (SentMessage, error) {
	var ack struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	codeStr := "unknown"
	if probeOK && probeCode != nil {
		codeStr = strconv.Itoa(*probeCode)
	}
	if res.truncated || json.Unmarshal(res.body, &ack) != nil || ack.Code == nil {
		return SentMessage{}, fmt.Errorf("%s: reply not confirmed status=%d code=%s", op, res.status, codeStr)
	}
	code := *ack.Code
	if res.status == http.StatusOK && authInvalidCode(code) {
		c.tokens.invalidateIf(res.usedToken)
	}
	if res.status >= 400 && res.status < 500 {
		// The remote explicitly refused the reply at HTTP level.
		return SentMessage{}, fmt.Errorf("%s: %w status=%d code=%s", op, ErrArtifactRejected, res.status, codeStr)
	}
	if res.status != http.StatusOK {
		return SentMessage{}, fmt.Errorf("%s: reply not confirmed status=%d code=%s", op, res.status, codeStr)
	}
	if code != 0 {
		return SentMessage{}, fmt.Errorf("%s: %w status=%d code=%d", op, ErrArtifactRejected, res.status, code)
	}
	var receipt struct {
		MessageID  string `json:"message_id"`
		RootID     string `json:"root_id"`
		ThreadID   string `json:"thread_id"`
		CreateTime string `json:"create_time"`
	}
	if json.Unmarshal(ack.Data, &receipt) != nil || !validMessageID(receipt.MessageID) {
		return SentMessage{}, fmt.Errorf("%s: missing message id status=%d code=%d", op, res.status, code)
	}
	if receipt.RootID != root {
		return SentMessage{}, fmt.Errorf("%s: reply root mismatch status=%d code=%d", op, res.status, code)
	}
	sent := SentMessage{MessageID: receipt.MessageID, RootID: receipt.RootID, ThreadID: receipt.ThreadID}
	if ms, err := strconv.ParseInt(strings.TrimSpace(receipt.CreateTime), 10, 64); err == nil && ms > 0 {
		sent.SentAtMS = ms
	}
	return sent, nil
}

// FindArtifactReply performs the read-only after-the-fact verification for a
// lost artifact reply receipt: it lists the latest page of the topic thread
// (page_size=50, newest first) and looks for exactly one message that this
// bot itself sent into this chat/topic with the requested kind and an
// exactly matching content — rendered text for "text" (the identical form
// ReplyArtifact produces), or the exact resource key for "image"/"file" —
// created no earlier than sinceMS, not deleted and not edited. Similar
// texts, other bots, other topics, deleted or edited messages are never
// accepted; two or more equally valid candidates, incomplete pagination
// (has_more) or any missing evidence return found=false with no error — a
// verification that cannot affirm never guesses and never writes back.
// When thread is empty, the root message is read first to discover the
// topic id, refusing evidence whose chat does not match.
func (c *Client) FindArtifactReply(ctx context.Context, chat, root, thread, kind, value string, sinceMS int64) (SentMessage, bool, error) {
	const op = "feishu find artifact reply"
	if chat == "" {
		return SentMessage{}, false, fmt.Errorf("%s: empty chat id", op)
	}
	if !validMessageID(root) {
		return SentMessage{}, false, fmt.Errorf("%s: invalid root message id", op)
	}
	// Thread ids carry the omt_ shape, not the om_ message-id shape; they
	// only need to be a safe single URL segment / query value.
	if thread != "" && !validResourceSegment(thread) {
		return SentMessage{}, false, fmt.Errorf("%s: invalid thread id", op)
	}
	switch kind {
	case "text", "image", "file":
	default:
		return SentMessage{}, false, fmt.Errorf("%s: unsupported kind %q", op, kind)
	}
	if value == "" {
		return SentMessage{}, false, fmt.Errorf("%s: empty value", op)
	}
	if thread == "" {
		res, err := c.artifactExchange(ctx, op, http.MethodGet, "/open-apis/im/v1/messages/"+url.PathEscape(root), "", nil, artifactReadTimeout)
		if err != nil {
			return SentMessage{}, false, err
		}
		item, err := c.artifactSingleRead(op, res)
		if err != nil {
			return SentMessage{}, false, err
		}
		if item.MessageID != root || item.ThreadID == "" || item.ChatID != chat {
			// No trustworthy topic evidence on the root message.
			return SentMessage{}, false, nil
		}
		thread = item.ThreadID
	}
	query := url.Values{
		"container_id_type": []string{"thread"},
		"container_id":      []string{thread},
		"page_size":         []string{"50"},
		"sort_type":         []string{"ByCreateTimeDesc"},
	}.Encode()
	res, err := c.artifactExchange(ctx, op, http.MethodGet, "/open-apis/im/v1/messages?"+query, "", nil, artifactReadTimeout)
	if err != nil {
		return SentMessage{}, false, err
	}
	var env struct {
		Code *int `json:"code"`
		Data *struct {
			HasMore bool           `json:"has_more"`
			Items   []artifactItem `json:"items"`
		} `json:"data"`
	}
	// Read-only verification is only evidence at HTTP 200: a 5xx or any
	// other status can never confirm or refute a hit, whatever its body says.
	if res.status != http.StatusOK || res.truncated || json.Unmarshal(res.body, &env) != nil || env.Code == nil || *env.Code != 0 || env.Data == nil {
		return SentMessage{}, false, fmt.Errorf("%s: list not confirmed status=%d code=%s", op, res.status, probeCodeStr(res))
	}
	if env.Data.HasMore {
		// Incomplete evidence: a match could sit in the unseen portion.
		return SentMessage{}, false, nil
	}
	var hits []SentMessage
	seen := map[string]bool{}
	for _, item := range env.Data.Items {
		receipt, ok := c.artifactReplyMatches(item, chat, root, thread, kind, value, sinceMS)
		if !ok || seen[receipt.MessageID] {
			continue
		}
		seen[receipt.MessageID] = true
		hits = append(hits, receipt)
	}
	if len(hits) != 1 {
		// Zero hits or several equally valid candidates: never affirm.
		return SentMessage{}, false, nil
	}
	return hits[0], true, nil
}

// artifactSingleRead strictly decodes the single-item message read used for
// topic discovery; anything but an explicit code==0 with exactly one item is
// a read that cannot be trusted.
func (c *Client) artifactSingleRead(op string, res artifactResult) (artifactItem, error) {
	var env struct {
		Code *int `json:"code"`
		Data *struct {
			Items []artifactItem `json:"items"`
		} `json:"data"`
	}
	// Same HTTP-200-only rule as the list read: the root message is topic
	// evidence exclusively when the read itself succeeded at HTTP 200.
	if res.status != http.StatusOK || res.truncated || json.Unmarshal(res.body, &env) != nil || env.Code == nil || *env.Code != 0 || env.Data == nil || len(env.Data.Items) != 1 {
		return artifactItem{}, fmt.Errorf("%s: root read not confirmed status=%d code=%s", op, res.status, probeCodeStr(res))
	}
	return env.Data.Items[0], nil
}

// probeCodeStr renders the bounded plain-parse semantic code (or unknown)
// for error lines, never raw body text.
func probeCodeStr(res artifactResult) string {
	code, ok := probeSemanticCode(res.body, res.truncated)
	if !ok || code == nil {
		return "unknown"
	}
	return strconv.Itoa(*code)
}

// artifactReplyMatches applies the strict hit rules to one listed item.
// Only a message this exact bot app sent (sender_type=app, id == appID)
// into the expected chat/topic/root, not deleted and not edited, with the
// expected msg_type, a parseable creation time within the requested window
// and an exactly matching deserialized body counts as evidence.
func (c *Client) artifactReplyMatches(item artifactItem, chat, root, thread, kind, value string, sinceMS int64) (SentMessage, bool) {
	if item.Deleted || item.Updated || !validMessageID(item.MessageID) {
		return SentMessage{}, false
	}
	if item.Sender.SenderType != "app" || item.Sender.ID == "" || item.Sender.ID != c.appID {
		return SentMessage{}, false
	}
	if item.ChatID != chat || item.RootID != root || item.ThreadID != thread || item.MsgType != kind {
		return SentMessage{}, false
	}
	ms, err := strconv.ParseInt(strings.TrimSpace(item.CreateTime), 10, 64)
	if err != nil || ms <= 0 || ms < sinceMS {
		return SentMessage{}, false
	}
	contentOK := false
	switch kind {
	case "text":
		var content struct {
			Text string `json:"text"`
		}
		contentOK = json.Unmarshal([]byte(item.Body.Content), &content) == nil &&
			content.Text == textWithMentions(value, nil)
	case "image":
		var content struct {
			ImageKey string `json:"image_key"`
		}
		contentOK = json.Unmarshal([]byte(item.Body.Content), &content) == nil &&
			content.ImageKey == value
	case "file":
		var content struct {
			FileKey string `json:"file_key"`
		}
		contentOK = json.Unmarshal([]byte(item.Body.Content), &content) == nil &&
			content.FileKey == value
	}
	if !contentOK {
		return SentMessage{}, false
	}
	return SentMessage{MessageID: item.MessageID, RootID: root, ThreadID: thread, SentAtMS: ms}, true
}
