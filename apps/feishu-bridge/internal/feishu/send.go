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
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// maxOutgoingRunes is the last-guard cap on outgoing user text. The lifecycle
// layer normally truncates earlier; transport refuses anything longer.
const maxOutgoingRunes = 3500

// MaxPlainOutgoingRunes is the exact no-mention outgoing text budget the
// transport enforces (clipOutgoing with zero mentions): runes, inclusive.
// Producers of must-not-clip text (bounded preflight proof) share it.
const MaxPlainOutgoingRunes = maxOutgoingRunes

// FitsPlainOutgoingBudget reports whether text fits the no-mention outgoing
// budget exactly as the transport measures it (rune count, inclusive).
func FitsPlainOutgoingBudget(text string) bool {
	return utf8.RuneCountInString(text) <= MaxPlainOutgoingRunes
}

// issueURLTailRe matches a GitHub issue/PR URL so a clipped lifecycle
// message can keep the link the user must click.
var issueURLTailRe = regexp.MustCompile(`https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/(?:issues|pull)/\d+`)

// PlainOutgoingBudget is the text rune budget after reserving room for
// newlines and the requested number of validated mention tags.
func PlainOutgoingBudget(mentionCount int) int {
	const perMention = 64
	return max(0, maxOutgoingRunes-mentionCount*perMention)
}

