package feishu

// The durable group attention dashboard card (issue #243): one Schema 2.0
// card per enabled bot/chat listing the route's open needs_input /
// ready_to_merge / reconcile tasks. Every write below is a strict,
// one-shot, gated exchange reusing the shared transport machinery: exactly
// one HTTP request per dispatch, the caller's durable gate running after
// token + request preparation and immediately before the send, bounded
// single-line secret-redacted errors, and raw bodies/URLs/credentials never
// echoed. The PATCH classification additionally recognizes the exact
// documented missing/recalled message response (the only replacement-
// authorizing outcome) and treats every other refusal as either a definite
// not-applied refusal or an ambiguous result for the app's reconciliation.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
)

const (
	// The dashboard card shares Feishu's interactive create/update budget of
	// 30 KB, with headroom for service-side markup expansion, the fixed
	// header, trusted notices and the closing direction — mirroring the
	// digest card budgets. Separate per-block budgets mirror the attention
	// card bounds.
	dashboardReplyMaxBytes = 27_000
	dashboardBlockMaxBytes = 12_000
	// dashboardItemLineRunes bounds one rendered item row (stable issue key,
	// human stage, safe reason, downstream dependent IDs/count).
	dashboardItemLineRunes = 600
	// dashboardNoticeRunes bounds one trusted notice line.
	dashboardNoticeRunes = 300
	// dashboardNoticeReserve reserves room for the overflow line, notices,
	// the closing direction and envelope overhead before item elements are
	// admitted.
	dashboardNoticeReserve = 3 * 1024
	// dashboardMaxElements is Feishu's card body component limit; the
	// renderer reserves slots for the overflow line, every trusted notice
	// and — on actionable views — the closing direction before admitting
	// item rows, so truncation always stays disclosed rather than silently
	// exceeding the limit.
	dashboardMaxElements = 200
	// dashboardEmptyLine is the fixed body of the green empty view.
	dashboardEmptyLine = "当前没有需要人工处理的任务。"
)

// dashboardTitle / dashboardTitleEmpty are the two trusted header titles:
// actionable view and green empty view. They are the only two titles the
// renderer accepts from the app layer; raw task fields never reach the
// header.
const (
	dashboardTitle      = "待人工介入看板"
	dashboardTitleEmpty = "无需人工介入"
	dashboardTitleRunes = 60
)

// ErrDashboardCardMissing reports the exact documented Feishu response for
// a PATCH whose target card message is missing or recalled. This — and
// only this — authorizes the app layer to release a replacement create.
// Generic 404/403/429/5xx, auth failures, malformed acknowledgements and
// timeouts must never map here.
var ErrDashboardCardMissing = errors.New("dashboard card message is missing or recalled")

// ErrDashboardCardInvalid identifies a local failure before any Feishu
// write: the dashboard content or its wire size cannot be rendered safely.
var ErrDashboardCardInvalid = errors.New("invalid dashboard card")

// ErrDashboardCardRefused reports a definite, not-applied dashboard write.
// The app releases the in-flight marker so a later refresh can proceed.
// This outcome never authorizes a replacement.
var ErrDashboardCardRefused = errors.New("Feishu refused the dashboard card write")

// ErrDashboardCardExpired reports the structured official response for a
// PATCH whose target card is outside Feishu's 14-day edit window
// (HTTP 400 code 230031, strict valid envelope only): the write was
// definitively not applied and can never succeed against this card — a
// documented operational limitation, never a replacement authorization.
var ErrDashboardCardExpired = errors.New("dashboard card is outside the edit window")

// dashboardEditWindowExpiredCode is the official Feishu PATCH business code
// for "outside the 14-day edit window" (same catalogue as
// dashboardReplacementCode above).
const dashboardEditWindowExpiredCode = 230031

// ErrDashboardPinRefused reports a Feishu-confirmed pin permission refusal:
// a structured HTTP 400 carrying the permission codes 230027 or 230046, or
// a structured HTTP 403 carrying the missing-scope code 99991672. Every
// other outcome (5xx, unknown codes, malformed bodies, transport failures)
// stays an unconfirmed error — the caller must treat it as uncertain, never
// as a definitive refusal.
var ErrDashboardPinRefused = errors.New("Feishu refused the dashboard pin for missing permissions")

