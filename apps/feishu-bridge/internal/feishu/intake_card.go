package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// ErrIntakeCardRejected allows the bridge to preserve the final text reply
// when Feishu definitively rejects a card write.
var ErrIntakeCardRejected = errors.New("Feishu rejected the intake card")

type IntakeCardContent struct {
	Summary, Timeline         []string
	Result, IssueURL          string
	LogsURL                   string
	Finished, WaitingForInput bool
	// Phase picks the header in intakeCardHeader's closed set; empty or
	// unknown values keep the legacy defaults. "merged" additionally
	// switches the body to the compact merged layout.
	Phase string
	// Groups carries the per-actor rolling detail sections (issue #288):
	// one div per actor, the first line the actor title and the remaining
	// lines its activities. Callers pass sanitized, bounded text; the
	// renderer still caps the whole card by exact twice-encoded JSON size.
	Groups    []IntakeCardGroup
	Execution bool // Apply the execution-card wire budget to legacy history as well.
	Heartbeat bool // Use the heartbeat-specific rate-limit acknowledgement rule.
	// Merged compact-summary inputs (issue #240), all optional: the
	// "#<number>" issue label, the literal single-line issue title
	// (defensively rune-capped), and the clickable PR destination (Issue
	// fallback). Missing pieces degrade to readable text; they are ignored
	// outside the merged phase.
	MergedIssue, MergedTitle, MergedLink string
	// The merged layout renders each nonempty statistic as plain text.
	MergedTiming string `json:"merged_timing,omitempty"`
	MergedTokens string `json:"merged_tokens,omitempty"`
}

// IntakeCardGroup is one actor's rendered section: the title line followed
// by its activity lines, kept together so a header is never orphaned from
// its activities and vice versa.
type IntakeCardGroup struct {
	Title     string
	Lines     []string
	Priority  int // Higher priority groups get space first under wire pressure.
	UpdatedAt time.Time
}

// legacyFinishedTitle is the title a finished card had before phases; body
// result dedup keeps keying on it (see intakeCardJSON).
func legacyFinishedTitle(waiting bool) string {
	if waiting {
		return "等待补充信息"
	}
	return "本轮处理结束"
}

// intakeCardHeader resolves the header title and template together from the
// closed phase set; empty or unknown phases use the legacy defaults.
func intakeCardHeader(card IntakeCardContent) (title, template string) {
	switch card.Phase {
	case "intake":
		return "点点正在分析需求", "blue"
	case "queued":
		return "等待调度", "grey"
	case "running":
		return "点点正在开发中", "blue"
	case "reviewing":
		return "点点正在审查代码", "indigo"
	case "merging":
		return "点点正在合并 PR", "wathet"
	case "needs_input":
		return "等待补充信息", "orange"
	case "ready_to_merge":
		return "等待合并审批", "orange"
	case "reconcile":
		return "需要人工核对", "red"
	case "merged":
		return "已完成并合并", "green"
	case "cancelled":
		return "本轮处理结束", "grey"
	default:
		if card.Finished {
			return legacyFinishedTitle(card.WaitingForInput), "grey"
		}
		return "点点正在处理", "blue"
	}
}

// mergedPhase is the terminal lifecycle phase whose card renders the
// compact merged layout (issue #240) instead of the legacy three-segment
// body; every other phase, including empty and unknown ones, keeps the
// legacy rendering.
const mergedPhase = "merged"

// mergedFinalText is the final text the producer folds into merged
// snapshots; it repeats the green header, so it never counts as detail.
const mergedFinalText = "已合并交付"

// cardPlainText builds one plain_text element.
func cardPlainText(text string) map[string]string {
	return map[string]string{"tag": "plain_text", "content": text}
}

// MaxCardWireBytes is Feishu's card JSON size ceiling.
const MaxCardWireBytes = 30 * 1024

// CardWireHeadroom keeps slack for envelope and parser variance below the
// ceiling: the enforced budget is the ceiling minus this headroom.
const CardWireHeadroom = 1024