// clipOutgoing clips text so the full outgoing payload (text plus one newline
// per trusted mention tag) fits maxOutgoingRunes, cutting on rune boundaries.
// When the text contains a GitHub issue/PR URL that clipping would drop, the
// URL is preserved as a trailing tail so the actionable link always survives.
func clipOutgoing(text string, mentionCount int) string {
	budget := PlainOutgoingBudget(mentionCount)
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

// transportError wraps a dynamic-reaction or token request failure so
// callers can still inspect the underlying cause via errors.Is/errors.As
// (context cancellation, syscall.Errno, net.DNSError, net.Error timeouts),
// while the rendered message stays bounded, single-line and secret-redacted:
// net/http error text embeds full request URLs, dial details and sometimes
// raw response bodies, so it is never echoed into our error strings. status
// carries the HTTP status when a response arrived and only its body read
// failed, so the known status survives alongside the cause; it stays 0 when
// no response was ever received.
type transportError struct {
	op     string
	reason string
	status int
	err    error
}

func (e *transportError) Error() string {
	if e.status != 0 {
		return fmt.Sprintf("%s: %s (status=%d)", e.op, e.reason, e.status)
	}
	return e.op + ": " + e.reason
}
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
	// crypto/tls returns RecordHeaderError as a value, so both the value
	// and pointer forms must classify: errors.As only matches the exact
	// dynamic type, so a pointer-only target misses value-typed errors.
	var tlsRecVal tls.RecordHeaderError
	if errors.As(err, &tlsRecVal) {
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

// exchangeEnvelope is the Feishu JSON envelope shared by the strict exchange
// endpoints (dynamic reactions, execution-card writes); code is a pointer so
// an absent field stays distinguishable.
type exchangeEnvelope struct {
	Code *int `json:"code"`
	Data *struct {
		ReactionID *string `json:"reaction_id"`
	} `json:"data"`
}

// exchangeResult is one completed strict HTTP exchange. usedToken is the
// tenant credential that was sent; card callers use it to invalidate the
// cache only when this exact credential was explicitly refused.
type exchangeResult struct {
	status         int
	rateLimitReset string // x-ogw-ratelimit-reset, interpreted only for attention throttles
	body           []byte
	truncated      bool   // body exceeded maxReactionAckBytes
	usedToken      string // credential on this exchange's Authorization header
}

// decodeExchangeAck strictly decodes one endpoint response into the Feishu
// envelope. A valid acknowledgement must be well-formed JSON carrying an
// explicit semantic "code" — the Feishu contract returns {"code":N,...} for
// reaction create/delete and message patch — so anything else, including
// bodies cut off by the bounded read, decodes as not-ok. Raw body bytes are
// never surfaced.
func decodeExchangeAck(body []byte) (exchangeEnvelope, bool) {
	var env exchangeEnvelope
	if json.Unmarshal(body, &env) != nil || env.Code == nil {
		return exchangeEnvelope{}, false
	}
	return env, true
}

// probeSemanticCode decodes only the Feishu semantic "code" field from a
// bounded response body, independently of the strict typed envelope decode,
// so a wrong-typed unrelated field (a string "data", a numeric "msg", …)
// cannot mask a plainly decodable numeric code. Shared by the token
// (download) and dynamic-reaction acknowledgement paths. ok is false for
// oversized or invalid JSON bodies — no code is ever inferred from a body
// that did not plainly parse (truncated, wrong-typed "code", garbage);
// code is nil when the body parses but carries no integer code.
func probeSemanticCode(body []byte, oversized bool) (code *int, ok bool) {
	var probe struct {
		Code *int `json:"code"`
	}
	if oversized || json.Unmarshal(body, &probe) != nil {
		return nil, false
	}
	return probe.Code, true
}

// dynamicReactionClient derives a dedicated single-write HTTP client for
// dynamic reaction writes; the configured client and the shared/default
// transports are never mutated.
//
// The derived transport is HTTP/1.1-only via http.Protocols: the stock HTTPS
// transport negotiates HTTP/2 via ALPN and its bundled h2 transport silently
// replays requests whose stream was refused before processing
// (REFUSED_STREAM), masking an unacknowledged write as success. A non-nil
// Protocols set makes the transport ignore TLSNextProto and
// ForceAttemptHTTP2; inherited h2 configuration is cleared explicitly and
// any "h2" ALPN entry is stripped from the cloned TLS config, so ALPN can
// never negotiate h2. DisableKeepAlives forces a fresh connection per
// write. Redirects stay refused (http.ErrUseLastResponse) and no
// idempotency header is set.
//
// Only *http.Transport configurations without custom TLS dialers are
// supported: a custom RoundTripper or TLS dialer does its own protocol
// handling/handshake with its own ALPN policy, which cannot be proven to
// never replay a write, so those policies fail closed here — callers derive
// this client before any network call, so nothing is issued.
func dynamicReactionClient(base *http.Client) (*http.Client, error) {
	if base == nil {
		base = &http.Client{}
	}
	var tr *http.Transport
	if base.Transport == nil {
		dt, ok := http.DefaultTransport.(*http.Transport)
		if !ok {
			return nil, errors.New("unsupported default transport policy for dynamic writes")
		}
		tr = dt
	} else {
		t, ok := base.Transport.(*http.Transport)
		if !ok {
			return nil, errors.New("unsupported custom transport policy for dynamic writes")
		}
		tr = t
	}
	// Custom TLS dialers perform their own handshake with their own ALPN
	// policy and bypass the cloned TLSClientConfig entirely, so h2
	// negotiation cannot be ruled out: fail closed.
	if tr.DialTLSContext != nil || tr.DialTLS != nil {
		return nil, errors.New("unsupported custom TLS dialer policy for dynamic writes")
	}
	dyn := *base // shallow clone: the shared client is never mutated
	dyn.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	tclone := tr.Clone() // deep clone: TLS trust, dial, proxy and timeouts preserved
	// Protocols makes protocol selection explicit; clear the inherited h2
	// knobs too so no x/net or stub h2 handler and no opt-in flag survive.
	tclone.TLSNextProto = nil
	tclone.ForceAttemptHTTP2 = false
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(false)
	protocols.SetUnencryptedHTTP2(false)
	tclone.Protocols = protocols
	// The TLS config clone shares the NextProtos backing slice with the
	// original, so stripping "h2" must build a fresh slice: a user-configured
	// ALPN list must not let the server negotiate a protocol this transport
	// refuses to speak, and the original config must stay untouched.
	if cfg := tclone.TLSClientConfig; cfg != nil && len(cfg.NextProtos) > 0 {
		kept := make([]string, 0, len(cfg.NextProtos))
		for _, p := range cfg.NextProtos {
			if p != "h2" {
				kept = append(kept, p)
			}
		}
		cfg.NextProtos = kept
	}
	tclone.DisableKeepAlives = true // fresh connection per write, no reuse replay
	dyn.Transport = tclone
	return &dyn, nil
}

// exchange performs exactly one HTTP request against the configured domain.
// It reuses the tenant token cache and a dedicated HTTP/1.1-only,
// no-keep-alive client derived by dynamicReactionClient: exactly one request
// is ever written, no redirect is followed, and neither the shared client nor
// any request is mutated. Only Authorization and (for bodies) Content-Type
// headers are set — no idempotency header. The single response read is
// bounded; failures surface as transportError values with typed causes, the
// known HTTP status is preserved when only the body read failed, and body
// bytes are never echoed. Shared by the dynamic reaction endpoints and the
// execution-card PATCH path, which all need strict single-request semantics
// (writes must never be replayed).
//
// beforeDispatch is the optional write gate: after the transport is derived,
// the tenant token acquired and the request fully prepared, a non-nil gate
// runs immediately before http.Client.Do with the request-scoped context.
// A cancelled caller context is guarded before the gate, so the gate is
// never invoked for a write that cannot even be attempted; a gate failure
// returns without sending any request (and is never retried); and between a
// successful gate and Do no other remote call happens. Reactions pass nil.
func (c *Client) exchange(ctx context.Context, op, method, path string, body []byte, beforeDispatch func(context.Context) error) (exchangeResult, error) {
	// Derive and validate the dedicated client before any network call, so
	// an unsupported transport policy fails closed with zero requests.
	noRedirect, err := dynamicReactionClient(c.httpClient)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("%s: %w", op, err)
	}
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted;
		// %w is safe here and keeps typed causes errors.Is-inspectable.
		return exchangeResult{}, fmt.Errorf("%s: %w", op, err)
	}
	ctx, cancel := context.WithTimeout(ctx, reactionReqTimeout)
	defer cancel()
	var reader io.Reader
	if len(body) > 0 {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.domain, "/")+path, reader)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("%s: bad request", op)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	// Cancelled caller contexts must never reach the write gate: the request
	// cannot even be attempted, so the caller must not take its durable side
	// effect. After the gate succeeds, Do is the very next statement — no
	// remote call may slip in between.
	if err := ctx.Err(); err != nil {
		return exchangeResult{}, &transportError{op: op, reason: "cancelled", err: err}
	}
	if beforeDispatch != nil {
		if err := beforeDispatch(ctx); err != nil {
			return exchangeResult{}, fmt.Errorf("%s: before dispatch: %w", op, err)
		}
	}
	resp, err := noRedirect.Do(req)
	if err != nil {
		return exchangeResult{}, &transportError{op: op, reason: reactionTransportCause(err), err: err}
	}
	defer resp.Body.Close()
	res := exchangeResult{status: resp.StatusCode, rateLimitReset: resp.Header.Get("x-ogw-ratelimit-reset")}
	res.body, err = io.ReadAll(io.LimitReader(resp.Body, maxReactionAckBytes+1))
	if err != nil {
		// A response arrived, so the known status must survive the read
		// failure instead of being discarded with it.
		return exchangeResult{}, &transportError{op: op, reason: "read failed: " + reactionTransportCause(err), status: res.status, err: err}
	}
	res.truncated = len(res.body) > maxReactionAckBytes
	res.usedToken = token
	return res, nil
}

