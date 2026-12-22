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
			return "Assistant"
		case "lead":
			return "Lead"
		default:
			return "User"
		}
	}
	writeMsg := func(label string, m message) {
		b.WriteString(label + ":\n" + quote(m.Text) + "\n")
		for _, a := range m.Attachments {
			if a.ID != "" {
				b.WriteString(quote(fmt.Sprintf("[Attachment] %s (%s, %d bytes) material_id=%s %s", a.Name, a.ContentType, a.Size, a.ID, a.Description)) + "\n")
			} else {
				b.WriteString(quote("[Attachment] "+a.Name+"="+a.Ref) + "\n")
			}
		}
		b.WriteString("\n")
	}

	b.WriteString(modelInstructions)
	b.WriteString("\n\n# Context\n\n## Issue Contract\n\n" + contract + "\n\n")
	b.WriteString("## Project\n\n" + project + "\n\n")
	first := true
	for _, it := range items {
		if it.Issue.Closed {
			continue
		}
		if first {
			b.WriteString("## Open Issues\n\n")
			first = false
		}
		b.WriteString("### Issue " + it.Issue.ID + "\n")
		b.WriteString(quote("Title: "+it.Issue.Title) + "\n")
		if len(it.Issue.Labels) > 0 {
			b.WriteString(quote("Labels: "+strings.Join(it.Issue.Labels, ", ")) + "\n")
		}
		b.WriteString(quote(clipRunes(it.Issue.Body, 300)) + "\n")
		b.WriteString(quote("Status: "+statusText(it.Status)+" "+it.Status+" "+clipRunes(it.Detail, 1200)) + "\n")
		if it.PR.Head != "" {
			b.WriteString(quote("PR: "+it.PR.URL+" candidate "+it.PR.Head) + "\n")
		}
	}
	if len(hist) > 20 {
		hist = hist[len(hist)-20:]
	}
	if len(hist) > 0 {
		b.WriteString("## Recent Conversation\n\n")
	}
	for _, m := range hist {
		m.Text = clipRunes(m.Text, 2000)
		writeMsg(role(m.Role), m)
	}
	b.WriteString("# Issue Drafting Notes\n\nWhen drafting an issue, only the outcomes confirmed by the user define the acceptance boundary. Preserve the proposer's original phrasing for confirmed outcomes without extrapolating extra effects or prohibitions; requiring one outcome does not imply prohibiting other behavior. Keep confirmed technical and verification constraints within their applicable scope, and leave unspecified implementation and verification methods to the execution team. Keep recommendations and assumptions separate from confirmed acceptance criteria. ClickVibe has no real-machine acceptance environment by default: the PR gate requires only objective evidence that can be self-verified in this environment or CI. Verification that depends on production permissions, real machines or devices, or external credentials not provided here belongs in post-deployment verification, not as a precondition blocking PR submission; write unperformed items and the post-deployment verification checklist honestly as post-deployment verification and residual risk, never as passed, unless the user explicitly requires pre-merge real-machine testing and has provided a usable environment. Verification gaps that the authorized environment can close (missing unit tests, missed failure paths, unrun project checks) still belong in the required evidence; do not use the default premise to skip them.\n\n## Current Message\n\n")
	writeMsg("User", message{Role: "user", Text: text, Attachments: atts})
	return b.String()
}

var draftReplyText = dialog.DraftReplyText
var clipRunes = dialog.ClipRunes
