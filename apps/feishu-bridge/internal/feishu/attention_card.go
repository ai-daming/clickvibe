package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// The core leaves room in the text fallback for the longest trusted footer,
	// GitHub link, phase label and requester mention.
	AttentionCoreRunes     = 2600
	AttentionAppendixRunes = 3200

	// Feishu's reply API limits interactive request bodies to 30 KB.
	// Leave headroom for service-side expansion of markup. Separate block
	// budgets leave space for the card structure and the trusted footer.
	attentionReplyMaxBytes = 27_000
	attentionBlockMaxBytes = 12_000
)

type AttentionCardContent struct {
	Phase, Core, Appendix, Instructions, Link string
}

var (
	attentionLink = regexp.MustCompile(`^https://github\.com/[A-Za-z0-9-]{1,100}/([A-Za-z0-9_.-]{1,100})/(pull|issues)/[1-9][0-9]{0,19}$`)
	encodedAngle  = regexp.MustCompile(`(?i)&(?:lt;|#0*60;?|#x0*3c;?)`)
)

// AttentionLinkKind accepts only canonical GitHub issue and PR targets that
// are safe as literal Markdown destinations.
func AttentionLinkKind(link string) string {
	match := attentionLink.FindStringSubmatch(link)
	if match == nil {
		return ""
	}
	repo := match[1]
	if repo == "." || repo == ".." {
		return ""
	}
	if match[2] == "pull" {
		return "PR"
	}
	return "Issue"
}

// AttentionMarkdown bounds one untrusted block on rune boundaries and
// neutralizes Feishu's inline tag syntax while retaining standard Markdown.
func AttentionMarkdown(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, strings.ReplaceAll(text, "\r\n", "\n"))
	text = encodedAngle.ReplaceAllString(escapeAtMarkup(strings.TrimSpace(text)), "＜")
	if utf8.RuneCountInString(text) > limit {
		if limit < 1 {
			return ""
		}
		return string([]rune(text)[:limit-1]) + "…"
	}
	return text
}

// attentionCardBlockWireSize counts both JSON escaping layers because
// the inner card JSON is sent as a string in the outer reply JSON.
func attentionCardBlockWireSize(text string) int {
	inner, _ := json.Marshal(text)
	outer, _ := json.Marshal(string(inner))
	return len(outer)
}

// AttentionCardCoreFits reports whether a sanitized core, including its
// trusted introduction, fits without truncation in the rendered card.
func AttentionCardCoreFits(core string) bool {
	return utf8.RuneCountInString(core) <= AttentionCoreRunes+128 &&
		attentionCardBlockWireSize(core) <= attentionBlockMaxBytes
}

// boundAttentionCardBlock applies the wire byte budget to an already
// rune-bounded Markdown block.
func boundAttentionCardBlock(text string) string {
	if attentionCardBlockWireSize(text) <= attentionBlockMaxBytes {
		return text
	}
	runes := []rune(text)
	firstTooLarge := sort.Search(len(runes), func(n int) bool {
		return attentionCardBlockWireSize(string(runes[:n])+"…") > attentionBlockMaxBytes
	})
	return string(runes[:firstTooLarge-1]) + "…"
}

// BoundAttentionCardCore applies the same card block byte budget to an
// already sanitized core block (trusted intro, blank line, body), so
// producers clip once and every surface carries the same review body.
func BoundAttentionCardCore(core string) string {
	return boundAttentionCardBlock(core)
}

// Review-pause display phases (issue #300): the two daemon-generated review
// prompts store these phases for a specialized orange header. Display only:
// stored fields, routing and dispatch stay keyed on the needs_input kind.
const (
	// PhaseReviewWait pauses review on a human blocker; handling it and
	// replying in-thread resumes the review.
	PhaseReviewWait = "review_wait"
	// PhaseReviewRoundLimit marks the review round limit reached; a human
	// decision in-thread resumes development.
	PhaseReviewRoundLimit = "review_round_limit"
)

// ErrAttentionCardInvalid identifies a local failure before any Feishu write.
var ErrAttentionCardInvalid = errors.New("invalid attention card")

