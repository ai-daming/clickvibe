package team

import (
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// proposalText renders the Lead's body-change proposal for the public
// comment thread. The before side is the issue's current body — the single
// authoritative copy — so it is referenced, not duplicated.
func proposalText(prop protocol.Proposal) string {
	var b strings.Builder
	fmt.Fprintf(&b, "【正文修改提案 · 待原提出人明确确认】\n提议标题：%s\n提议正文：\n%s\n（以上为修改后的完整标题和正文；修改前正文即工单当前内容。请在 Web 工单或飞书卡片的确认入口中明确接受或拒绝；普通回复不会改动正文。）", prop.Title, prop.Body)
	return b.String()
}
