package feishu

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ErrAttachmentTooLarge is returned when an attachment exceeds maxBytes.
// Callers (intake) use it to send the human-friendly oversized-attachment
// prompt instead of crashing.
var ErrAttachmentTooLarge = errors.New("feishu attachment exceeds size limit")

// ErrNotRealImage is returned when a resource downloaded as "image" is not
// actually a recognizable PNG/JPEG/GIF/WebP image.
var ErrNotRealImage = errors.New("feishu download: payload is not a real image")

const (
	tokenPath = "/open-apis/auth/v3/tenant_access_token/internal"
	expiryGap = 60 * time.Second

	downloadTimeout = 60 * time.Second
	sniffLen        = 512

	// maxTokenAckBytes bounds how much of a token response body is ever
	// read for parsing.
	maxTokenAckBytes = 1 << 20
)

// tokenEnvelope is the bounded Feishu token endpoint envelope; Code is a
// pointer so an absent or malformed semantic code stays distinguishable
// from an explicit code=0.
type tokenEnvelope struct {
	Code              *int   `json:"code"`
	TenantAccessToken string `json:"tenant_access_token"`
	Expire            int64  `json:"expire"`
}

// resourceKeyRe restricts resource/message-id path segments to strictly safe
// characters, so traversal or injection into the resource URL is impossible.
var resourceKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// validResourceSegment reports whether s is safe as a URL path segment.
func validResourceSegment(s string) bool { return resourceKeyRe.MatchString(s) }

// newDownloadHTTPClient builds a bounded download client: finite timeout,
// and a redirect policy that refuses cross-domain or secret-bearing redirect
// targets before any request (and therefore before auth headers are sent) to
// the new location.
func newDownloadHTTPClient(injected *http.Client, domain string) *http.Client {
	host := ""
	if u, err := url.Parse(domain); err == nil {
		host = u.Host
	}
	tr := http.DefaultTransport
	if injected != nil && injected.Transport != nil {
		tr = injected.Transport
	}
	return &http.Client{
		Transport: tr,
		Timeout:   downloadTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) == 0 {
				return nil
			}
			// Same-host only: never follow cross-domain redirects.
			if host != "" && req.URL.Host != host {
				return http.ErrUseLastResponse
			}
			if req.URL.User != nil {
				return fmt.Errorf("feishu download: redirect carries credentials")
			}
			q := req.URL.RawQuery
			if strings.Contains(strings.ToLower(q), "secret") || strings.Contains(strings.ToLower(q), "app_secret") {
				return fmt.Errorf("feishu download: redirect carries secret")
			}
			return nil
		},
	}
}

// tokenCache is the small tenant_access_token cache — the single credential
// source per client. It serves the raw HTTP download path, the strict
// single-write exchange paths (dynamic reactions, all card PATCHes) and,
// via an explicit larkcore.WithTenantAccessToken, every SDK-backed IM call
// (text sends, SDK reactions, card reply) on the token-cache-disabled SDK
// service — one credential source per client, so a cold-start sequence of
// any mix of those calls authenticates exactly once and no SDK operation
// can create a second cache or auth request. It mirrors the SDK's internal
// token endpoint contract and reuses the injected HTTPClient (with a finite
// timeout fallback) so tests can mock the token endpoint.
type tokenCache struct {
	appID      string
	appSecret  string
	domain     string
	httpClient *http.Client

	mu       sync.Mutex
	token    string
	expireAt time.Time
}

func newTokenCache(appID, appSecret, domain string, hc *http.Client) *tokenCache {
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &tokenCache{appID: appID, appSecret: appSecret, domain: domain, httpClient: hc}
}

// authInvalidCode reports the Feishu semantic codes that explicitly refuse
// the supplied tenant credential (99991663 invalid, 99991671 invalid access
// token). Callers use it to drop the local cached credential so the next
// independent operation refreshes it; the failed operation itself is never
// retried, no request is issued, and ambiguous (missing or unparseable code)
// responses never invalidate.
func authInvalidCode(code int) bool {
	switch code {
	case 99991663, 99991671:
		return true
	}
	return false
}