// reactionAckCheck consolidates the shared acknowledgement rules for the
// dynamic reaction endpoints: at HTTP 200 a well-formed envelope with an
// explicit semantic code is required (missing, malformed, oversized or
// truncated bodies are malformed acknowledgements, and a nonzero explicit
// code is a rejection); any non-200 status is a rejection that keeps the
// HTTP status and the numeric Feishu code when the bounded prefix plainly
// parses with an explicit code — a missing or malformed code stays
// "unknown" so it can never be mistaken for the explicit semantic code=0.
// The code is recovered via the shared semantic probe (probeSemanticCode),
// independent of the strict typed decode, so a wrong-typed unrelated field
// never hides a known code on an error path; at HTTP 200 a plainly parsed
// nonzero code is still a rejection, while known code=0 plus a wrong-typed
// remainder stays a malformed acknowledgement — never success. Raw body
// text is never echoed.
func reactionAckCheck(op string, res exchangeResult) (exchangeEnvelope, error) {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	env, ok := decodeExchangeAck(res.body)
	if res.status != http.StatusOK {
		if probeOK && probeCode != nil {
			return env, fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, *probeCode)
		}
		return env, fmt.Errorf("%s: rejected status=%d code=unknown", op, res.status)
	}
	if res.truncated || !ok {
		// Malformed, absent-code or oversized acknowledgements never
		// validate as success. A plainly parsed nonzero semantic code is
		// still a trustworthy rejection; known code=0 or unknown stays a
		// malformed acknowledgement.
		if probeOK && probeCode != nil {
			if *probeCode != 0 {
				return env, fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, *probeCode)
			}
			return env, fmt.Errorf("%s: malformed reaction acknowledgement status=%d code=%d", op, res.status, *probeCode)
		}
		return env, fmt.Errorf("%s: malformed reaction acknowledgement status=%d code=unknown", op, res.status)
	}
	if *env.Code != 0 {
		return env, fmt.Errorf("%s: rejected status=%d code=%d", op, res.status, *env.Code)
	}
	return env, nil
}