// dashboardReplacementCode reports the official Feishu PATCH business codes
// that prove the target card message is gone: 230011 (recalled) and 230110
// (deleted). Verified against the official im/v1 message patch catalogue
// (https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/patch);
// both are trusted only at HTTP 400 with a structurally valid
// acknowledgement envelope. 230031 (outside the 14-day edit window) is a
// definite refusal — the message still exists, so it never authorizes a
// replacement; the operational limitation is documented in
// apps/feishu-bridge/README.md. A wrong status, a malformed envelope even
// with one of these codes, auth failures, generic 403/404, 429 and 5xx
// never replace.
func dashboardReplacementCode(code int) bool {
	switch code {
	case 230011, 230110:
		return true
	}
	return false
}

// dashboardRefusedCode reports the Feishu semantic codes that definitively
// refuse a card write (bad request, card content rejected, card disabled,
// unknown card). Any other explicit nonzero code stays ambiguous — never a
// refusal, never a replacement authorization.
func dashboardRefusedCode(code int) bool {
	switch code {
	case 230001, 230025, 230099, 99991672:
		return true
	}
	return false
}

// dashboardRefusedStatus reports the HTTP statuses under which Feishu has
// definitively processed and refused a card write (client errors). 5xx
// statuses are deliberately absent: the outcome is ambiguous there. A
// generic 404 refusal is NOT replacement-authorized — only the exact
// documented missing/recalled code at HTTP 400 is.
func dashboardRefusedStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// DashboardItem is one rendered dashboard row plus its validated links.
// Line must be system-generated text (stable IDs, human stage labels,
// safe reason labels, downstream counts); the renderer escapes and bounds
// it defensively anyway. Links are rendered as trailing markdown elements
// only when they pass AttentionLinkKind (canonical GitHub URLs); anything
// else is dropped, never rendered.
type DashboardItem struct {
	Line      string
	IssueLink string
	PRLink    string
}

// DashboardCardContent is the trusted dashboard card content. Rows are
// admitted whole until the wire budget is reached; dropped rows are counted
// into one explicit overflow element (「另有 N 项未展示」), never silently
// lost. An empty Items list renders the green empty view. The card carries
// no mentions, no timestamps and no raw task fields — every rendered value
// is a stable ID, a human stage label, a closed-set reason label, a
// validated link or a bounded count.
type DashboardCardContent struct {
	// Title is the trusted header title. Empty picks the default per view
	// (actionable vs. green empty); non-empty titles are still bounded.
	Title string
	Items []DashboardItem
	// Unverified is the number of candidate rows this view could not check
	// against their live detail. A positive count keeps the card in its
	// actionable (orange) view even with zero confirmed items — never a
	// false green — and the renderer discloses the exact unchecked count as
	// its own body notice, distinct from the payload display overflow.
	Unverified int
	// Notices are trusted caveat lines rendered before the closing
	// direction (e.g. overflow disclosure). Degraded reads never PATCH a
	// false-green view, so a green empty card carries no caveats by design.
	Notices []string
}

