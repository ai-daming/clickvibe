package connector

// Media intake for the standalone Feishu client: parse resource references out
// of message content, download them read-only from the legacy resources
// endpoint, and send them back by uploading the bytes then replying in-thread.
// Adapted from main's former feishu-bridge internal/feishu/{parse,artifact,download}.go;
// no local writes, no retries, no redirects, bounded and redacted errors.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"
)

// fsResource is one attachment reference parsed out of a message.
type fsResource struct {
	Kind string // image | file | audio | media
	Key  string // Feishu resource key
	Name string // display name, may be empty
}

// resourceKeyRe bounds Feishu resource keys to a safe path/param segment,
// so traversal or injection into the resource URL is impossible.
// (source: main former feishu-bridge internal/feishu/download.go)
var resourceKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// validResourceSegment reports whether s is safe as a URL path segment.
func validResourceSegment(s string) bool { return resourceKeyRe.MatchString(s) }

// canonicalImageExt maps a sniffed MIME to a canonical extension for real
// PNG/JPEG/GIF/WebP only. (source: main artifact.go)
func canonicalImageExt(mimeType string) (string, bool) {
	switch {
	case strings.HasPrefix(mimeType, "image/png"):
		return ".png", true
	case strings.HasPrefix(mimeType, "image/jpeg"):
		return ".jpeg", true
	case strings.HasPrefix(mimeType, "image/gif"):
		return ".gif", true
	case strings.HasPrefix(mimeType, "image/webp"):
		return ".webp", true
	}
	return "", false
}