// sdkTransportCause classifies one SDK transport-layer failure into a
// fixed, single-line, secret-redacted cause, mirroring reactionTransportCause
// for the SDK's own typed error surface: the SDK's error text embeds full
// request URLs and dial details, so it is classified, never echoed.
// DialFailedError, ClientTimeoutError and the HTTP-504 ServerTimeoutError
// map to dedicated causes; everything else keeps the shared typed
// classification (cancellation, refused, reset, closed, DNS, TLS, timeout).
func sdkTransportCause(err error) string {
	var dial *larkcore.DialFailedError
	if errors.As(err, &dial) {
		return "dial failure"
	}
	var ctimeout *larkcore.ClientTimeoutError
	if errors.As(err, &ctimeout) {
		return "timeout"
	}
	var stimeout *larkcore.ServerTimeoutError
	if errors.As(err, &stimeout) {
		return "timeout"
	}
	return reactionTransportCause(err)
}

// sdkNonJSONReply reports whether err is the SDK's non-JSON content-type
// unmarshal failure. That error's own text embeds the full raw response
// (status, headers, body), so it is recognized by its stable prefix and
// never propagated into our error strings.
func sdkNonJSONReply(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "response content-type not json")
}

// sdkSendError renders one failed SDK IM operation through the bounded,
// single-line, secret-redacted error surface shared by every transport op:
// transport failures keep a typed, errors.Is-inspectable cause; non-JSON
// replies and opaque SDK failures stay bounded without echoing SDK text
// (full URLs, response bodies). A malformed empty response also lands here
// as a plain "transport failure".
func sdkSendError(op string, err error) error {
	if sdkNonJSONReply(err) {
		return fmt.Errorf("%s: non-json reply", op)
	}
	return &transportError{op: op, reason: sdkTransportCause(err), err: err}
}