// CardWireBytes measures the exact twice-encoded PATCH body size of an
// already-rendered card JSON: the card travels as a JSON string inside
// {"content": ...}, so the wire form escapes the card JSON a second time
// and the escaped length is what counts against the ceiling.
func CardWireBytes(cardJSON string) int {
	encoded, _ := json.Marshal(cardJSON)
	return len(`{"content":`) + len(encoded) + len(`}`)
}

func intakeCardJSON(card IntakeCardContent) string {
	data := renderIntakeCard(card)
	limit := MaxCardWireBytes - CardWireHeadroom
	if (!card.Execution && len(card.Groups) == 0) || CardWireBytes(data) <= limit {
		return data
	}

	groups, summary, timeline := card.Groups, card.Summary, card.Timeline
	card.Groups = make([]IntakeCardGroup, len(groups))
	card.Summary, card.Timeline = nil, nil
	order := make([]int, 0, len(groups))
	for i := len(groups) - 1; i >= 0; i-- {
		if groupDivElement(groups[i]) != nil {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if groups[a].Priority != groups[b].Priority {
			if groups[a].Priority > groups[b].Priority {
				return -1
			}
			return 1
		}
		return groups[b].UpdatedAt.Compare(groups[a].UpdatedAt)
	})
	size := CardWireBytes(renderIntakeCard(card))
	hasGroup := false
	for _, i := range order {
		group := groups[i]
		last := len(group.Lines) - 1
		for strings.TrimSpace(group.Lines[last]) == "" {
			last--
		}
		group.Lines = group.Lines[last : last+1]
		if hasGroup {
			// After the first div, another group adds only its encoded
			// bytes and the comma separating the two elements.
			cost := groupWireBytes(group) + 1
			if size+cost <= limit {
				card.Groups[i], size = group, size+cost
			}
			continue
		}
		card.Groups[i] = group
		if candidate := CardWireBytes(renderIntakeCard(card)); candidate <= limit {
			size, hasGroup = candidate, true
		} else {
			card.Groups[i] = IntakeCardGroup{}
		}
	}

	// The latest activity gets space before optional history and summary.
	// Restore those sections and trim from their existing omission ends.
	card.Summary, card.Timeline = summary, timeline
	data = renderIntakeCard(card)
	for CardWireBytes(data) > limit {
		switch {
		case len(card.Timeline) != 0:
			card.Timeline = card.Timeline[1:]
		case len(card.Summary) != 0:
			card.Summary = card.Summary[:len(card.Summary)-1]
		default:
			return data
		}
		data = renderIntakeCard(card)
	}
	// Use remaining space for older activities in the groups that fit.
	size = CardWireBytes(data)
	for _, i := range order {
		kept := &card.Groups[i]
		if len(kept.Lines) == 0 {
			continue
		}
		lines := groups[i].Lines
		last := len(lines) - 1
		for strings.TrimSpace(lines[last]) == "" {
			last--
		}
		cost := groupWireBytes(*kept)
		for start := last - 1; start >= 0; start-- {
			previous := kept.Lines
			kept.Lines = lines[start : last+1]
			newCost := groupWireBytes(*kept)
			if size+newCost-cost > limit {
				kept.Lines = previous
				break
			}
			size, cost = size+newCost-cost, newCost
		}
	}
	return renderIntakeCard(card)
}

func groupWireBytes(group IntakeCardGroup) int {
	div, _ := json.Marshal(groupDivElement(group))
	return CardWireBytes(string(div)) - CardWireBytes("")
}