// fsSanitizeName strips path components and control characters (CRLF
// included) so a display name can never smuggle separators or newlines.
func fsSanitizeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	if name == "." || name == ".." || name == "/" {
		return ""
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// fsContent extracts the plain text and attachment resources of a message.
// text messages reuse fsText; post messages are walked for title, body text
// and every inline image/file/audio/media key; standalone image, file, audio and media messages return a single resource.
func fsContent(kind, content string) (string, []fsResource) {
	if kind == "text" {
		return fsText(kind, content), nil
	}
	var raw any
	if err := json.Unmarshal([]byte(content), &raw); err != nil {
		return "", nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return "", nil
	}
	switch kind {
	case "image":
		key := fsObjStr(obj, "image_key")
		if key == "" {
			return "", nil
		}
		return "", []fsResource{{Key: key, Kind: "image"}}
	case "file":
		key := fsObjStr(obj, "file_key")
		if key == "" {
			return "", nil
		}
		return "", []fsResource{{Key: key, Kind: "file", Name: fsObjStr(obj, "file_name")}}
	case "audio":
		key := fsObjStr(obj, "file_key")
		if key == "" {
			return "", nil
		}
		// A voice note carries no display name; it is named at download time.
		return "", []fsResource{{Key: key, Kind: "audio"}}
	case "media":
		key := fsObjStr(obj, "file_key")
		if key == "" {
			return "", nil
		}
		// image_key is the poster frame of a screen recording, never an
		// attachment of its own, so it does not become a resource.
		return "", []fsResource{{Key: key, Kind: "media", Name: fsObjStr(obj, "file_name")}}
	case "post":
		return fsParsePost(obj)
	default:
		// Merged-forward, cards, anything else: unsupported. Payload is
		// deliberately not surfaced.
		return "", nil
	}
}

// fsStr is a safe string coercion from a decoded JSON value.
func fsStr(v any) string {
	s, _ := v.(string)
	return s
}

func fsObjStr(obj map[string]any, key string) string {
	return fsStr(obj[key])
}

// fsSortedMapKeys returns object keys in sorted order so map iteration can
// never make parsing non-deterministic. (source: main parse.go)
func fsSortedMapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// fsSortedLocaleKeys returns sorted locale keys whose values are objects.
func fsSortedLocaleKeys(obj map[string]any) []string {
	var keys []string
	for k, v := range obj {
		if _, ok := v.(map[string]any); ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// fsParsePost walks a rich-text (post) payload, capturing title, body/link
// text runs and every inline resource key. Accepts both the receive shape
// {"title":...,"content":[[...]]} and locale-nested shapes; en_us is
// preferred, otherwise the lexicographically smallest locale key.
// (source: main parse.go parsePost, adapted to fsResource + mention stripping)
func fsParsePost(obj map[string]any) (string, []fsResource) {
	body := obj
	if _, hasContent := obj["content"]; !hasContent {
		locales := fsSortedLocaleKeys(obj)
		if len(locales) > 0 {
			chosen := ""
			for _, k := range locales {
				if _, ok := obj[k].(map[string]any); ok {
					chosen = k
					if k == "en_us" {
						break
					}
				}
			}
			if chosen == "" {
				chosen = locales[0]
			}
			if inner, ok := obj[chosen].(map[string]any); ok {
				body = inner
			}
		}
	}

	title := fsObjStr(body, "title")

	var b strings.Builder
	var resources []fsResource
	seenKeys := map[string]bool{}
	seenFiles := map[string]bool{}

	var walk func(node any)
	walk = func(node any) {
		switch t := node.(type) {
		case []any:
			paragraphs := false
			for _, e := range t {
				if _, ok := e.([]any); ok {
					paragraphs = true
					break
				}
			}
			for i, e := range t {
				walk(e)
				if paragraphs && i < len(t)-1 {
					b.WriteString("\n")
				}
			}
		case map[string]any:
			switch tag := fsStr(t["tag"]); tag {
			case "text", "md":
				b.WriteString(fsStr(t["text"]))
			case "a":
				if s := fsStr(t["text"]); s != "" {
					b.WriteString(s)
				} else {
					b.WriteString(fsStr(t["href"]))
				}
			case "code_block":
				b.WriteString(fsStr(t["text"]))
			case "img", "image":
				if key := fsStr(t["image_key"]); key != "" && !seenKeys[key] {
					seenKeys[key] = true
					resources = append(resources, fsResource{Key: key, Kind: "image"})
				}
			case "file":
				if key := fsStr(t["file_key"]); key != "" && !seenFiles[key] {
					seenFiles[key] = true
					resources = append(resources, fsResource{Key: key, Kind: "file", Name: fsStr(t["file_name"])})
				}
			case "media", "audio":
				// Inline voice notes and video blocks carry the payload under
				// file_key; their image_key is only the poster frame.
				if key := fsStr(t["file_key"]); key != "" && !seenFiles[key] {
					seenFiles[key] = true
					kind := "media"
					if tag == "audio" {
						kind = "audio"
					}
					resources = append(resources, fsResource{Key: key, Kind: kind, Name: fsStr(t["file_name"])})
				}
			}
			for _, k := range fsSortedMapKeys(t) {
				walk(t[k])
			}
		}
	}
	walk(body["content"])

	text := fsStripMention(strings.TrimSpace(b.String()))
	if title != "" {
		if text != "" {
			text = title + "\n" + text
		} else {
			text = title
		}
	}
	if len([]rune(text)) > fsMaxContentRunes {
		text = clipRunes(text, fsMaxContentRunes)
	}
	return text, resources
}

const fsMediaMaxBytes = 30 << 20 // main artifact.go: maxArtifactBytes, per upload

// download fetches one media resource via a read-only GET on the legacy
// resources endpoint. limit is the caller-provided size cap (>0). Redirects
// are refused at the transport level; the response must be 200 with a
// non-empty body within the limit. No bytes are written locally.
func (c *fsClient) download(ctx context.Context, msgID string, r fsResource, limit int64) (name, mimeType string, data []byte, err error) {
	const phase = "feishu download"
	if limit <= 0 {
		return "", "", nil, failf(phase, "非法的大小限制")
	}
	if !validResourceSegment(msgID) {
		return "", "", nil, failf(phase, "非法的消息 ID")
	}
	if r.Key == "" || !validResourceSegment(r.Key) {
		return "", "", nil, failf(phase, "非法的资源 key")
	}
	switch r.Kind {
	case "image", "file", "audio", "media":
	default:
		return "", "", nil, failf(phase, "不支持的资源类型")
	}
	tok, err := c.accessToken(ctx)
	if err != nil {
		return "", "", nil, err
	}
	// Feishu serves voice notes and screen recordings through type=file;
	// only genuine images use type=image.
	resourceType := "file"
	if r.Kind == "image" {
		resourceType = "image"
	}
	u := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		c.base, msgID, r.Key, url.QueryEscape(resourceType))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", nil, failf(phase, "构造请求失败")
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	res, err := c.mediaRequest(req, phase)
	if err != nil {
		return "", "", nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", "", nil, failf(phase, "http %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return "", "", nil, causef(phase, c.secrets, err)
	}
	if int64(len(body)) > limit {
		return "", "", nil, failf(phase, "响应超过大小限制")
	}
	if len(body) == 0 {
		return "", "", nil, failf(phase, "响应为空")
	}

	if mediaEnvelopeError(res.Header, body) {
		return "", "", nil, failf(phase, "飞书拒绝资源下载")
	}
	head := body
	if len(head) > 512 {
		head = head[:512]
	}
	sniffed := http.DetectContentType(head)

	if r.Kind == "image" {
		// Only real PNG/JPEG/GIF/WebP bytes are accepted for image kind.
		ext, ok := canonicalImageExt(sniffed)
		if !ok {
			return "", "", nil, failf(phase, "图片内容不是受支持的格式")
		}
		return "image" + ext, sniffed, body, nil
	}

	// Non-image resource: keep the original name without path or newlines,
	// fall back to Content-Disposition, then to a default name.
	name = fsSanitizeName(r.Name)
	if name == "" {
		name = fsSanitizeName(fsCDAckFilename(res.Header.Get("Content-Disposition")))
	}
	if name == "" {
		name = "file"
	}
	mimeType = strings.TrimSpace(strings.SplitN(res.Header.Get("Content-Type"), ";", 2)[0])
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	return name, mimeType, body, nil
}

// fsCDAckFilename extracts the filename parameter of a Content-Disposition
// header, or "" when absent or unparseable.
func fsCDAckFilename(header string) string {
	if header == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(header); err == nil {
		return params["filename"]
	}
	return ""
}

// sendMedia uploads the bytes (as a real image when the sniffed bytes are a
// genuine PNG/JPEG/GIF/WebP, otherwise as a file) and then posts one
// in-thread reply on the original topic referencing the uploaded key.
// Single attempt per HTTP operation; no retries.
func (c *fsClient) sendMedia(ctx context.Context, root, key, name, mimeType string, data []byte) error {
	_, _, err := c.sendMediaReceipt(ctx, root, key, name, mimeType, data)
	return err
}

// sendMediaReceipt is sendMedia plus the platform receipts #638 preserves:
// the uploaded resource key (when the upload succeeded) and the reply's
// echoed message id (when the provider returned one). A transport/HTTP/body
// failure after a request may have reached the provider is an unknown
// outcome, never a definite non-send; the wrapper above keeps the original
// error surface for existing callers.
func (c *fsClient) sendMediaReceipt(ctx context.Context, root, key, name, mimeType string, data []byte) (uploadKey, messageID string, err error) {
	const phase = "feishu sendMedia"
	if !validResourceSegment(root) {
		return "", "", failf(phase, "非法的消息 ID")
	}
	if key == "" {
		return "", "", failf(phase, "缺少回复去重标识")
	}
	if len(data) == 0 {
		return "", "", failf(phase, "空的媒体内容")
	}
	if len(data) > fsMediaMaxBytes {
		return "", "", failf(phase, "媒体超过大小限制")
	}
	name = fsSanitizeName(name)
	if len(name) > 255 {
		return "", "", failf(phase, "附件名超过长度限制")
	}
	if name == "" {
		name = "file"
	}

	// Classify by the real bytes, never by the caller-supplied MIME.
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	sniffed := http.DetectContentType(head)
	_, isImage := canonicalImageExt(sniffed)

	tok, err := c.accessToken(ctx)
	if err != nil {
		return "", "", err
	}

	// Upload: multipart image or file, mirroring the production bridge.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	uploadPath := "/open-apis/im/v1/images"
	field := "image"
	keyField := "image_key"
	if isImage {
		if err := mw.WriteField("image_type", "message"); err != nil {
			return "", "", failf(phase, "编码表单失败")
		}
	} else {
		uploadPath = "/open-apis/im/v1/files"
		field = "file"
		keyField = "file_key"
		if err := mw.WriteField("file_type", "stream"); err != nil {
			return "", "", failf(phase, "编码表单失败")
		}
		if err := mw.WriteField("file_name", name); err != nil {
			return "", "", failf(phase, "编码表单失败")
		}
	}
	part, err := mw.CreateFormFile(field, name)
	if err != nil {
		return "", "", failf(phase, "编码表单失败")
	}
	if _, err := part.Write(data); err != nil {
		return "", "", failf(phase, "编码表单失败")
	}
	if err := mw.Close(); err != nil {
		return "", "", failf(phase, "编码表单失败")
	}

	uploadKey, err = c.fsUpload(ctx, tok, uploadPath, keyField, mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return "", "", err
	}

	// Reply on the original topic referencing the uploaded key. The content
	// field is the serialized {"image_key":...}/{"file_key":...} string.
	msgType := "image"
	if !isImage {
		msgType = "file"
	}
	content, _ := json.Marshal(map[string]string{keyField: uploadKey})
	payload, _ := json.Marshal(map[string]any{
		"msg_type":        msgType,
		"content":         string(content),
		"reply_in_thread": true,
		"uuid":            replyUUID(key),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/open-apis/im/v1/messages/"+url.PathEscape(root)+"/reply", bytes.NewReader(payload))
	if err != nil {
		return uploadKey, "", failf("feishu reply", "构造请求失败")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := c.mediaRequest(req, "feishu reply")
	if err != nil {
		return uploadKey, "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		return uploadKey, "", unknownFailf("feishu reply", "响应读取失败或过长")
	}
	if res.StatusCode != http.StatusOK {
		return uploadKey, "", unknownFailf("feishu reply", "http %d", res.StatusCode)
	}
	var ack struct {
		Code *int `json:"code"`
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return uploadKey, "", unknownFailf("feishu reply", "响应不是有效 JSON")
	}
	if ack.Code == nil || *ack.Code != 0 {
		return uploadKey, "", failf("feishu reply", "回复失败")
	}
	return uploadKey, ack.Data.MessageID, nil
}

// fsUpload performs the single-attempt multipart upload and returns the
// uploaded resource key. HTTP 200 with code==0 and a valid key is required.
func (c *fsClient) fsUpload(ctx context.Context, tok, uploadPath, keyField, contentType string, body []byte) (string, error) {
	const phase = "feishu sendMedia 上传"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+uploadPath, bytes.NewReader(body))
	if err != nil {
		return "", failf(phase, "构造请求失败")
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+tok)

	res, err := c.mediaRequest(req, phase)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, (64<<10)+1))
	if err != nil || len(raw) > 64<<10 {
		return "", unknownFailf(phase, "响应读取失败或过长")
	}
	if res.StatusCode != http.StatusOK {
		return "", unknownFailf(phase, "http %d", res.StatusCode)
	}
	var ack struct {
		Code *int `json:"code"`
		Data map[string]any
	}
	if err := json.Unmarshal(raw, &ack); err != nil {
		return "", unknownFailf(phase, "响应不是有效 JSON")
	}
	if ack.Code == nil || *ack.Code != 0 {
		return "", failf(phase, "上传失败")
	}
	key, _ := ack.Data[keyField].(string)
	if key == "" || !validResourceSegment(key) {
		return "", failf(phase, "响应缺少合法的资源 key")
	}
	return key, nil
}

func (c *fsClient) mediaRequest(req *http.Request, phase string) (*http.Response, error) {
	client := *c.http
	// Match the main bridge's media budgets. A file transfer can outlast
	// the short JSON reply timeout.
	if req.Method == http.MethodGet {
		client.Timeout = 30 * time.Second
	} else if strings.HasPrefix(req.Header.Get("Content-Type"), "multipart/") {
		client.Timeout = 60 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := client.Do(req)
	if err != nil {
		ctxErr := req.Context().Err()
		switch {
		case errors.Is(ctxErr, context.Canceled), errors.Is(err, context.Canceled):
			return nil, unknownFailf(phase, "canceled")
		case errors.Is(ctxErr, context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
			return nil, unknownFailf(phase, "timeout")
		default:
			return nil, unknownFailf(phase, "request failed")
		}
	}
	return resp, nil
}

func mediaEnvelopeError(header http.Header, body []byte) bool {
	ct := header.Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		return false
	}
	if strings.Contains(header.Get("Content-Disposition"), "attachment") {
		return false
	}
	var env struct {
		Code *int `json:"code"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return false
	}
	return env.Code != nil && *env.Code != 0
}

// sendMediaOpenID uploads the original bytes and sends them privately to
// the user's open_id (never into a group topic). Used only for explicit
// owner archive retrieval (#641); failures carry the bounded phase cause.
func (c *fsClient) sendMediaOpenID(ctx context.Context, openID, key, name, mimeType string, data []byte) error {
	const phase = "feishu archive media"
	if !validResourceSegment(openID) {
		return failf(phase, "非法的 OPEN_ID")
	}
	if key == "" {
		return failf(phase, "缺少去重标识")
	}
	if len(data) == 0 {
		return failf(phase, "空的媒体内容")
	}
	if len(data) > fsMediaMaxBytes {
		return failf(phase, "媒体超过大小限制")
	}
	name = fsSanitizeName(name)
	if len(name) > 255 {
		return failf(phase, "附件名超过长度限制")
	}
	if name == "" {
		name = "file"
	}
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	sniffed := http.DetectContentType(head)
	_, isImage := canonicalImageExt(sniffed)
	tok, err := c.accessToken(ctx)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	uploadPath := "/open-apis/im/v1/images"
	field := "image"
	keyField := "image_key"
	if isImage {
		if err := mw.WriteField("image_type", "message"); err != nil {
			return failf(phase, "编码表单失败")
		}
	} else {
		uploadPath = "/open-apis/im/v1/files"
		field = "file"
		keyField = "file_key"
		if err := mw.WriteField("file_type", "stream"); err != nil {
			return failf(phase, "编码表单失败")
		}
		if err := mw.WriteField("file_name", name); err != nil {
			return failf(phase, "编码表单失败")
		}
	}
	part, err := mw.CreateFormFile(field, name)
	if err != nil {
		return failf(phase, "编码表单失败")
	}
	if _, err := part.Write(data); err != nil {
		return failf(phase, "编码表单失败")
	}
	if err := mw.Close(); err != nil {
		return failf(phase, "编码表单失败")
	}
	uploadKey, err := c.fsUpload(ctx, tok, uploadPath, keyField, mw.FormDataContentType(), buf.Bytes())
	if err != nil {
		return err
	}
	msgType := "image"
	if !isImage {
		msgType = "file"
	}
	content, _ := json.Marshal(map[string]string{keyField: uploadKey})
	payload, _ := json.Marshal(map[string]any{
		"receive_id": openID,
		"msg_type":   msgType,
		"content":    string(content),
		"uuid":       replyUUID(key),
	})
	_, err = c.send(ctx, phase, http.MethodPost,
		"/open-apis/im/v1/messages?receive_id_type=open_id", payload)
	return err
}