// textAck applies the shared acknowledgement rules to one SDK text-send
// response (create and reply share the same response shape): the cached
// credential is dropped only when this exact sent token was explicitly
// refused (confirmed auth-invalid code at HTTP 200) and the write is never
// resent within the call; success is exactly HTTP 200 with explicit
// code==0; errors are bounded and carry the HTTP status and semantic code —
// never remote descriptions, bodies or credentials. Receipt pointers are
// extracted nil-safely by the caller.
func textAck(c *Client, op, token string, resp *larkcore.ApiResp, code int, messageID, rootID, threadID *string) (SentMessage, error) {
	if resp.StatusCode == http.StatusOK && authInvalidCode(code) {
		c.tokens.invalidateIf(token)
	}
	if resp.StatusCode != http.StatusOK || code != 0 {
		return SentMessage{}, fmt.Errorf("%s: rejected status=%d code=%d", op, resp.StatusCode, code)
	}
	if messageID == nil || *messageID == "" {
		return SentMessage{}, fmt.Errorf("%s: missing message id in reply", op)
	}
	return SentMessage{MessageID: *messageID, RootID: ptrStr(rootID), ThreadID: ptrStr(threadID)}, nil
}

// textAckData extracts the receipt pointers nil-safely from either text-send
// response payload (create and reply carry the same field shapes) and
// validates the acknowledgement via textAck.
func textAckData(c *Client, op, token string, resp *larkcore.ApiResp, code int, data any) (SentMessage, error) {
	var messageID, rootID, threadID, sentAt *string
	switch d := data.(type) {
	case *larkim.CreateMessageRespData:
		if d != nil {
			messageID, rootID, threadID, sentAt = d.MessageId, d.RootId, d.ThreadId, d.CreateTime
		}
	case *larkim.ReplyMessageRespData:
		if d != nil {
			messageID, rootID, threadID, sentAt = d.MessageId, d.RootId, d.ThreadId, d.CreateTime
		}
	}
	result, err := textAck(c, op, token, resp, code, messageID, rootID, threadID)
	if ms, parseErr := strconv.ParseInt(strings.TrimSpace(ptrStr(sentAt)), 10, 64); err == nil && parseErr == nil && ms > 0 {
		result.SentAtMS = ms
	}
	return result, err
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

func marshalThreadReply(key, msgType, content string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"msg_type": msgType, "content": content,
		"reply_in_thread": true, "uuid": idempotencyUUID(key),
	})
}

// exchangeThreadReply prepares a single strict, gated thread reply.
func (c *Client) exchangeThreadReply(ctx context.Context, op, root, key, msgType, content string, beforeDispatch func(context.Context) error) (exchangeResult, error) {
	if !validMessageID(root) || key == "" {
		return exchangeResult{}, fmt.Errorf("%s: invalid topic or idempotency key", op)
	}
	payload, err := marshalThreadReply(key, msgType, content)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("%s: encode reply", op)
	}
	path := "/open-apis/im/v1/messages/" + url.PathEscape(root) + "/reply"
	return c.exchange(ctx, op, http.MethodPost, path, payload, beforeDispatch)
}

// marshalThreadCreate builds the create-message body addressed to a chat.
// The create receipt's message_id identifies the new root, and its optional
// thread_id identifies the topic.
func marshalThreadCreate(chatID, key, msgType, content string) ([]byte, error) {
	return json.Marshal(map[string]any{
		"receive_id": chatID, "msg_type": msgType, "content": content,
		"uuid": idempotencyUUID(key),
	})
}

// exchangeThreadCreate prepares a single strict, gated create of a new topic
// root addressed by the chat locator (receive_id_type=chat_id). Same
// one-request semantics as exchangeThreadReply, on the root endpoint.
func (c *Client) exchangeThreadCreate(ctx context.Context, op, chatID, key, msgType, content string, beforeDispatch func(context.Context) error) (exchangeResult, error) {
	if chatID == "" || key == "" {
		return exchangeResult{}, fmt.Errorf("%s: invalid chat id or idempotency key", op)
	}
	payload, err := marshalThreadCreate(chatID, key, msgType, content)
	if err != nil {
		return exchangeResult{}, fmt.Errorf("%s: encode create", op)
	}
	query := url.Values{"receive_id_type": []string{"chat_id"}}.Encode()
	return c.exchange(ctx, op, http.MethodPost, "/open-apis/im/v1/messages?"+query, payload, beforeDispatch)
}

