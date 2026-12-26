package intake

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

type message = dialog.Message
type draft = dialog.Draft
type Duplicate = dialog.Duplicate
type Attachment = dialog.Attachment
type DraftView = dialog.DraftView

const maxAttachments = dialog.MaxAttachments

var validAttachmentName = dialog.ValidAttachmentName
var previewImage = dialog.PreviewImage
var validateIssueDraft = dialog.ValidateIssueDraft
var statusText = dialog.StatusText

//go:embed issue-contract.md
var issueContract string

var draftReplyText = dialog.DraftReplyText
var clipRunes = dialog.ClipRunes

const issueDraftingNotes = `When drafting an issue, only the outcomes confirmed by the user define the acceptance boundary. Preserve the proposer's original phrasing for confirmed outcomes without extrapolating extra effects or prohibitions; requiring one outcome does not imply prohibiting other behavior. Keep confirmed technical and verification constraints within their applicable scope, and leave unspecified implementation and verification methods to the execution team. Keep recommendations and assumptions separate from confirmed acceptance criteria. ClickVibe has no real-machine acceptance environment by default: the PR gate requires only objective evidence that can be self-verified in this environment or CI. Verification that depends on production permissions, real machines or devices, or external credentials not provided here belongs in post-deployment verification, not as a precondition blocking PR submission; write unperformed items and the post-deployment verification checklist honestly as post-deployment verification and residual risk, never as passed, unless the user explicitly requires pre-merge real-machine testing and has provided a usable environment. Verification gaps that the authorized environment can close (missing unit tests, missed failure paths, unrun project checks) still belong in the required evidence; do not use the default premise to skip them.`

func promptRole(r string) string {
	switch r {
	case "assistant":
		return "Assistant"
	case "lead":
		return "Lead"
	case "server", "system":
		return "Server"
	default:
		return "User"
	}
}

func quotePrompt(s string) string {
	return "> " + strings.ReplaceAll(s, "\n", "\n> ")
}

// writePromptMessage is the single renderer for conversation messages and
// their attachments across prompt variants.
func writePromptMessage(b *strings.Builder, role string, m message) {
	b.WriteString(promptRole(role) + ":\n" + quotePrompt(m.Text) + "\n")
	for _, a := range m.Attachments {
		if a.ID != "" {
			b.WriteString(quotePrompt(fmt.Sprintf("[Attachment] %s (%s, %d bytes) material_id=%s %s", a.Name, a.ContentType, a.Size, a.ID, a.Description)) + "\n")
		} else {
			b.WriteString(quotePrompt("[Attachment] "+a.Name+"="+a.Ref) + "\n")
		}
	}
	b.WriteString("\n")
}

// writePromptHistory renders every message it is given under its original
// speaker role; the caller owns the recent window and any archive recovery
// (#949), so this renderer no longer drops older turns on its own.
func writePromptHistory(b *strings.Builder, hist []message) {
	if len(hist) > 0 {
		b.WriteString("## Recent Conversation\n\n")
	}
	for _, m := range hist {
		m.Text = clipRunes(m.Text, 2000)
		writePromptMessage(b, m.Role, m)
	}
}

// buildDiscussPrompt 渲染普通讨论轮输入：指令、固定项目上下文、历史与当前
// 事件。不携带工单契约或开放工单列表；工单事实按需经 cv_issues 查询，此前
// 确认的约束与附件仍随历史保留。cur 为 nil 表示本轮由「开始开发」操作触发：
// 没有新的用户发言，历史按原发言角色渲染，末条消息即使是助手的建议也绝不
// 被当作新增需求（#949）。
func buildDiscussPrompt(project string, hist []message, cur *message) string {
	var b strings.Builder
	b.WriteString(modelInstructions)
	b.WriteString("\n\n# Context\n\n## Project\n\n" + project + "\n\n")
	writePromptHistory(&b, hist)
	if cur == nil {
		b.WriteString("## Current Operation\n\n提出人已点击「开始开发」。本轮没有新的用户发言：按上面的原始发言角色阅读历史，助手消息中的建议只是讨论内容，不是新增需求或授权依据。\n\n")
		return b.String()
	}
	b.WriteString("## Current Message\n\n")
	writePromptMessage(&b, cur.Role, *cur)
	return b.String()
}

// buildPreparePrompt 渲染 cv_prepare_issue 的工具结果：完整契约、起草说明
// 与本次开放工单查重快照。它只是起草依据，不含讨论指令、项目、历史或当前
// 消息。参数由共享骨架固定，只有 items 与 contract 参与渲染。
func buildPreparePrompt(_ string, items []protocol.Item, _ []message, _ string, _ []Attachment, contract string) string {
	var b strings.Builder
	b.WriteString("# Issue Contract\n\n" + contract + "\n\n")
	b.WriteString("# Issue Drafting Notes\n\n" + issueDraftingNotes + "\n\n")
	b.WriteString(renderIssueList(items))
	return b.String()
}
