package feishu

// The scheduled attention digest card (issue #242): one Schema 2.0 summary
// per route group listing every blocked task that crossed its minimum age,
// with human stages, bounded ages, the downstream waiting_deps count (always
// shown, including zero), validated GitHub links, explicit overflow markers
// and a closing task/topic direction. The card and its text fallback share
// the attention transports' strict single-POST gated exchange: exactly one
// HTTP request per acknowledged write, the caller's gate running
// immediately before the send, confirmed card rejections classified by the
// same code set, and every uncertain outcome left to the caller — never
// replayed here.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// The digest reuses Feishu's reply/create interactive budget of 30 KB.
	// Leave headroom for service-side markup expansion, the fixed header and
	// the trusted notices, and a separate per-block budget mirroring the
	// attention card bounds.
	digestReplyMaxBytes = 27_000
	digestBlockMaxBytes = 12_000
	// digestHeadingRunes bounds the trusted heading line.
	digestHeadingRunes = 200
	// digestItemLineRunes bounds one rendered item line (identifier, human
	// stage, bounded age and downstream direction).
	digestItemLineRunes = 600
	// digestNoticeRunes bounds one trusted notice line.
	digestNoticeRunes = 300
	// digestNoticeReserve bytes reserved for the overflow line, notices, the
	// closing direction and envelope overhead before item elements are
	// admitted.
	digestNoticeReserve = 3 * 1024
)

// DigestFooter is the trusted closing line rendered in both formats: a short
// direction to the task/topic. It carries no command hints — actions stay in
// each task's own topic under its phase-valid operations.
const DigestFooter = "请在对应任务话题内处理。"

// ErrDigestCardInvalid identifies a local failure before any Feishu write:
// the digest content or its wire size cannot be rendered safely. Nothing was
// sent and no claim exists.
var ErrDigestCardInvalid = errors.New("invalid digest card")

// DigestItem is one rendered digest row plus its validated links. Line must
// be system-generated text; the renderer escapes and bounds it defensively
// anyway. Links are rendered as trailing markdown elements only when they
// pass AttentionLinkKind (canonical GitHub URLs); any other value is
// dropped, never rendered.
type DigestItem struct {
	Line string
	// IssueLink is the canonical issue URL; PRLink the canonical PR URL.
	// Both are rendered when present.
	IssueLink string
	PRLink    string
}

// DigestCardContent is the trusted digest content. Rows are admitted whole
// until the wire budget is reached; dropped rows are counted into one
// explicit overflow element (「另有 N 项未展示」), never silently lost.
type DigestCardContent struct {
	Heading string
	Items   []DigestItem
	// Notices are trusted caveat lines (task-detail incompleteness, snapshot
	// node visibility, mention overflow) rendered before the closing
	// direction.
	Notices []string
}

// ValidMentionOpenIDs returns the well-formed, order-preserved, deduplicated
// open ids that may become native <at> markup. Anything else — including
// hostile strings that merely look like open ids — is filtered before any
// rendering, so untrusted text can never inject mentions.
func ValidMentionOpenIDs(ids []string) []string { return dedupeMentions(ids) }

// digestLine sanitizes one trusted single-line field: control characters are
// dropped (newlines collapse to spaces so a row can never split into a
// forged extra line), at-markup is escaped both raw and HTML-entity encoded,
// and the result is rune-bounded.
func digestLine(text string, limit int) string {
	text = strings.ReplaceAll(text, "\r\n", " ")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, text)
	text = encodedAngle.ReplaceAllString(escapeAtMarkup(strings.TrimSpace(text)), "＜")
	if utf8.RuneCountInString(text) > limit {
		if limit < 1 {
			return ""
		}
		return string([]rune(text)[:limit-1]) + "…"
	}
	return text
}