func textWithMentions(text string, mentionOpenIDs []string) string {
	trusted := dedupeMentions(mentionOpenIDs)
	content := escapeAtMarkup(clipOutgoing(text, len(trusted)))
	var tags []string
	for _, id := range trusted {
		tags = append(tags, fmt.Sprintf("\n<at user_id=%q></at>", id))
	}
	return content + strings.Join(tags, "")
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

	payload, err := json.Marshal(map[string]string{"text": textWithMentions(text, mentionOpenIDs)})
	if err != nil {
		return SentMessage{}, fmt.Errorf("%s: encode content", op)
	}
	uuid := idempotencyUUID(key)

	// Every SDK IM call shares the per-Client credential: acquired first
	// (a failed predispatch auth fetch stays bounded, redacted and sends
	// nothing), passed explicitly to the cache-disabled service, and
	// invalidated only when Feishu explicitly refused exactly this token.
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return SentMessage{}, fmt.Errorf("%s: %w", op, err)
	}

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
		resp, err := c.api.Message.Create(ctx, req, larkcore.WithTenantAccessToken(token))
		if err != nil || resp == nil || resp.ApiResp == nil {
			return SentMessage{}, sdkSendError(op, err)
		}
		return textAckData(c, op, token, resp.ApiResp, resp.Code, resp.Data)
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
	resp, err := c.api.Message.Reply(ctx, req, larkcore.WithTenantAccessToken(token))
	if err != nil || resp == nil || resp.ApiResp == nil {
		return SentMessage{}, sdkSendError(op, err)
	}
	return textAckData(c, op, token, resp.ApiResp, resp.Code, resp.Data)
}

// React adds an emoji reaction to a message over the SDK service. The same
// bot adding the same emoji to the same message is already idempotent on the
// Feishu side; no non-documented "already applied" code is special-cased
// here. Kept compatible with callers/test fakes whose successful response
// carries no reaction_id: only code==0 plus HTTP 200 are required (static
// OK). Like every SDK IM call it uses the shared tenant credential passed
// explicitly, so no separate cache or auth request is created; a confirmed
// auth-invalid refusal drops the cached credential (never resent within the
// call), and failures keep the bounded status/code error surface.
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
	token, err := c.tokens.get(ctx)
	if err != nil {
		// tokenCache errors are already bounded, single-line and redacted.
		return fmt.Errorf("%s: %w", op, err)
	}
	resp, err := c.api.MessageReaction.Create(ctx, req, larkcore.WithTenantAccessToken(token))
	if err != nil || resp == nil || resp.ApiResp == nil {
		return sdkSendError(op, err)
	}
	if resp.ApiResp.StatusCode == http.StatusOK && authInvalidCode(resp.Code) {
		c.tokens.invalidateIf(token)
	}
	if resp.ApiResp.StatusCode != http.StatusOK || !resp.Success() {
		return fmt.Errorf("%s: rejected status=%d code=%d", op, resp.ApiResp.StatusCode, resp.Code)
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
	res, err := c.exchange(ctx, op, http.MethodPost, path, payload, nil)
	if err != nil {
		return "", err
	}
	env, err := reactionAckCheck(op, res)
	if err != nil {
		return "", err
	}
	if env.Data == nil || env.Data.ReactionID == nil || *env.Data.ReactionID == "" {
		return "", fmt.Errorf("%s: missing reaction id in reply status=%d code=%d", op, res.status, *env.Code)
	}
	id := *env.Data.ReactionID
	if !validReactionSegment(id) {
		// Only ids DeleteReaction could safely replay are acknowledged.
		return "", fmt.Errorf("%s: unusable reaction id in reply status=%d code=%d", op, res.status, *env.Code)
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
	res, err := c.exchange(ctx, op, http.MethodDelete, path, nil, nil)
	if err != nil {
		return err
	}
	_, err = reactionAckCheck(op, res)
	return err
}
