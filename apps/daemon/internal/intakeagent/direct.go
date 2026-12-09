package intakeagent

import (
	"regexp"
	"strings"
)

var creationVetoPattern = regexp.MustCompile(
	`(?:不要|别|暂缓|暂停|推迟|延后|暂不|先不|不必|不用|无需|不)\s*(?:急着|立即|马上|现在|去|帮我|真的)?\s*(?:建单|提单|开单|(?:提交|创建|新建|开|建)\s*(?:个|一个|这个|任何)?\s*(?:issue|工单))` +
		`|(?:建单|开单|提单|创建\s*(?:个\s*)?(?:issue|工单)|新建\s*(?:个\s*)?(?:issue|工单))\s*(?:先等等|先等|等我|之后再说|延后|推迟|晚点|稍后|暂缓)` +
		`|(?:等我确认|等待确认|等确认|确认后|以后|回头|晚点|稍后|待我确认)[^，。；！？,;.!?\r\n]{0,12}再\s*(?:建单|提单|开单|创建|新建)` +
		`|\b(?:don['’]?t|do\s+not|never|not|without|avoid|defer|delay|postpone|hold\s+off(?:\s+(?:on|before))?|wait\s+(?:to|before))\s+(?:(?:actually|immediately|yet|now)\s+)?(?:creat(?:e|ing|ion)|fil(?:e|ing)|open(?:ing)?|submit(?:ting)?)\s+(?:(?:an?|the|this|any|a\s+new|a\s+github)\s+)?(?:issues?|tickets?|it)\b` +
		`|\b(?:no\s+(?:(?:github|new)\s+)*issues?\s+(?:yet|for\s+now)|(?:create|file|open|submit)\s+(?:it|(?:an?|the)\s+issue)\s+(?:only\s+)?(?:later|after\s+(?:i|we)\s+confirm|once\s+(?:i|we)\s+confirm))\b`,
)

// A reference to "it" or a bare deferral can veto an otherwise direct
// command. In ordinary discussion these phrases can describe the product.
var directDeferralPattern = regexp.MustCompile(
	`(?:^|[，。；！？,;.!?\n（(]|但(?:是)?)\s*(?:先等等|先等一下|先等一等|先缓缓|先不急|先放一放|稍等|暂不|等我确认|让我再想想)` +
		`|(?:^|[，。；！？,;.!?\n（(]|但(?:是)?)\s*(?:暂时|现在|先)?\s*(?:不要|别|不|不用|不必)\s*(?:急着|立即|马上|现在|真的)?\s*(?:创建|新建|提交|建|开单)\s*(?:它|了|吧)?\s*(?:$|[，。；！？,;.!?\n）)]|等我|直到)` +
		`|(?:^|[,;.!?\n(]|\b(?:but|though)\b)\s*(?:(?:but|actually|please|though)[,\s]+)*(?:wait\b|not\s+yet\b|hold\s+off\b|let\s+me\s+(?:think|confirm|check)\b|(?:don['’]?t|do\s+not)\s+(?:create|file|open|submit)\s*(?:$|[,;.!?\n)]|yet\b|until\b|for\s+now\b)|(?:defer|delay|postpone)\s+(?:(?:the|this)\s+)?(?:issue|ticket)\b)`,
)

func creationVeto(text string) bool {
	return creationVetoPattern.MatchString(strings.ToLower(text))
}

func directScope(text string) (string, bool) {
	lower := strings.ToLower(text)
	for _, prefix := range []string{
		"请新建 issue：", "请新建 issue:", "新建 issue：", "请直接创建 issue：", "请创建 issue：",
		"create an issue: ", "create issue: ",
	} {
		if strings.HasPrefix(lower, prefix) {
			return text[len(prefix):], true
		}
	}
	return "", false
}

// DirectCreate uses an anchored command with an explicit scope on the
// same line. Quoted commands, code and generic acknowledgements fail closed.
func DirectCreate(text string) bool {
	text = strings.TrimSpace(text)
	if strings.ContainsAny(text, "\r\n`>「」『』“”\"") || creationVeto(text) {
		return false
	}
	scope, ok := directScope(text)
	return ok && !directDeferralPattern.MatchString(strings.ToLower(scope)) && concreteChange(scope)
}
