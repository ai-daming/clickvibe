package feishu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"syscall"
	"time"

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

// maxReactionSegmentLen bounds id path segments in reaction URLs. It is
// generous relative to documented Feishu id shapes while still bounding the
// request line.
const maxReactionSegmentLen = 256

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

// validReactionSegment reports whether s is safe to interpolate into the
// delete-reaction URL path. It deliberately imposes no alphabet or
// documented-format rule: any non-empty id up to a generous length bound is
// accepted as long as it cannot alter URL structure — it must stay a single
// path segment (no '/', '?' or '#'), must never be a dot segment ('.' or
// '..' traversal), and must contain no whitespace or control characters.
// The value is additionally escaped with url.PathEscape before use, so even
// accepted odd characters cannot break out of the segment. Raw percent
// signs are refused too, so a double-decoding proxy can never re-form
// traversal or delimiter sequences from an accepted id.
func validReactionSegment(s string) bool {
	if s == "" || len(s) > maxReactionSegmentLen {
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

// transportError wraps a dynamic-reaction request failure so callers can
// still inspect the underlying cause via errors.Is/errors.As (context
// cancellation, syscall.Errno, net.DNSError, net.Error timeouts), while the
// rendered message stays bounded, single-line and secret-redacted:
// net/http error text embeds full request URLs, dial details and sometimes
// raw response bodies, so it is never echoed into our error strings.
type transportError struct {
	op     string
	reason string
	err    error
}

func (e *transportError) Error() string { return e.op + ": " + e.reason }
func (e *transportError) Unwrap() error { return e.err }

// reactionTransportCause classifies a dynamic-reaction request/read failure
// into a fixed, single-line, secret-redacted cause. Trustworthy typed
// details map to specific causes (cancellation, refused, reset, EOF/closed,
// DNS, TLS, and one shared timeout category for client and context
// deadlines); anything else stays a bare "transport failure". The raw error
// text is never echoed — only the classification.
func reactionTransportCause(err error) string {
	switch {
	case err == nil:
		return "transport failure"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "connection reset"
	case errors.Is(err, syscall.EPIPE), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed"
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return "dns failure"
	}
	var tlsCert *tls.CertificateVerificationError
	if errors.As(err, &tlsCert) {
		return "tls failure"
	}
	var tlsRec *tls.RecordHeaderError
	if errors.As(err, &tlsRec) {
		return "tls failure"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	return "transport failure"
}

// Dynamic reaction requests bypass the SDK write path entirely: the SDK's
// doRequest loop re-sends once on semantic token rejection, and Go's default
// redirect policy would re-POST bodies on 307/308 — both unacceptable for
// dynamic writes. The exchange below issues exactly one HTTP request,
// follows no redirects, honors the caller context under a finite timeout,
// and reuses the configured domain, token cache and (a clone of) the
// configured HTTP client.
const (
	// reactionReqTimeout bounds each dynamic reaction HTTP request even when
	// the caller context or the injected client carries no deadline.
	reactionReqTimeout = 30 * time.Second
	// maxReactionAckBytes bounds how much of a reaction response body is
	// ever read for parsing.
	maxReactionAckBytes = 64 << 10
)

// reactionEnvelope is the Feishu JSON envelope returned by reaction
// endpoints; code is a pointer so an absent field stays distinguishable.
type reactionEnvelope struct {
	Code *int `json:"code"`
	Data *struct {
		ReactionID *string `json:"reaction_id"`
	} `json:"data"`
}

// reactionHTTPResult is one completed reaction HTTP exchange.
type reactionHTTPResult struct {
	status    int
	body      []byte
	truncated bool // body exceeded maxReactionAckBytes
}

// decodeReactionAck strictly decodes one reaction endpoint response into the
// Feishu envelope. A valid acknowledgement must be well-formed JSON carrying
// an explicit semantic "code" — the Feishu contract returns {"code":N,...}
// for both create and delete — so anything else, including bodies cut off by
// the bounded read, decodes as not-ok. Raw body bytes are never surfaced.
func decodeReactionAck(body []byte) (reactionEnvelope, bool) {
	var env reactionEnvelope
	if json.Unmarshal(body, &env) != nil || env.Code == nil {
		return reactionEnvelope{}, false
	}
	return env, true
}

// reactionExchange performs exactly one HTTP request for a dynamic reaction
// against the configured domain. It reuses the tenant token cache and a
// per-call clone of the configured HTTP client with redirect following
// disabled (http.ErrUseLastResponse), so neither the shared client nor any
// request is mutated and no write is ever re-sent to a redirect target.
// Only Authorization and (for bodies) Content-Type headers are set — no
// idempotency header. The single response read is bounded; failures surface
// as transportError values with typed causes, and body bytes are never
// echoed.
func (c *Client) reactionExchange(ctx context.Context, op, method, path string, body []byte) (reactionHTTPResult, error) {
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return reactionHTTPResult{}, fmt.Errorf("%s: %s", op, err.Error())
	}
	base := c.httpClient
	if base == nil {
		base = &http.Client{}
	}
	noRedirect := *base // clone: the shared client is never mutated
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	ctx, cancel := context.WithTimeout(ctx, reactionReqTimeout)
	defer cancel()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.domain, "/")+path, reader)
	if err != nil {
		return reactionHTTPResult{}, fmt.Errorf("%s: bad request", op)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return reactionHTTPResult{}, &transportError{op: op, reason: reactionTransportCause(err), err: err}
	}
	defer resp.Body.Close()
	res := reactionHTTPResult{status: resp.StatusCode}
	res.body, err = io.ReadAll(io.LimitReader(resp.Body, maxReactionAckBytes+1))
	if err != nil {
		return reactionHTTPResult{}, &transportError{op: op, reason: reactionTransportCause(err), err: err}
	}
	res.truncated = len(res.body) > maxReactionAckBytes
	return res, nil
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

// CreateReaction adds an emoji reaction to a message with exactly one HTTP
// request (no SDK retry loop, no redirect following) and returns the
// server-assigned reaction_id, validated so DeleteReaction can always use
// it. A valid acknowledgement must be well-formed JSON carrying an explicit
// semantic code of 0 plus a non-empty, delete-safe reaction_id; malformed,
// oversized or missing acknowledgements are failures. Semantic rejections
// carry the HTTP status and numeric Feishu code (plain-parse only);
// transport failures carry a bounded single-line typed cause that remains
// errors.Is-inspectable. Neither the request nor its errors ever echo raw
// bodies, URLs or credentials.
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
	payload, err := json.Marshal(map[string]any{
		"reaction_type": map[string]string{"emoji_type": emoji},
	})
	if err != nil {
		return "", fmt.Errorf("%s: encode reaction", op)
	}
	// messageID is format-validated above; the escape is belt-and-braces so
	// the segment can never change URL structure.
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID) + "/reactions"
	res, err := c.reactionExchange(ctx, op, http.MethodPost, path, payload)
	if err != nil {
		return "", err
	}
	// One bounded read (inside the exchange) and one strict decode serve
	// both methods. Non-200 bodies keep their HTTP status, plus the numeric
	// code when the bounded prefix plainly parses with an explicit code.
	env, ok := decodeReactionAck(res.body)
	if res.status != http.StatusOK {
		code := 0
		if ok {
			code = *env.Code
		}
		return "", fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, code)
	}
	if res.truncated || !ok {
		return "", fmt.Errorf("%s: malformed reaction acknowledgement", op)
	}
	if *env.Code != 0 {
		return "", fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, *env.Code)
	}
	if env.Data == nil || env.Data.ReactionID == nil || *env.Data.ReactionID == "" {
		return "", fmt.Errorf("%s: missing reaction id in reply", op)
	}
	id := *env.Data.ReactionID
	if !validReactionSegment(id) {
		// Only ids DeleteReaction could safely replay are acknowledged.
		return "", fmt.Errorf("%s: unusable reaction id in reply", op)
	}
	return id, nil
}

// DeleteReaction removes one reaction by its bot-owned reaction_id (as
// returned by CreateReaction or listed for this bot); Feishu only permits a
// bot to delete reactions it added itself. It sends exactly one HTTP
// request with redirect following disabled; ids that cannot form a safe
// single path segment are refused before any request. Error handling
// follows CreateReaction, and like create, delete requires a well-formed
// JSON envelope with an explicit code==0 at HTTP 200 — the Feishu contract
// always returns one.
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
	if !validReactionSegment(reactionID) {
		return fmt.Errorf("%s: invalid reaction id", op)
	}
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID) + "/reactions/" + url.PathEscape(reactionID)
	res, err := c.reactionExchange(ctx, op, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	env, ok := decodeReactionAck(res.body)
	if res.status != http.StatusOK {
		code := 0
		if ok {
			code = *env.Code
		}
		return fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, code)
	}
	if res.truncated || !ok {
		return fmt.Errorf("%s: malformed reaction acknowledgement", op)
	}
	if *env.Code != 0 {
		return fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, *env.Code)
	}
	return nil
}
