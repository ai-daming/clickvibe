package bridge

import (
	"strings"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

// approvalWords is the exact standalone allowlist for merge approval
// (design §7). Matching is case-insensitive after trimming Unicode
// whitespace and edge punctuation (a leading slash is never stripped).
var approvalWords = map[string]struct{}{
	"/approve": {},
	"/merge":   {},
	"approve":  {},
	"merge":    {},
	"lgtm":     {},
	"ok":       {},
	"批准":       {},
	"合并":       {},
	"同意合并":     {},
	"可以合并":     {},
	"通过":       {},
}

// edgePunct reports whether r is trimmable edge punctuation. "/" is
// deliberately absent so "/merge" and "/approve" survive normalization.
func edgePunct(r rune) bool {
	switch r {
	case '!', '?', '.', ',', ';', ':', '\u00b7', '…', '-', '—', '–', '~', '*', '#',
		'(', ')', '[', ']', '{', '}', '<', '>', '"', '\'', '`', '_',
		'！', '？', '。', '，', '、', '；', '：', '（', '）', '「', '」', '『', '』',
		'【', '】', '《', '》', '“', '”', '‘', '’':
		return true
	}
	return false
}

// trimEdges strips Unicode whitespace and edge punctuation from both ends,
// keeping any leading slash intact.
func trimEdges(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || edgePunct(r)
	})
}

// normalizeCommand lowercases a message after edge trimming; it is the
// single gate for command and approval matching.
func normalizeCommand(text string) string {
	return strings.ToLower(trimEdges(strings.TrimSpace(text)))
}

// isApprovalWord reports whether the message is exactly one allowlisted
// approval word (no embedded punctuation, suffixes or extra content).
func isApprovalWord(text string) bool {
	_, ok := approvalWords[normalizeCommand(text)]
	return ok
}

// isCancelCommand matches a standalone "/cancel".
func isCancelCommand(text string) bool {
	return normalizeCommand(text) == "/cancel"
}

// stateLabel renders a daemon task state in plain Chinese for hints.
func stateLabel(state string) string {
	switch state {
	case stateMerging:
		return "合并中"
	case stateMerged:
		return "已合并交付"
	case stateCancelled:
		return "已取消"
	default:
		return state
	}
}

const (
	// maxFeishuText is the hard per-message limit (design §4).
	maxFeishuText = 3500
	// mentionReserve is the rune budget kept free per mention so the sender
	// loop can insert <at> tags without overflowing the limit.
	mentionReserve = 32
	// promptMax keeps daemon prompt text bounded inside notifications.
	promptMax = 800
	// reportMax bounds ready_to_merge change summaries.
	reportMax = 500
)

// composeOutbound builds an outbox payload: it appends the GitHub link as a
// preserved suffix and truncates to ≤3500 runes while reserving space for
// the formatter's mention tags.
func composeOutbound(body, link string, mentions []string) store.OutboundPayload {
	text := strings.TrimSpace(body)
	suffix := ""
	if link != "" {
		text = strings.TrimSuffix(strings.TrimRight(text, " \n"), link)
		text = strings.TrimRight(text, " \n")
		suffix = "\n" + link
	}
	limit := maxFeishuText - mentionReserve*len(mentions)
	runes := []rune(text)
	suffixLen := len([]rune(suffix))
	if len(runes)+suffixLen > limit {
		keep := limit - suffixLen - 1 // one rune for the ellipsis
		if keep < 0 {
			keep = 0
		}
		text = string(runes[:keep]) + "…" + suffix
	} else {
		text += suffix
	}
	return store.OutboundPayload{Text: text, MentionOpenIDs: mentions}
}

// truncateRunes bounds s to max runes with an ellipsis.
func truncateRunes(s string, max int) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) <= max {
		return string(runes)
	}
	return string(runes[:max]) + "…"
}

// oneLine flattens multi-line markdown into a single bounded line.
func oneLine(s string, max int) string {
	flat := strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
	return truncateRunes(flat, max)
}
