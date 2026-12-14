package bridge

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
	"github.com/ai-daming/clickvibe/apps/internal/reconcile"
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
// Question-mark forms ("合并？", "approve?") are never approval words: they
// receive merge-phase guidance.
func isApprovalWord(text string) bool {
	if isQuestionForm(text) {
		return false
	}
	_, ok := approvalWords[normalizeCommand(text)]
	return ok
}

// isQuestionForm reports whether the message asks a question rather than
// issuing a directive: any ? / ？ in the text marks it as a question, so a
// bare "合并？" or "approve?" receives guidance.
func isQuestionForm(text string) bool {
	return strings.ContainsAny(strings.TrimSpace(text), "?？")
}

// slashPayload parses a "<cmd> <payload>" command such as "/steer 把标题改短"
// or "/reply 蓝色". cmd must be the exact lower-cased, whitespace-trimmed
// prefix followed by whitespace. The payload is the trimmed remaining
// user text. Bare commands and look-alike prefixes ("/steered") leave
// routing to the caller.
func slashPayload(text, cmd string) (payload string, ok bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(strings.ToLower(t), cmd) {
		return "", false
	}
	rest := t[len(cmd):]
	if rest == "" {
		return "", false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	if !unicode.IsSpace(r) {
		return "", false
	}
	payload = strings.TrimSpace(rest)
	if payload == "" {
		return "", false
	}
	return payload, true
}

// knownSlashCommands is the set of command words the bridge understands.
// A message whose FIRST token is one of these is a slash-command attempt:
// recognized-and-lawful attempts dispatch directly; invalid or misplaced
// attempts get deterministic guidance for the current phase.
var knownSlashCommands = map[string]bool{
	"/steer": true, "/reply": true, "/cancel": true, "/resume": true,
	reconcile.RetryMergeCommand: true, "/resolve-unmerged": true, "/resolve_unmerged": true,
	"/approve": true, "/merge": true, "/continue": true,
}

// slashAttempt reports whether the message opens with a KNOWN command word
// (first whitespace-delimited token, case-insensitive), returning the
// command word and the exact remaining payload. A known command carrying
// trailing question marks ("/resume?", "/cancel?") is still an attempt at
// that command: a malformed form reported under its raw token so exact
// command handlers can reject it with deterministic guidance. Unknown
// leading tokens are handled by phase routing without command priority.
func slashAttempt(text string) (cmd, payload string, attempt bool) {
	t := strings.TrimSpace(text)
	if t == "" || t[0] != '/' {
		return "", "", false
	}
	head, rest := t, ""
	if i := strings.IndexFunc(t, unicode.IsSpace); i >= 0 {
		head, rest = t[:i], strings.TrimSpace(t[i+1:])
	}
	cmd = strings.ToLower(head)
	if !knownSlashCommands[cmd] {
		return cmd, rest, knownSlashCommands[strings.TrimRight(cmd, "?？")]
	}
	return cmd, rest, true
}

// IsDeterministicSlash reports whether bound-thread routing handles text as
// a slash command or deterministic command guidance in every task state.
func IsDeterministicSlash(text string) bool {
	_, _, attempt := slashAttempt(text)
	return attempt
}

// mentionsMergeRetry catches quoted or embedded retry requests that must
// receive deterministic guidance without being reclassified into an action.
func mentionsMergeRetry(text string) bool {
	for _, token := range strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("`'\"“”‘’「」『』?？.,，。!！:：()（）[]【】", r)
	}) {
		if strings.EqualFold(token, reconcile.RetryMergeCommand) {
			return true
		}
	}
	return false
}

// isCancelCommand matches a standalone "/cancel".
func isCancelCommand(text string) bool {
	return normalizeCommand(text) == "/cancel"
}

// isContinueCommand matches the exact "/continue" literal (issue #478
// continued rounds): case-insensitive with only outer whitespace
// tolerated — question marks and other punctuation are never this command,
// mirroring the reconcile commands' exact-match rule, so a mutating
// command never fires on an uncertain form.
func isContinueCommand(text string) bool {
	return strings.EqualFold(strings.TrimSpace(text), "/continue")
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

// stateLabelFor renders the label a hint quotes for a task state: a merged
// task carrying a partial-delivery record (issue #478) reads 已合并，部分交付
// — the PR merged, but the round ended with the source Issue still open and
// the requirement not finished. The hints wrap the label, so it carries no
// parentheses of its own.
func stateLabelFor(state string, partialDelivery bool) string {
	if state == stateMerged && partialDelivery {
		return "已合并，部分交付"
	}
	return stateLabel(state)
}

const (
	// maxFeishuText is the hard per-message limit (design §4).
	maxFeishuText = 3500
	// mentionReserve is the rune budget kept free per mention so the sender
	// loop can insert <at> tags without overflowing the limit.
	mentionReserve = 32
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
