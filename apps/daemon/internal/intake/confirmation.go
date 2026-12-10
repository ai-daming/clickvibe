package intake

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Natural-language confirmation of the currently displayed scope.
//
// The Feishu confirmation prompt asks the requester to review the shown scope
// and reply 「确认建单」. The existing fixed phrases stay authoritative; this
// file additionally recognizes unambiguous whole-reply approvals such as
// 「可以，就这么建」. The grammar is deliberately conservative:
//
//   - The reply must be exactly an affirmation plus a creation directive
//     that either references the displayed scope (「就这么建」, 「按这个
//     范围建单」, 「按刚才说的建」) or is a bare imperative that only counts
//     next to an affirmative head (「好的，直接建」). Anything longer,
//     decorated, or unrelated falls back to ordinary discussion.
//   - Conditional, comparative, deferral, scope-change and interrogative
//     wording is vetoed before the grammar runs.
//   - A bare imperative or a bare affirmation (「建吧」, 「可以」, 「好」)
//     is not accepted on its own; 「就这样」 without a creation verb is also
//     left in discussion.
//
// Recognition only selects the existing confirm action. Every authorization
// condition — original requester, waiting state, delivered offer, sent time,
// revision and state CAS, idempotency and the current-prompt quote anchor —
// is enforced by the unchanged decision path.
const (
	// maxApprovalRunes bounds a pure confirmation reply; anything longer is
	// ordinary discussion.
	maxApprovalRunes = 64
)

// normalizeDecisionText matches the historical decision-text normalization
// used for fixed confirmations and cancellations.
func normalizeDecisionText(text string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(text), "。！.!"))
}

// Filler between and around the segments of a confirmation reply.
const approvalSeparator = `[\s，,、．.!！;；:：~～·…—_\-嗯哦噢喔呃呀啊啦喽哈哟嘞嗷吖]*`

// approveHeadPattern matches affirmative replies that agree with the proposal.
const approveHeadPattern = `(?:好的?|好呀|好嘞|好哒|好喽|好哦|好哈|可以(?:的|呀|啊|哒)?|行(?:的|呀|吧)?|同意|赞同|赞成|没(?:问题|意见)|确认|` +
	`\b(?:ok|okay|yes|yeah|yep|sure|approv(?:e|ed))\b)`

// approveTailPattern matches polite tails that carry no decision of their own.
const approveTailPattern = `(?:谢谢|多谢|感谢|辛苦了|辛苦啦|麻烦了|有劳了|\b(?:thanks?|thank\s+you|thx)\b)`

// approveRefCorePattern matches a creation directive anchored to the
// displayed scope, in reference-then-verb or verb-then-reference order. It
// may authorize without an affirmative head. Verbs must name Issue
// creation; a scope reference with generic 执行/办 is ambiguous between
// authorizing the Issue and doing the work, so it stays in discussion.
const approveRefCorePattern = `那?就?(?:麻烦|劳驾|请|帮我)?(?:你|您)?` +
	`(?:(?:按|照|依|遵|按照|依照|根据|根據|依据)?` +
	`(?:这么|這麼|这样|這樣|这个|這個|此|该|該|如上|上述|以上|上面|刚才|剛才|刚刚|所示|前述|你说的|您说的)` +
	`(?:说的|讲的|講的)?(?:的)?(?:范围|範圍|方案|内容|內容|版本|清单|清單)?(?:的)?(?:去|来|來)?` +
	`(?:建|创建|創建|新建|建单|建單|提单|提單|开单|開單|提交)` +
	`|(?:建|创建|創建|新建|建单|建單|提单|提單|开单|開單|提交)(?:个|一個|一个)?` +
	`(?:这么|這麼|这样|這樣|这个|這個))` +
	`(?:个|一個|一个)?(?:\s?issue|\s?工单|单)?(?:吧|呗|唄|了|啦|哦|哈|嘛|就好|就行|即可|就是了|就是)*`

// approveImperativeCorePattern matches a bare creation directive such as
// 「建吧」 or 「确认建单」; it only authorizes next to an affirmative head.
const approveImperativeCorePattern = `那?就?(?:麻烦|劳驾|请|帮我)?(?:你|您)?(?:直接|尽快|现在)?` +
	`(?:确认(?:建单|建單|创建|創建|新建|提单|提單|开单|開單|提交|\s?issue|\s?工单)?|` +
	`(?:建|创建|創建|新建|建单|建單|提单|提單|开单|開單|提交)(?:个|一個|一个)?(?:\s?issue|\s?工单|单)?(?:一下)?)` +
	`(?:吧|呗|唄|了|啦|哦|哈|嘛|就好|就行|即可|就是了|就是)*`

// approveEnglishCorePattern matches the bounded English parallel.
const approveEnglishCorePattern = `\b(?:(?:go\s+ahead(?:\s+and)?|please|just)\s+){0,2}` +
	`(?:create|file|open|submit)\s+(?:it|this|one|the\s+(?:issue|ticket)|an?\s+(?:new\s+)?issue)` +
	`(?:\s+as\s+(?:proposed|shown|described|specified))?`

// approvalVetoPattern rejects conditional, comparative, deferral,
// scope-change and interrogative wording wherever it appears. 么 is only a
// veto when it does not follow 这/那, so 「就这么建」 stays acceptable.
var approvalVetoPattern = regexp.MustCompile(
	`但|不过|可是|然而|只是|另外|还有|还要|再说|再看看|再想想|再确认|再加|再改|再补|再讨论|再商量|` +
		`补充|追加|新增|修改|调整|改动|改成|换成|换掉|改个|改下|改一下|删|去掉|顺便|` +
		`先|暂时|暂不|暂停|暂缓|缓缓|等等|等下|等一下|稍等|稍后|回头|之后|以后|晚点|待会|` +
		`让我|我看看|我看下|我看一下|我想|我再|我先|我还|考虑|商量|研究|请示|请教|问问|问下|问一下|` +
		`如果|假如|要是|若是|除非|是否|能否|可不可以|能不能|会不会|要不要|好不好|行不行|` +
		`[^这那]么|吗|呢|？|\?`)

// approvesScopePattern matches a reply that is exactly an affirmation plus a
// creation directive (with polite segments around them), or a scope-anchored
// directive on its own.
var approvesScopePattern = regexp.MustCompile(`^` + approvalSeparator + `(?:` +
	approveHeadPattern + `(?:` + approvalSeparator + `(?:` + approveHeadPattern + `|` + approveTailPattern + `))*` +
	approvalSeparator + `(?:` + approveRefCorePattern + `|` + approveImperativeCorePattern + `|` + approveEnglishCorePattern + `)` +
	`|` +
	approveRefCorePattern + `)` +
	`(?:` + approvalSeparator + `(?:` + approveHeadPattern + `|` + approveTailPattern + `))*$`)

// approvesDisplayedScope reports whether a normalized reply unambiguously
// approves creating the issue with the scope that is currently displayed. It
// selects the action only; authorization is verified by the decision path.
func approvesDisplayedScope(text string) bool {
	text = normalizeDecisionText(text)
	if text == "" || utf8.RuneCountInString(text) > maxApprovalRunes {
		return false
	}
	if approvalVetoPattern.MatchString(text) {
		return false
	}
	return approvesScopePattern.MatchString(text)
}