// invalidateIf drops the cached credential only when it is still exactly
// the one that was used and explicitly refused, so a newer refresh is never
// evicted. It never issues requests and never retries anything.
func (t *tokenCache) invalidateIf(used string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if used != "" && t.token == used {
		t.token = ""
		t.expireAt = time.Time{}
	}
}

func (t *tokenCache) get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.token != "" && time.Now().Before(t.expireAt) {
		return t.token, nil
	}
	body, err := json.Marshal(map[string]string{"app_id": t.appID, "app_secret": t.appSecret})
	if err != nil {
		return "", fmt.Errorf("feishu token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(t.domain, "/")+tokenPath, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("feishu token: bad request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.httpClient.Do(req)
	if err != nil {
		// Typed, bounded, single-line cause (refused/reset/timeout/dns/tls),
		// wrapped so the root cause stays errors.Is-inspectable; the raw
		// net/http error text (URLs, dial details, credentials) is never
		// echoed.
		return "", &transportError{op: "feishu token", reason: reactionTransportCause(err), err: err}
	}
	defer resp.Body.Close()
	// Bounded read: a body I/O failure is typed (known HTTP status kept
	// alongside the errors.Is-inspectable cause, no body bytes echoed and no
	// code guessed from an incomplete body); invalid JSON and oversized
	// bodies are a separate safe category.
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxTokenAckBytes+1))
	if readErr != nil {
		return "", &transportError{op: "feishu token", reason: "read failed: " + reactionTransportCause(readErr), status: resp.StatusCode, err: readErr}
	}
	status := resp.StatusCode
	rejected := status < 200 || status >= 300
	oversized := len(body) > maxTokenAckBytes
	// The semantic code is decoded independently of the rest of the bounded
	// envelope via the shared semantic probe (probeSemanticCode), so a
	// wrong-typed unrelated field (expire, token, …) cannot mask a known
	// numeric code; truncated, oversized or unparseable bodies never yield a
	// guessed code. Success still requires the full envelope to decode
	// strictly.
	probeCode, probeOK := probeSemanticCode(body, oversized)
	code := "unknown"
	if probeCode != nil {
		code = strconv.Itoa(*probeCode)
	}
	switch {
	case rejected:
		return "", fmt.Errorf("feishu token: rejected status=%d code=%s", status, code)
	case oversized:
		return "", fmt.Errorf("feishu token: oversize status=%d code=unknown", status)
	case !probeOK || probeCode == nil:
		// An absent or malformed semantic code stays "unknown": it must
		// never be mistaken for the explicit success code=0.
		return "", fmt.Errorf("feishu token: malformed status=%d code=%s", status, code)
	case *probeCode != 0:
		return "", fmt.Errorf("feishu token: rejected status=%d code=%s", status, code)
	}
	var data tokenEnvelope
	if json.Unmarshal(body, &data) != nil {
		return "", fmt.Errorf("feishu token: malformed status=%d code=%s", status, code)
	}
	if data.TenantAccessToken == "" {
		// Explicit success code but no usable token: distinct safe
		// diagnostic. Nothing is cached on any failure path.
		return "", fmt.Errorf("feishu token: missing access token status=%d code=%s", status, code)
	}
	ttl := time.Duration(data.Expire) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	t.token = data.TenantAccessToken
	t.expireAt = time.Now().Add(ttl - expiryGap)
	return t.token, nil
}

// canonicalImageExt maps a sniffed MIME type to a canonical file extension.
func canonicalImageExt(mime string) (string, bool) {
	switch {
	case strings.HasPrefix(mime, "image/png"):
		return ".png", true
	case strings.HasPrefix(mime, "image/jpeg"):
		return ".jpeg", true
	case strings.HasPrefix(mime, "image/gif"):
		return ".gif", true
	case strings.HasPrefix(mime, "image/webp"):
		return ".webp", true
	}
	return "", false
}