// RenderDashboardCard returns the exact Schema 2.0 content used on the
// wire. Rows are admitted whole until the envelope budget (minus the
// reserved notice headroom) is exhausted; the remaining count becomes one
// explicit overflow element so truncation is always visible. Rows, notices
// and the title are escaped and bounded; both validated links of an
// admitted row are always rendered together.
func RenderDashboardCard(content DashboardCardContent) (string, error) {
	actionable := len(content.Items) > 0 || content.Unverified > 0
	title := content.Title
	if title == "" {
		if !actionable {
			title = dashboardTitleEmpty
		} else {
			title = dashboardTitle
		}
	}
	title = digestLine(title, dashboardTitleRunes)
	if title == "" {
		return "", fmt.Errorf("%w: missing title", ErrDashboardCardInvalid)
	}
	template := "orange"
	if !actionable {
		template = "green"
	}
	markdown := func(text string) map[string]string {
		return map[string]string{"tag": "markdown", "content": text}
	}
	elements := make([]any, 0, len(content.Items)+len(content.Notices)+5)
	empty := !actionable
	if empty {
		// The simple green empty view carries no closing direction.
		elements = append(elements, markdown(dashboardEmptyLine))
	}
	used := dashboardFixedBytes(elements)
	// Reserve the tail slots first: the overflow disclosure (actionable
	// views only), every trusted notice and the closing direction. A notice
	// list that could not fit at all is a local refusal — never a silent
	// drop of a trusted caveat.
	tailSlots := len(content.Notices) + 1 // closing direction on actionable views
	if !empty {
		tailSlots++ // overflow disclosure slot
	}
	if len(elements)+tailSlots > dashboardMaxElements {
		return "", fmt.Errorf("%w: notice list exceeds the component budget", ErrDashboardCardInvalid)
	}
	shown := 0
	for _, item := range content.Items {
		if len(elements)+tailSlots >= dashboardMaxElements {
			break // remaining rows fold into the explicit overflow element
		}
		line := digestLine(item.Line, dashboardItemLineRunes)
		if line == "" {
			shown++ // empty rows carry nothing; still counted as rendered
			continue
		}
		if kind := AttentionLinkKind(item.IssueLink); kind == "Issue" {
			line += " · [查看 Issue](" + item.IssueLink + ")"
		}
		if kind := AttentionLinkKind(item.PRLink); kind == "PR" {
			line += " · [查看 PR](" + item.PRLink + ")"
		}
		el := markdown(line)
		size := dashboardElementBytes(el)
		if used+size > dashboardReplyMaxBytes-dashboardNoticeReserve {
			break
		}
		elements = append(elements, el)
		used += size
		shown++
	}
	if hidden := len(content.Items) - shown; hidden > 0 {
		el := markdown(digestLine(
			fmt.Sprintf("另有 %d 项未展示（共 %d 项）。", hidden, len(content.Items)), dashboardNoticeRunes))
		elements = append(elements, el)
		used += dashboardElementBytes(el)
	}
	if content.Unverified > 0 {
		// The renderer-owned unverified disclosure: the exact count of
		// candidate rows that could not be checked, kept separate from the
		// payload display overflow above and from the app's trusted notices
		// below. On an otherwise empty list it replaces the green empty
		// sentence entirely (no false green).
		el := markdown(digestLine(
			fmt.Sprintf("另有 %d 个候选任务未逐项核对，看板可能不完整。", content.Unverified), dashboardNoticeRunes))
		elements = append(elements, el)
		used += dashboardElementBytes(el)
	}
	for _, notice := range content.Notices {
		if len(elements)+1 >= dashboardMaxElements {
			break // the reserved slots guarantee the footer still fits
		}
		line := digestLine(notice, dashboardNoticeRunes)
		if line == "" {
			continue
		}
		el := markdown(line)
		elements = append(elements, el)
		used += dashboardElementBytes(el)
	}
	if !empty {
		elements = append(elements, markdown(DigestFooter))
	}

	data, err := json.Marshal(map[string]any{
		"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]string{"tag": "plain_text", "content": title},
			"template": template,
		},
		"body": map[string]any{"elements": elements},
	})
	if err != nil {
		return "", fmt.Errorf("%w: encode content", ErrDashboardCardInvalid)
	}
	// Measure with the actual envelope encoder and placeholder key/chat id
	// (UUIDs and ids derived from any values have the same length), mirroring
	// the digest card's wire budget check on the create path.
	body, err := marshalThreadCreate("oc_dashboard_size_check", "dashboard-size-check", "interactive", string(data))
	if err != nil || len(body) > dashboardReplyMaxBytes {
		return "", fmt.Errorf("%w: create exceeds the byte budget", ErrDashboardCardInvalid)
	}
	for _, el := range elements {
		if m, ok := el.(map[string]string); ok && attentionCardBlockWireSize(m["content"]) > dashboardBlockMaxBytes {
			return "", fmt.Errorf("%w: block exceeds the byte budget", ErrDashboardCardInvalid)
		}
	}
	return string(data), nil
}

// dashboardElementBytes measures one rendered element with both JSON
// escaping layers, mirroring digestElementBytes.
func dashboardElementBytes(el any) int {
	return digestElementBytes(el)
}

// dashboardFixedBytes measures the skeleton the item loop must fit inside.
func dashboardFixedBytes(elements []any) int {
	return digestFixedBytes(elements)
}