func renderIntakeCard(card IntakeCardContent) string {
	title, color := intakeCardHeader(card)
	var elements []any
	if card.Phase == mergedPhase {
		elements = mergedCardElements(card)
	} else {
		elements = legacyCardElements(card)
	}
	if link := safeMergedLink(card.LogsURL); link != "" {
		elements = append(elements, map[string]any{
			"tag":       "interactive_container",
			"padding":   "0px",
			"elements":  []any{map[string]any{"tag": "div", "text": cardPlainText("查看实时日志")}},
			"behaviors": []any{map[string]string{"type": "open_url", "default_url": link}},
		})
	}
	data, _ := json.Marshal(map[string]any{
		"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"header": map[string]any{"title": cardPlainText(title), "template": color},
		"body":   map[string]any{"elements": elements},
	})
	return string(data)
}

// progressElements renders the 处理过程 panel body: one native plain_text
// div per actor group (issue #288) — the first line the actor title, the
// remaining lines its activities — followed by the legacy single timeline
// div so old Workers/ExecutionSteps/Timeline history keeps rendering. A
// group without any renderable line is dropped whole, never leaving a bare
// header behind.
func progressElements(card IntakeCardContent) []any {
	elements := make([]any, 0, len(card.Groups)+1)
	for _, group := range card.Groups {
		if div := groupDivElement(group); div != nil {
			elements = append(elements, div)
		}
	}
	if len(elements) == 0 || len(card.Timeline) != 0 {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(strings.Join(card.Timeline, "\n"))})
	}
	return elements
}

// groupDivElement renders one actor group as a single plain_text div: the
// first line is the title, the remaining lines are the activities. It
// returns nil — dropping the group whole — when the header is missing (no
// activity is ever orphaned under a titleless div) or when the group has
// no activity lines (no bare header is ever rendered).
func groupDivElement(group IntakeCardGroup) map[string]any {
	title := strings.TrimSpace(group.Title)
	if title == "" {
		return nil
	}
	lines := make([]string, 0, len(group.Lines)+1)
	lines = append(lines, title)
	for _, line := range group.Lines {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 1 {
		return nil
	}
	return map[string]any{"tag": "div", "text": cardPlainText(strings.Join(lines, "\n"))}
}

// legacyCardElements is the pre-phase body renderer kept for every non-
// merged phase (and for empty or unknown phases): visible summary, the
// progress panel, and — on finished cards — the result block and Issue
// link. Its layout, including the legacy-title result dedup, must stay
// byte-identical to the renderer before issue #240.
func legacyCardElements(card IntakeCardContent) []any {
	progress := map[string]any{
		"tag": "collapsible_panel", "expanded": !card.Finished,
		"background_color": "grey", "padding": "8px",
		"header":   map[string]any{"title": cardPlainText("处理过程")},
		"elements": progressElements(card),
	}
	elements := make([]any, 0, 4)
	if len(card.Summary) > 0 {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(strings.Join(card.Summary, "\n"))})
	}
	elements = append(elements, progress)
	if card.Finished {
		result := card.Result
		if card.IssueURL != "" {
			result = strings.Trim(strings.ReplaceAll(result, card.IssueURL, ""), " ：:\n")
		}
		// Dedup keys on the legacy finished title, not the phase header, so
		// body layout stays identical to the pre-phase renderer.
		if result != "" && result != legacyFinishedTitle(card.WaitingForInput) {
			resultBlock := map[string]any{"tag": "div", "text": cardPlainText(clipOutgoing(result, 0))}
			elements = append([]any{resultBlock}, elements...)
		}
		if card.IssueURL != "" {
			elements = append([]any{map[string]any{"tag": "markdown", "content": "[查看 Issue](" + card.IssueURL + ")"}}, elements...)
		}
	}
	return elements
}

const (
	mergedStatusPrefix = "✅ "
	mergedSeparator    = "："
)

// mergedTitleRuneCap is a defensive payload cap on the flattened title,
// unrelated to rendering: Feishu's native plain_text lines:1 already bounds
// the visible line, the cap only keeps pathological historical payloads off
// the wire.
const mergedTitleRuneCap = 100