// Download streams the message resource (image, file, audio voice note or
// media screen recording) to destDir with bounded reads (never buffering the
// full body in memory), safe filenames and path segments that cannot
// traverse, an atomic temp+rename write and cleanup on failure. Image
// resources are content-sniffed and saved with a canonical image extension;
// mislabeled non-image bytes are refused. Audio and media resources are
// content-sniffed to record an honest ContentType and a matching extension,
// with deterministic default names (voice-note.opus / screen-recording.mp4)
// when no display name exists. The filename is prefixed with a digest of the
// file key so repeated attachments with the same display name never
// overwrite each other.
func (c *Client) Download(ctx context.Context, messageID string, resource Resource, destDir string, maxBytes int64) (Attachment, error) {
	const op = "feishu download"
	if messageID == "" {
		return Attachment{}, fmt.Errorf("%s: empty message id", op)
	}
	if !validResourceSegment(messageID) {
		return Attachment{}, fmt.Errorf("%s: unsafe message id", op)
	}
	if resource.Key == "" {
		return Attachment{}, fmt.Errorf("%s: empty resource key", op)
	}
	if !validResourceSegment(resource.Key) {
		return Attachment{}, fmt.Errorf("%s: unsafe resource key", op)
	}
	switch resource.Kind {
	case "image", "file", "audio", "media":
	default:
		return Attachment{}, fmt.Errorf("%s: unsupported resource kind", op)
	}
	if destDir == "" {
		return Attachment{}, fmt.Errorf("%s: empty destination dir", op)
	}
	if maxBytes <= 0 {
		return Attachment{}, fmt.Errorf("%s: invalid size limit", op)
	}

	token, err := c.tokens.get(ctx)
	if err != nil {
		return Attachment{}, err
	}

	// Segments are strictly validated above, so the URL cannot be diverted.
	// The transport-level type parameter is "image" or "file": Feishu serves
	// voice notes and screen recordings through type=file; the business
	// Kind on the returned Attachment keeps the finer audio/media shape.
	resourceType := "file"
	if resource.Kind == "image" {
		resourceType = "image"
	}
	u := fmt.Sprintf("%s/open-apis/im/v1/messages/%s/resources/%s?type=%s",
		strings.TrimRight(c.domain, "/"), messageID, resource.Key, url.QueryEscape(resourceType))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return Attachment{}, fmt.Errorf("%s: bad request", op)
	}
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.dlClient.Do(req)
	if err != nil {
		return Attachment{}, fmt.Errorf("%s: transport error", op) // no raw URL/remote error
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Attachment{}, fmt.Errorf("%s: http status %d", op, resp.StatusCode)
	}
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Host != req.URL.Host {
		return Attachment{}, fmt.Errorf("%s: cross-domain redirect refused", op)
	}

	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}
	// Ensure the destination is private even if it already existed.
	if err := os.Chmod(destDir, 0o700); err != nil {
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}
	base := resource.Name
	switch resource.Kind {
	case "audio":
		if base == "" {
			// Feishu voice notes are Opus audio and carry no display name.
			base = "voice-note.opus"
		}
	case "media":
		if base == "" {
			// A screen recording without a display name still deserves a
			// recognizable default instead of attachment.bin.
			base = "screen-recording.mp4"
		}
	}
	name := safeFilename(base, resource.Key)
	// contentType records the sniffed payload type of audio/media downloads;
	// image/file downloads leave it empty.
	contentType := ""

	tmp, err := os.CreateTemp(destDir, ".download-*")
	if err != nil {
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}

	// Bounded copy: read at most maxBytes+1 bytes, then compare, so overflow
	// is detected exactly without buffering the body in memory.
	size, err := io.Copy(tmp, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		cleanup()
		return Attachment{}, fmt.Errorf("%s: read", op)
	}
	if size > maxBytes {
		cleanup()
		return Attachment{}, ErrAttachmentTooLarge
	}

	if resource.Kind == "image" {
		// Sniff the real content: peek the first sniffLen bytes and verify it
		// is a genuine PNG/JPEG/GIF/WebP image; mislabeled arbitrary bytes are
		// refused instead of being saved as an image.
		f, err := os.Open(tmpName)
		if err != nil {
			cleanup()
			return Attachment{}, fmt.Errorf("%s: %w", op, err)
		}
		br := bufio.NewReader(f)
		head, err := br.Peek(sniffLen)
		_ = f.Close()
		if err != nil && err != io.EOF {
			cleanup()
			return Attachment{}, fmt.Errorf("%s: sniff", op)
		}
		ext, ok := canonicalImageExt(http.DetectContentType(head))
		if !ok {
			cleanup()
			return Attachment{}, ErrNotRealImage
		}
		name = enforceExtension(name, ext)
	} else if resource.Kind == "audio" || resource.Kind == "media" {
		// Sniff the real content so the attachment records an honest media
		// type and keeps an extension matching the payload, not just its
		// display name.
		f, err := os.Open(tmpName)
		if err != nil {
			cleanup()
			return Attachment{}, fmt.Errorf("%s: %w", op, err)
		}
		br := bufio.NewReader(f)
		head, err := br.Peek(sniffLen)
		_ = f.Close()
		if err != nil && err != io.EOF {
			cleanup()
			return Attachment{}, fmt.Errorf("%s: sniff", op)
		}
		sniffed := http.DetectContentType(head)
		if sniffed == "application/ogg" {
			// Go's sniffer labels every Ogg container application/ogg; a
			// Feishu voice note is Opus audio payload, so record the honest
			// audio type instead.
			sniffed = "audio/ogg"
		}
		contentType = sniffed
		if ext, ok := avExtension(contentType); ok {
			name = enforceExtension(name, ext)
		}
	}

	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}
	dest := filepath.Join(destDir, name)
	if err := os.Rename(tmpName, dest); err != nil {
		os.Remove(tmpName)
		return Attachment{}, fmt.Errorf("%s: %w", op, err)
	}
	return Attachment{Path: dest, Name: name, Kind: resource.Kind, Size: size, ContentType: contentType}, nil
}