// DashboardContentEqual reports whether two card contents carry the same
// JSON document, independent of member order and insignificant whitespace.
// Reconciliation compares the remote card body read over a read-only GET
// with the locally persisted intended view through this equality — raw
// string equality alone would false-negative on Feishu-side re-encoding.
func DashboardContentEqual(a, b string) bool {
	if a == b {
		return true
	}
	var av, bv any
	if json.Unmarshal([]byte(a), &av) != nil || json.Unmarshal([]byte(b), &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// SendDashboardCard creates the dashboard card as a new group-level message
// addressed by the chat locator: one strict gated POST over the shared
// one-shot exchange, acknowledged by intakeCardCreateAck (success requires
// an explicit code=0 at HTTP 200 plus a valid card message id; definite
// refusals wrap ErrIntakeCardRejected or ErrDashboardCardRefused; every malformed or ambiguous reply
// stays a bounded not-confirmed failure the caller must quarantine).
// beforeDispatch is the caller's durable create-claim gate.
func (c *Client) SendDashboardCard(ctx context.Context, chatID, key, content string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	const op = "feishu create dashboard card"
	res, err := c.exchangeThreadCreate(ctx, op, chatID, key, "interactive", content, beforeDispatch)
	if err != nil {
		return SentMessage{}, err
	}
	if err := c.dashboardAuthRejection(op, "create", res); err != nil {
		return SentMessage{}, err
	}
	return c.intakeCardCreateAck(op, res)
}

// PatchDashboardCard updates the dashboard card with exactly one HTTP
// PATCH through the shared strict raw exchange (no SDK retry loop, no
// redirect following), classified by dashboardPatchCheck. beforeDispatch is
// the caller's durable fingerprint-guard gate: it runs after transport,
// tenant auth and request preparation, immediately before the write is
// sent; a gate failure returns without sending any PATCH, and no failed
// write is ever retried here.
func (c *Client) PatchDashboardCard(ctx context.Context, messageID, content string, beforeDispatch func(context.Context) error) error {
	const op = "feishu patch dashboard card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	payload, err := json.Marshal(map[string]any{"content": content})
	if err != nil {
		return fmt.Errorf("%s: encode card content", op)
	}
	// messageID is format-validated above; the escape is belt-and-braces so
	// the segment can never change URL structure.
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID)
	res, err := c.exchange(ctx, op, http.MethodPatch, path, payload, beforeDispatch)
	if err != nil {
		return err
	}
	if err := c.dashboardAuthRejection(op, "patch", res); err != nil {
		return err
	}
	return dashboardPatchCheck(op, res)
}

// dashboardAuthRejection handles credential responses before either write's
// ordinary refusal rules. Feishu's HTTP 200 auth error proves the write
// was refused only with a valid envelope. Invalidate exactly the sent
// credential for the next independent call.
func (c *Client) dashboardAuthRejection(op, action string, res exchangeResult) error {
	code, ok := probeSemanticCode(res.body, res.truncated)
	if !ok || code == nil || !authInvalidCode(*code) {
		return nil
	}
	if res.status != http.StatusOK || !validDashboardEnvelope(res) {
		return fmt.Errorf("%s: %s not confirmed status=%d code=%d", op, action, res.status, *code)
	}
	c.tokens.invalidateIf(res.usedToken)
	return fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrDashboardCardRefused, res.status, *code)
}

// dashboardPatchCheck classifies one bounded dashboard PATCH result from a
// single probeSemanticCode pass. Success is exactly HTTP 200 with an
// explicitly parsed code=0. The replacement-authorized outcome is exactly
// the official missing/recalled business code inside a valid acknowledgement
// envelope at HTTP 400 (ErrDashboardCardMissing) — never a generic
// 404/403/429/5xx, auth failure, malformed or oversized body, or timeout. Known card refusals and the 400/403/404 client-error
// statuses wrap ErrDashboardCardRefused (definite, not applied, card
// operable). Everything else — 5xx, unknown codes, missing or wrong-typed
// codes, truncated bodies — stays an ambiguous "patch not confirmed"
// failure that the caller must quarantine or reconcile by read-only GET
// with proven remote equality. Raw body bytes are never echoed.
func validDashboardEnvelope(res exchangeResult) bool {
	var body struct {
		Code *int                       `json:"code"`
		Msg  *string                    `json:"msg"`
		Data map[string]json.RawMessage `json:"data"`
	}
	return !res.truncated && json.Unmarshal(res.body, &body) == nil && body.Code != nil
}