// capMergedTitle bounds the title to mergedTitleRuneCap runes, appending an
// ellipsis on a cut.
func capMergedTitle(title string) string {
	runes := []rune(title)
	if len(runes) <= mergedTitleRuneCap {
		return title
	}
	return string(runes[:mergedTitleRuneCap]) + "…"
}

// destinationEscaper percent-encodes the literal ASCII characters an HTTPS
// destination must not carry raw: a space and raw angle brackets are
// invalid URL characters, and Chromium reads a raw path backslash as a
// separator, silently changing the destination. Valid URL punctuation such
// as parentheses and existing percent escapes stay verbatim.
var destinationEscaper = strings.NewReplacer(
	" ", "%20", `\`, "%5C", "<", "%3C", ">", "%3E",
)

// safeMergedLink returns a trimmed http(s) URL fit for the native open_url
// behavior: a parseable URL with an explicit http(s) scheme, a nonempty
// hostname and no userinfo; control characters and whitespace other than
// the plain space are refused. The four raw characters an HTTPS destination
// must not carry (space, backslash, angle brackets) are percent-encoded;
// valid URL punctuation such as parentheses and existing percent escapes
// stay verbatim, never double-encoded.
func safeMergedLink(link string) string {
	link = strings.TrimSpace(link)
	if strings.ContainsFunc(link, func(r rune) bool {
		return unicode.IsControl(r) || (r != ' ' && unicode.IsSpace(r))
	}) {
		return ""
	}
	link = destinationEscaper.Replace(link)
	target, err := url.Parse(link)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" || target.User != nil {
		return ""
	}
	return link
}

// mergedSummaryRow renders the compact merged summary row (issue #240) as
// native Schema 2.0 wire: one single-line plain_text div carrying the "✅ "
// status prefix, the "#<number>" issue label and the literal — never
// escaped — flattened title. When a safe destination exists (the PR link
// first, the Issue URL second) the div is nested in a zero-padding
// interactive_container whose single open_url behavior makes the whole row
// clickable; without one the bare single-line div stays readable text. An
// empty label and title degrade to the link-only 查看详情 label, or to the
// readable completion line when no destination is valid either.
func mergedSummaryRow(card IntakeCardContent) map[string]any {
	label, title := strings.TrimSpace(card.MergedIssue), capMergedTitle(strings.Join(strings.Fields(card.MergedTitle), " "))
	switch {
	case label != "" && title != "":
		label += mergedSeparator + title
	case label == "":
		label = title
	}
	text := label
	link := safeMergedLink(card.MergedLink)
	if link == "" {
		link = safeMergedLink(card.IssueURL)
	}
	if text == "" {
		if link != "" {
			text = "查看详情"
		} else {
			text = "本次需求已完成合并。"
		}
	}
	div := map[string]any{
		"tag":  "div",
		"text": map[string]any{"tag": "plain_text", "content": mergedStatusPrefix + text, "lines": 1},
	}
	if link == "" {
		return div
	}
	return map[string]any{
		"tag":       "interactive_container",
		"padding":   "0px",
		"elements":  []any{div},
		"behaviors": []any{map[string]string{"type": "open_url", "default_url": link}},
	}
}

// mergedResultPadding reports whether r is edge filler (whitespace or
// punctuation) used only to identify filler-only results.
func mergedResultPadding(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsPunct(r)
}

// mergedResultDetail keeps the exact stored result text — punctuation,
// whitespace and any embedded Issue URL included; the URL-stripped,
// whitespace/punctuation-trimmed form only identifies filler-only or
// header-repeating results, which yield no detail.
func mergedResultDetail(card IntakeCardContent) string {
	detect := card.Result
	if card.IssueURL != "" {
		detect = strings.ReplaceAll(detect, card.IssueURL, "")
	}
	switch strings.TrimFunc(detect, mergedResultPadding) {
	case "", legacyFinishedTitle(card.WaitingForInput), mergedFinalText:
		return ""
	}
	return card.Result
}

// mergedDetailPanel folds the worker summaries, meaningful result detail,
// the per-actor grouped sections and the timeline into one panel, always
// default-collapsed. Each group is joined and trimmed once; blank groups
// stay omitted, so neither an empty panel nor blank children ever render.
func mergedDetailPanel(card IntakeCardContent) map[string]any {
	var elements []any
	if summary := strings.TrimSpace(strings.Join(card.Summary, "\n")); summary != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(summary)})
	}
	if detail := mergedResultDetail(card); detail != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(clipOutgoing(detail, 0))})
	}
	for _, group := range card.Groups {
		if div := groupDivElement(group); div != nil {
			elements = append(elements, div)
		}
	}
	if timeline := strings.TrimSpace(strings.Join(card.Timeline, "\n")); timeline != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(timeline)})
	}
	if len(elements) == 0 {
		return nil
	}
	return map[string]any{
		"tag": "collapsible_panel", "expanded": false,
		"background_color": "grey", "padding": "8px",
		"header":   map[string]any{"title": cardPlainText("处理过程")},
		"elements": elements,
	}
}

func mergedCardElements(card IntakeCardContent) []any {
	elements := []any{mergedSummaryRow(card)}
	if line := mergedStatLine(card.MergedTiming, 400); line != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(line)})
	}
	if line := mergedStatLine(card.MergedTokens, 1000); line != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": cardPlainText(line)})
	}
	if panel := mergedDetailPanel(card); panel != nil {
		elements = append(elements, panel)
	}
	return elements
}

// mergedStatLine bounds stored text and preserves the joiner in emoji.
func mergedStatLine(raw string, limit int) string {
	text := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r) && r != '\u200d':
			return -1
		default:
			return r
		}
	}, raw)
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return string(runes)
}

// intakeCardRejectedStatus reports the HTTP statuses under which Feishu has
// definitively processed and refused an intake-card write (client errors: a
// bad request, missing permission, or an unknown message). 5xx statuses are
// deliberately absent: the outcome is ambiguous there.
func intakeCardRejectedStatus(status int) bool {
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return true
	}
	return false
}

// intakeCardRejectedCode reports the Feishu semantic codes that definitively
// refuse an intake-card write. Any other explicit nonzero code stays a plain
// bounded failure — never ErrIntakeCardRejected.
func intakeCardRejectedCode(code int) bool {
	switch code {
	case 230001, 230099, 99991672:
		return true
	}
	return false
}

// intakeCardCreateAck classifies one bounded create result. Success is
// exactly HTTP 200 with an explicitly parsed code=0 and a valid card message
// id. Definite refusals (400/403/404, or known card-refusal codes at HTTP 200)
// wrap ErrIntakeCardRejected. Every malformed or
// ambiguous reply — non-JSON bodies, 5xx, missing/wrong-typed/truncated
// code, missing receipt — stays a bounded "create not confirmed" failure
// keeping the HTTP status and semantic code when plainly available, never
// echoing body bytes, URLs or credentials (the row's stable UUID reconciles
// a later retry; nothing is replayed here). The cached credential is
// dropped only when this exact sent token was explicitly refused at 200.
func (c *Client) intakeCardCreateAck(op string, res exchangeResult) (SentMessage, error) {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	code := "unknown"
	if probeOK && probeCode != nil {
		code = fmt.Sprint(*probeCode)
	}
	rejected := func() error {
		return fmt.Errorf("%s: %w (status=%d code=%s)", op, ErrIntakeCardRejected, res.status, code)
	}
	notConfirmed := func() error {
		if !res.truncated && !probeOK && !json.Valid(res.body) {
			return fmt.Errorf("%s: create not confirmed status=%d code=%s: non-json reply", op, res.status, code)
		}
		return fmt.Errorf("%s: create not confirmed status=%d code=%s", op, res.status, code)
	}
	if res.status == http.StatusOK && probeOK && probeCode != nil && authInvalidCode(*probeCode) {
		c.tokens.invalidateIf(res.usedToken)
	}
	if intakeCardRejectedStatus(res.status) {
		return SentMessage{}, rejected()
	}
	if res.status != http.StatusOK || !probeOK || probeCode == nil {
		return SentMessage{}, notConfirmed()
	}
	if *probeCode != 0 {
		if intakeCardRejectedCode(*probeCode) {
			return SentMessage{}, rejected()
		}
		return SentMessage{}, notConfirmed()
	}
	var ack struct {
		Data *struct {
			MessageID      *string         `json:"message_id"`
			CreateTimeJSON json.RawMessage `json:"create_time"`
		} `json:"data"`
	}
	if res.truncated || json.Unmarshal(res.body, &ack) != nil || ack.Data == nil ||
		ack.Data.MessageID == nil || !validMessageID(*ack.Data.MessageID) {
		return SentMessage{}, fmt.Errorf("%s: missing card message id status=%d code=%s", op, res.status, code)
	}
	// The create/reply response carries the message's server creation
	// timestamp when Feishu includes it; it is the comparable authoritative
	// creation fact the topic timeline orders the card by (issue #417
	// review). The field is optional and parsed tolerantly — a string or
	// number timestamp is accepted, any other JSON shape (object, array,
	// bool, null, absent, malformed) leaves the receipt timestampless —
	// so an unexpected type can never reject an otherwise-successful
	// message id into a delivery replay. The strict code/message-id
	// validation above is untouched.
	sent := SentMessage{MessageID: *ack.Data.MessageID}
	sent.SentAtMS = optionalCreateTimeMS(ack.Data.CreateTimeJSON)
	return sent, nil
}

// optionalCreateTimeMS extracts a millisecond timestamp from an optional
// create_time JSON value: a quoted string or a JSON number parse as the
// fact; any other shape — including a value that failed to decode — yields
// zero and the receipt stays timestampless.
func optionalCreateTimeMS(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return 0
	}
	switch v := value.(type) {
	case string:
		if ms, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && ms > 0 {
			return ms
		}
	case float64:
		ms := int64(v)
		if ms > 0 && float64(ms) == v {
			return ms
		}
	}
	return 0
}

// executionCardPatchCheck classifies one execution-progress PATCH response
// from a single probeSemanticCode pass. Success is exactly HTTP 200 with an
// explicitly parsed code=0; known 200 semantic refusals wrap
// ErrIntakeCardRejected, as do definite 400/403/404 refusals. For heartbeat
// PATCHes, the explicit Feishu throttle signature (HTTP 429 and code
// 99991400) is also a definite refusal. Other 429 responses and all 5xx
// remain ambiguous. Diagnostics exclude the response body.
func executionCardPatchCheck(op string, res exchangeResult, heartbeat bool) error {
	probeCode, probeOK := probeSemanticCode(res.body, res.truncated)
	code := "unknown"
	if probeOK && probeCode != nil {
		code = fmt.Sprint(*probeCode)
	}
	rejected := func(status int) error {
		return fmt.Errorf("%s: %w (status=%d code=%s)", op, ErrIntakeCardRejected, status, code)
	}
	notConfirmed := func(status int) error {
		return fmt.Errorf("%s: patch not confirmed status=%d code=%s", op, status, code)
	}
	if intakeCardRejectedStatus(res.status) {
		return rejected(res.status)
	}
	if heartbeat && res.status == http.StatusTooManyRequests && probeOK && probeCode != nil && *probeCode == 99991400 {
		return rejected(res.status)
	}
	if res.status != http.StatusOK || !probeOK || probeCode == nil {
		// 5xx, bare/malformed/unknown-code 429 and unknown-code responses
		// stay ambiguous whatever the body contained; only an explicit code
		// can speak at HTTP 200.
		return notConfirmed(res.status)
	}
	if *probeCode == 0 {
		return nil
	}
	if intakeCardRejectedCode(*probeCode) {
		return rejected(res.status)
	}
	return notConfirmed(res.status)
}

// PatchExecutionCard updates an execution-progress card, and (as the one
// common strict card-update path) any other card content, with exactly one
// HTTP PATCH (no replay, no redirects); see executionCardPatchCheck for the
// acknowledgement contract. beforeDispatch is the caller's write gate: it
// runs after transport, tenant auth and request preparation, immediately
// before the write is sent (the app acquires its durable dispatch marker
// there); a gate failure returns without sending any PATCH, and no failed
// write is ever retried. The PATCH shares the ReplyIntakeCard tenant
// credential, so a normal cold-start create → PATCH sequence of one client
// authenticates exactly once. Ordinary text sends and SDK reactions keep
// using the same cache-disabled SDK service and the shared credential.
func (c *Client) PatchExecutionCard(ctx context.Context, messageID string, card IntakeCardContent, beforeDispatch func(context.Context) error) error {
	const op = "feishu patch execution card"
	return c.patchCard(ctx, op, messageID, card, beforeDispatch)
}

// patchCard is the single strict card-update path shared by every card
// update: exactly one HTTP PATCH through the exchange machinery (no SDK
// retry loop, no redirect following), classified by executionCardPatchCheck.
// There is deliberately no SDK PATCH path for card updates.
func (c *Client) patchCard(ctx context.Context, op, messageID string, card IntakeCardContent, beforeDispatch func(context.Context) error) error {
	if !validMessageID(messageID) {
		return fmt.Errorf("%s: invalid card message id", op)
	}
	payload, err := json.Marshal(map[string]any{"content": intakeCardJSON(card)})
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
	// An explicit auth-invalid code at HTTP 200 means Feishu refused exactly
	// the credential this PATCH sent without processing the write: drop the
	// cache entry only if it is still that credential, so the next
	// independent call refreshes. 5xx (and any ambiguous body) never
	// invalidates, and the write is never retried here.
	if res.status == http.StatusOK {
		if code, ok := probeSemanticCode(res.body, res.truncated); ok && code != nil && authInvalidCode(*code) {
			c.tokens.invalidateIf(res.usedToken)
		}
	}
	return executionCardPatchCheck(op, res, card.Heartbeat)
}

// ReplyIntakeCard creates one shared card inside the original topic with
// exactly one HTTP request over the shared one-shot exchange (no SDK retry
// loop, no redirect following): the same per-Client tenant credential is
// acquired first (a failed predispatch auth fetch sends nothing) and the
// reply carries the stable idempotency UUID from the row key, so Feishu's
// UUID deduplication reconciles a later retry of an ambiguous create. See
// intakeCardCreateAck for the acknowledgement contract.
func (c *Client) ReplyIntakeCard(ctx context.Context, root, key string, card IntakeCardContent) (SentMessage, error) {
	return c.replyCard(ctx, "feishu reply intake card", root, key, intakeCardJSON(card), nil)
}

func (c *Client) replyCard(ctx context.Context, op, root, key, content string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	res, err := c.exchangeThreadReply(ctx, op, root, key, "interactive", content, beforeDispatch)
	if err != nil {
		return SentMessage{}, err
	}
	return c.intakeCardCreateAck(op, res)
}

// UpdateIntakeCard replaces the content of that same message. A finished
// state folds the timeline and puts the answer or Issue link outside it.
// Convenience wrapper for the ordinary (non-execution) card update: it
// delegates to the one strict predispatch-gated PATCH path with no gate —
// there is deliberately no SDK PATCH path for card updates. Callers that
// hold a durable dispatch marker (the app layer) call PatchExecutionCard
// directly and supply the gate.
func (c *Client) UpdateIntakeCard(ctx context.Context, messageID string, card IntakeCardContent) error {
	const op = "feishu update intake card"
	return c.patchCard(ctx, op, messageID, card, nil)
}
