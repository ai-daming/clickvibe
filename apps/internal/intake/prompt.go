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

// buildPrompt 渲染中文 Markdown 提示词：指令、契约原文、项目、开放工单、最近 20 条裁剪历史与完整当前消息。
// Only unbound conversations reach the model; there is no bound variant.
// hist is the history excluding the current input.
func buildPrompt(project string, items []protocol.Item, hist []message, text string, atts []Attachment, contract string) string {
	var b strings.Builder
	quote := func(s string) string { return "> " + strings.ReplaceAll(s, "\n", "\n> ") }
	role := func(r string) string {
		switch r {
		case "assistant":
			return "助手"
		case "lead":
			return "开发"
		default:
			return "用户"
		}
	}
	writeMsg := func(label string, m message) {
		b.WriteString(label + "：\n" + quote(m.Text) + "\n")
		for _, a := range m.Attachments {
			if a.ID != "" {
				b.WriteString(quote(fmt.Sprintf("[附件] %s (%s, %d bytes) material_id=%s %s", a.Name, a.ContentType, a.Size, a.ID, a.Description)) + "\n")
			} else {
				b.WriteString(quote("[附件] "+a.Name+"="+a.Ref) + "\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString(modelInstructions)
	b.WriteString("\n\n# 背景\n\n## 契约\n\n" + contract + "\n\n")
	b.WriteString("## 项目\n\n" + project + "\n\n")
	first := true
	for _, it := range items {
		if it.Issue.Closed {
			continue
		}
		if first {
			b.WriteString("## 开放工单\n\n")
			first = false
		}
		b.WriteString("### Issue " + it.Issue.ID + "\n")
		b.WriteString(quote("标题："+it.Issue.Title) + "\n")
		if len(it.Issue.Labels) > 0 {
			b.WriteString(quote("标签："+strings.Join(it.Issue.Labels, ", ")) + "\n")
		}
		b.WriteString(quote(clipRunes(it.Issue.Body, 300)) + "\n")
		b.WriteString(quote("状态："+statusText(it.Status)+" "+it.Status+" "+clipRunes(it.Detail, 1200)) + "\n")
		if it.PR.Head != "" {
			b.WriteString(quote("PR："+it.PR.URL+" 候选 "+it.PR.Head) + "\n")
		}
	}
	if len(hist) > 20 {
		hist = hist[len(hist)-20:]
	}
	if len(hist) > 0 {
		b.WriteString("## 最近对话\n\n")
	}
	for _, m := range hist {
		m.Text = clipRunes(m.Text, 2000)
		writeMsg(role(m.Role), m)
	}
	b.WriteString("# 写单说明\n\n写单时，用户已确认的结果才是验收边界。提出人已说清的结果，尽量使用原本的表述，不替用户续写其他效果或禁止项；要求一个结果发生不等于要求其他事不发生。已确认的技术与验证条件按适用范围保留，未指定的实施与验证方式由执行成员选择。建议和推断与验收分开。\n\n## 当前消息\n\n")
	writeMsg("用户", message{Role: "user", Text: text, Attachments: atts})
	return b.String()
}

var draftReplyText = dialog.DraftReplyText
var clipRunes = dialog.ClipRunes