func dashboardPatchCheck(op string, res exchangeResult) error {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	valid := validDashboardEnvelope(res)
	code := "unknown"
	if probeOK && probeCode != nil {
		code = fmt.Sprint(*probeCode)
	}
	rejected := func(err error) error {
		return fmt.Errorf("%s: %w (status=%d code=%s)", op, err, res.status, code)
	}
	notConfirmed := func() error {
		if !res.truncated && !probeOK && !json.Valid(res.body) {
			return fmt.Errorf("%s: patch not confirmed status=%d code=%s: non-json reply", op, res.status, code)
		}
		return fmt.Errorf("%s: patch not confirmed status=%d code=%s", op, res.status, code)
	}
	// The only replacement-authorized outcome: the official missing/recalled
	// business code inside a structurally valid acknowledgement envelope at
	// HTTP 400. 230031 (outside the 14-day edit window) is a distinct
	// structured refusal of the same strictness. Everything else at 400 —
	// including malformed envelopes even with known codes — is a definite
	// not-applied refusal.
	if res.status == http.StatusBadRequest {
		if valid && dashboardReplacementCode(*probeCode) {
			return rejected(ErrDashboardCardMissing)
		}
		if valid && *probeCode == dashboardEditWindowExpiredCode {
			return rejected(ErrDashboardCardExpired)
		}
		return rejected(ErrDashboardCardRefused)
	}
	if dashboardRefusedStatus(res.status) {
		return rejected(ErrDashboardCardRefused)
	}
	if res.status != http.StatusOK || !valid {
		// 5xx and unknown-code responses stay ambiguous whatever the body
		// contained; only an explicit code can speak at HTTP 200.
		return notConfirmed()
	}
	if *probeCode == 0 {
		return nil
	}
	if dashboardRefusedCode(*probeCode) {
		return rejected(ErrDashboardCardRefused)
	}
	return notConfirmed()
}

// PinDashboardCard pins the freshly created dashboard card with exactly one
// HTTP POST to /open-apis/im/v1/pins carrying the message id (official
// contract: https://open.feishu.cn/document/server-docs/im-v1/pin/create).
// beforeDispatch is the caller's durable one-shot pin marker (pin_state
// pending → pinning), run by the shared exchange after token and request
// preparation and immediately before the send — the same after-prep gate
// discipline as the create and PATCH writes. There is deliberately no
// retry: any failure — definite refusal, throttle, transport error or
// ambiguous acknowledgement — is terminal for this pin and surfaces as a
// bounded single-line redacted error the caller logs as a warning while the
// card itself remains fully operable.
func (c *Client) PinDashboardCard(ctx context.Context, messageID string, beforeDispatch func(context.Context) error) error {
	const op = "feishu pin card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid message id", op)
	}
	payload, err := json.Marshal(map[string]any{"message_id": messageID})
	if err != nil {
		return fmt.Errorf("%s: encode pin", op)
	}
	res, err := c.exchange(ctx, op, http.MethodPost, "/open-apis/im/v1/pins", payload, beforeDispatch)
	if err != nil {
		return err
	}
	return dashboardPinAckCheck(op, res)
}

// dashboardPinAckCheck classifies one pin write (create or unpin) result.
// Success is exactly the strict shared acknowledgement contract (HTTP 200,
// explicit semantic code=0, well-formed bounded envelope). Every
// unconfirmed result is an error. A structured Feishu permission refusal —
// HTTP 400 carrying 230027 or 230046, or HTTP 403 carrying the
// missing-scope code 99991672, each inside a well-formed envelope — wraps
// ErrDashboardPinRefused so the caller can distinguish a confirmed refusal
// from an uncertain outcome; 5xx, unknown codes, malformed bodies and
// transport failures never do.
func dashboardPinAckCheck(op string, res exchangeResult) error {
	_, err := reactionAckCheck(op, res)
	if !validDashboardEnvelope(res) {
		if err != nil {
			return err
		}
		return fmt.Errorf("%s: malformed acknowledgement (status=%d code=0)", op, res.status)
	}
	if env, ok := decodeExchangeAck(res.body); ok && env.Code != nil {
		if res.status == http.StatusBadRequest && (*env.Code == 230027 || *env.Code == 230046) {
			return fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrDashboardPinRefused, res.status, *env.Code)
		}
		if res.status == http.StatusForbidden && *env.Code == 99991672 {
			return fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrDashboardPinRefused, res.status, *env.Code)
		}
	}
	return err
}