// RenderAttentionCard returns the exact Schema 2.0 content used on the wire.
func RenderAttentionCard(card AttentionCardContent, mentionOpenIDs []string) (string, error) {
	phase := card.Phase
	switch phase {
	case "needs_input", "ready_to_merge", PhaseReviewWait, PhaseReviewRoundLimit:
	case "reconcile_required":
		phase = "reconcile"
	default:
		return "", fmt.Errorf("%w: unsupported phase", ErrAttentionCardInvalid)
	}
	if strings.TrimSpace(card.Core) == "" {
		return "", fmt.Errorf("%w: missing core", ErrAttentionCardInvalid)
	}
	linkKind := AttentionLinkKind(card.Link)
	if card.Link != "" && linkKind == "" {
		return "", fmt.Errorf("%w: unsafe link", ErrAttentionCardInvalid)
	}

	plain := func(text string) map[string]string {
		return map[string]string{"tag": "plain_text", "content": text}
	}
	markdown := func(text string) map[string]string {
		return map[string]string{"tag": "markdown", "content": text}
	}
	// Account for the bridge's trusted introductory text above the bounded core.
	elements := []any{markdown(BoundAttentionCardCore(AttentionMarkdown(card.Core, AttentionCoreRunes+128)))}
	if appendix := AttentionMarkdown(card.Appendix, AttentionAppendixRunes); appendix != "" {
		elements = append(elements, map[string]any{
			"tag": "collapsible_panel", "expanded": false,
			"background_color": "grey", "padding": "8px",
			"header":   map[string]any{"title": plain("技术证据附录")},
			"elements": []any{markdown(boundAttentionCardBlock(appendix))},
		})
	}

	var mentions []string
	for _, id := range dedupeMentions(mentionOpenIDs) {
		mentions = append(mentions, "<at id="+id+"></at>")
	}
	if len(mentions) > 0 {
		elements = append(elements, markdown(strings.Join(mentions, " ")))
	}
	if card.Instructions != "" {
		elements = append(elements, markdown(strings.ReplaceAll(escapeAtMarkup(card.Instructions), "\n", "\n\n")))
	}
	if linkKind != "" {
		elements = append(elements, markdown("[查看 "+linkKind+"]("+card.Link+")"))
	}

	title, color := attentionCardHeader(phase)
	data, err := json.Marshal(map[string]any{
		"schema": "2.0", "config": map[string]bool{"update_multi": true},
		"header": map[string]any{"title": plain(title), "template": color},
		"body":   map[string]any{"elements": elements},
	})
	if err != nil {
		return "", fmt.Errorf("%w: encode content", ErrAttentionCardInvalid)
	}
	// Use the actual envelope encoder with a placeholder key. The UUID
	// generated from any key has the same length and needs no escaping.
	body, err := marshalThreadReply("attention-size-check", "interactive", string(data))
	if err != nil || len(body) > attentionReplyMaxBytes {
		return "", fmt.Errorf("%w: reply exceeds the byte budget", ErrAttentionCardInvalid)
	}
	return string(data), nil
}

// attentionCardHeader resolves the review-pause phases to their specialized
// orange headers and delegates the rest to the shared intake header table.
func attentionCardHeader(phase string) (title, template string) {
	switch phase {
	case PhaseReviewWait:
		return "审查等待人工处理", "orange"
	case PhaseReviewRoundLimit:
		return "已达到审查轮次上限", "orange"
	}
	return intakeCardHeader(IntakeCardContent{Phase: phase})
}

func (c *Client) ReplyAttentionCard(ctx context.Context, root, key string, card AttentionCardContent, mentions []string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	content, err := RenderAttentionCard(card, mentions)
	if err != nil {
		return SentMessage{}, err
	}
	return c.replyAttention(ctx, "feishu reply attention card", root, key, "interactive", content, beforeDispatch)
}

// SendAttentionCard creates a new topic root carrying the attention card:
// the create-path counterpart of ReplyAttentionCard for issues that have no
// topic yet. Same strict gated one-POST exchange and acknowledgement
// classification; the receipt's message_id is the new root itself and its
// optional thread_id names the created topic.
func (c *Client) SendAttentionCard(ctx context.Context, chatID, key string, card AttentionCardContent, mentions []string, beforeDispatch func(context.Context) error) (SentMessage, error) {
	content, err := RenderAttentionCard(card, mentions)
	if err != nil {
		return SentMessage{}, err
	}
	return c.sendAttention(ctx, "feishu send attention card", chatID, key, "interactive", content, beforeDispatch)
}