// RenderDigestCard returns the exact Schema 2.0 content used on the wire.
// Rows are admitted whole until the envelope budget (minus the reserved
// notice headroom) is exhausted; the remaining count becomes one explicit
// overflow element so truncation is always visible. Heading, rows and
// notices are each escaped and bounded; both validated links of an admitted
// row are always rendered together.
func RenderDigestCard(content DigestCardContent, mentionOpenIDs []string) (string, error) {
	heading := digestLine(content.Heading, digestHeadingRunes)
	if heading == "" {
		return "", fmt.Errorf("%w: missing heading", ErrDigestCardInvalid)
	}
	markdown := func(text string) map[string]string {
		return map[string]string{"tag": "markdown", "content": text}
	}
	elements := make([]any, 0, len(content.Items)+len(content.Notices)+4)
	elements = append(elements, markdown(heading))

	var mentions []string
	for _, id := range dedupeMentions(mentionOpenIDs) {
		mentions = append(mentions, "<at id="+id+"></at>")
	}
	used := digestFixedBytes(elements)
	if len(mentions) > 0 {
		mentionEl := markdown(strings.Join(mentions, " "))
		elements = append(elements, mentionEl)
		used += digestElementBytes(mentionEl)
	}

	// Rows are admitted whole; each admitted row carries both of its
	// validated links, so a dropped row never orphans a link and an admitted
	// row never loses one.
	shown := 0
	for _, item := range content.Items {
		line := digestLine(item.Line, digestItemLineRunes)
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
		size := digestElementBytes(el)
		if used+size > digestReplyMaxBytes-digestNoticeReserve {
			break
		}
		elements = append(elements, el)
		used += size
		shown++
	}
	if hidden := len(content.Items) - shown; hidden > 0 {
		el := markdown(digestLine(
			fmt.Sprintf("另有 %d 项未展示（共 %d 项）。", hidden, len(content.Items)), digestNoticeRunes))
		elements = append(elements, el)
		used += digestElementBytes(el)
	}
	for _, notice := range content.Notices {
		line := digestLine(notice, digestNoticeRunes)
		if line == "" {
			continue
		}
		el := markdown(line)
		elements = append(elements, el)
		used += digestElementBytes(el)
	}
	elements = append(elements, markdown(DigestFooter))

	data, err := json.Marshal(map[string]any{
		"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"header": map[string]any{
			"title":    map[string]string{"tag": "plain_text", "content": "待人工介入汇总"},
			"template": "orange",
		},
		"body": map[string]any{"elements": elements},
	})
	if err != nil {
		return "", fmt.Errorf("%w: encode content", ErrDigestCardInvalid)
	}
	// Measure with the actual envelope encoder and placeholder key/chat id
	// (UUIDs and ids derived from any values have the same length), mirroring
	// the attention card's wire budget check on the create path.
	body, err := marshalThreadCreate("oc_digest_size_check", "digest-size-check", "interactive", string(data))
	if err != nil || len(body) > digestReplyMaxBytes {
		return "", fmt.Errorf("%w: create exceeds the byte budget", ErrDigestCardInvalid)
	}
	for _, el := range elements {
		if m, ok := el.(map[string]string); ok && attentionCardBlockWireSize(m["content"]) > digestBlockMaxBytes {
			return "", fmt.Errorf("%w: block exceeds the byte budget", ErrDigestCardInvalid)
		}
	}
	return string(data), nil
}

// digestElementBytes measures one rendered element with both JSON escaping
// layers, mirroring attentionCardBlockWireSize.
func digestElementBytes(el any) int {
	encoded, err := json.Marshal(el)
	if err != nil {
		return digestReplyMaxBytes // refuse admission on encode failure
	}
	inner, err := json.Marshal(string(encoded))
	if err != nil {
		return digestReplyMaxBytes
	}
	return len(inner)
}

// digestFixedBytes measures the skeleton the item loop must fit inside.
func digestFixedBytes(elements []any) int {
	total := 2 * 1024 // header, schema/config envelope, closing direction and JSON padding headroom
	for _, el := range elements {
		total += digestElementBytes(el)
	}
	return total
}

// SendDigestCard creates the digest card as a new group-level message
// addressed by the chat locator: one strict gated POST reusing the attention
// create path's acknowledgement classification (confirmed throttle, definite
// card refusal, ambiguous results that must never be replayed).
// beforeDispatch is the caller's durable claim + window-recheck gate.
func (c *Client) SendDigestCard(ctx context.Context, chatID, key string, content DigestCardContent, mentions []string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	rendered, err := RenderDigestCard(content, mentions)
	if err != nil {
		return SentMessage{}, err
	}
	return c.sendAttention(ctx, "feishu send digest card", chatID, key, "interactive", rendered, beforeDispatch)
}

// The digest text fallback uses the existing SendAttentionText: a new
// group-level message addressed by the chat locator with its own distinct
// idempotency key, gated exactly the same way, permitted only after a
// confirmed card rejection.