// UnpinDashboardCard removes the retired card's pin with exactly one HTTP
// DELETE to /open-apis/im/v1/pins/:message_id (official contract:
// https://open.feishu.cn/document/server-docs/im/v1/pin/delete). beforeDispatch
// is the caller's durable gate, run by the shared strict one-shot exchange
// after token and request preparation and immediately before the send —
// no redirects, no retries. Only a strict HTTP 200 with explicit code=0
// confirms the removal; there is no documented already-unpinned business
// code, so every unconfirmed result — structured refusal, 5xx, malformed
// envelope, transport failure — is an error the caller must park and later
// reconcile by polling the exact card's GET disappearance, never by
// blindly repeating the unpin. The card content itself is untouched.
func (c *Client) UnpinDashboardCard(ctx context.Context, messageID string, beforeDispatch func(context.Context) error) error {
	const op = "feishu unpin card"
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid message id", op)
	}
	// messageID is format-validated above; the escape is belt-and-braces so
	// the segment can never change URL structure.
	path := "/open-apis/im/v1/pins/" + url.PathEscape(messageID)
	res, err := c.exchange(ctx, op, http.MethodDelete, path, nil, beforeDispatch)
	if err != nil {
		return err
	}
	return dashboardPinAckCheck(op, res)
}

// GetCardMessage reads one message by id over a single read-only GET and
// returns the card content JSON string it currently carries. Read-only, so
// the caller may attempt it again on a later pass; failures are bounded
// single-line redacted errors. The reply must be a well-formed envelope
// with explicit code=0 at HTTP 200 carrying exactly one item whose id
// matches, whose type is interactive and whose body carries a non-empty
// content string — anything else is a bounded failure, never a guessed
// success.
func (c *Client) GetCardMessage(ctx context.Context, messageID string) (string, error) {
	const op = "feishu get card message"
	if !validMessageID(messageID) {
		return "", fmt.Errorf("%s: invalid message id", op)
	}
	// card_msg_content_type=user_card_content is required to read the
	// original card body back (the default returns a transformed body that
	// would break proven-equality reconciliation); official GetMessage
	// contract:
	// https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/reference/im-v1/message/get
	query := url.Values{"card_msg_content_type": []string{"user_card_content"}}.Encode()
	path := "/open-apis/im/v1/messages/" + url.PathEscape(messageID) + "?" + query
	res, err := c.exchange(ctx, op, http.MethodGet, path, nil, nil)
	if err != nil {
		return "", err
	}
	// The official GetMessage contract reports a deleted message as
	// HTTP 400 code 230110 (the only business code this read maps to the
	// missing sentinel) — strictly, inside a well-formed envelope.
	if res.status == http.StatusBadRequest && validDashboardEnvelope(res) {
		if env, ok := decodeExchangeAck(res.body); ok && env.Code != nil && *env.Code == 230110 {
			return "", fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrDashboardCardMissing, res.status, *env.Code)
		}
	}
	if res.status != http.StatusOK || res.truncated {
		code := "unknown"
		if probeCode, ok := probeSemanticCode(res.body, res.truncated); ok && probeCode != nil {
			code = fmt.Sprint(*probeCode)
		}
		return "", fmt.Errorf("%s: read not confirmed status=%d code=%s", op, res.status, code)
	}
	probeCode, probeOK := probeSemanticCode(res.body, false)
	if !validDashboardEnvelope(res) || !probeOK || probeCode == nil || *probeCode != 0 {
		code := "unknown"
		if probeOK && probeCode != nil {
			code = fmt.Sprint(*probeCode)
		}
		return "", fmt.Errorf("%s: read rejected status=%d code=%s", op, res.status, code)
	}
	var ack struct {
		Data *struct {
			Items []struct {
				MessageID string `json:"message_id"`
				MsgType   string `json:"msg_type"`
				Deleted   bool   `json:"deleted"`
				Body      struct {
					Content string `json:"content"`
				} `json:"body"`
			} `json:"items"`
		} `json:"data"`
	}
	if json.Unmarshal(res.body, &ack) != nil || ack.Data == nil || len(ack.Data.Items) != 1 {
		return "", fmt.Errorf("%s: unexpected read reply shape", op)
	}
	item := ack.Data.Items[0]
	// The success receipt must be the EXACT requested item; its official
	// deleted marker proves the card is gone. Wrong identity, a non-card
	// type or an empty body are bounded failures — never a guessed success
	// and never a missing sentinel.
	if item.MessageID != messageID {
		return "", fmt.Errorf("%s: reply is not the requested card", op)
	}
	if item.Deleted {
		return "", fmt.Errorf("%s: %w (status=%d code=%d)", op, ErrDashboardCardMissing, res.status, *probeCode)
	}
	if item.MsgType != "interactive" || item.Body.Content == "" {
		return "", fmt.Errorf("%s: reply is not the requested card", op)
	}
	return item.Body.Content, nil
}