// avExtension maps sniffed audio/video media types to canonical file
// extensions. Types outside this table keep the resource's own extension —
// no guessing. audio/ogg (the Feishu voice-note container) is deliberately
// absent so a voice note keeps its .opus default instead of being renamed
// to .ogg.
func avExtension(mime string) (string, bool) {
	switch {
	case strings.HasPrefix(mime, "video/mp4"):
		return ".mp4", true
	case strings.HasPrefix(mime, "video/webm"):
		return ".webm", true
	case strings.HasPrefix(mime, "video/quicktime"):
		return ".mov", true
	case strings.HasPrefix(mime, "audio/mpeg"):
		return ".mp3", true
	case strings.HasPrefix(mime, "audio/wav"), strings.HasPrefix(mime, "audio/x-wav"):
		return ".wav", true
	}
	return "", false
}

// enforceExtension makes the stored filename end with the canonical sniffed
// image extension, replacing a misleading display extension or appending one
// when absent.
func enforceExtension(name, ext string) string {
	base := name
	if e := filepath.Ext(name); e != "" {
		base = strings.TrimSuffix(name, e)
	}
	if base == "" {
		base = "image"
	}
	return base + ext
}

// safeFilename builds a traversal-proof filename: the display name is reduced
// to its base, stripped of separators/control chars and length-capped (at
// UTF-8 boundaries, with a sensible extension preserved), then prefixed with
// a digest of the file key for uniqueness per resource.
func safeFilename(name, key string) string {
	sum := sha256.Sum256([]byte(key))
	prefix := hex.EncodeToString(sum[:])[:12]

	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	if name == "." || name == ".." || name == "/" {
		name = ""
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	name = strings.TrimSpace(b.String())

	const maxName = 80
	if len(name) > maxName {
		ext := filepath.Ext(name)
		if len(ext) > 20 || ext == name {
			ext = "" // absurd or oversized extension: drop it entirely
		}
		budget := maxName - len(ext)
		base := name[:len(name)-len(ext)]
		// Truncate the base at a UTF-8 rune boundary.
		for budget > 0 && !utf8.RuneStart(base[budget]) {
			budget--
		}
		if budget < 0 {
			budget = 0
		}
		name = base[:budget] + ext
	}
	if name == "" {
		name = "attachment.bin"
	}
	return prefix + "-" + name
}
