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
	case "user":
		return "User"
	case "assistant":
		return "Assistant"
	case "lead":
		return "Lead"
	case "server", "system":
		return "Server"
	default:
		// An unrecognized or empty historical role is shown as unknown,
		// never promoted to the user's own voice.
		return "Unknown"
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
	return buildDiscussPromptWithContext(project, hist, cur, recoveredContext{})
}

// buildDiscussPromptWithContext adds the bounded recovery notes and the
// archived repository evidence section. Evidence records keep their
// provenance and explicit verification boundary: only archived real tool
// results checked against the current snapshot are verified facts;
// archived assistant assertions remain conversation claims and gaps stay
// visible.
func buildDiscussPromptWithContext(project string, hist []message, cur *message, recovered recoveredContext) string {
	var b strings.Builder
	b.WriteString(modelInstructions)
	b.WriteString("\n\n# Context\n\n## Project\n\n" + project + "\n\n")
	if len(recovered.Notes) > 0 || len(recovered.Blocking) > 0 {
		b.WriteString("## Recovery Notes\n\n")
		if len(recovered.Blocking) > 0 {
			// The model must know a submission would be held before it
			// burns the round on a write: name the gap so it can retry the
			// failed read or use an alternative within this same round.
			b.WriteString("- 以下关键依据未能核实或读取，本轮在补齐或改用替代读取之前不会提交草稿或建单：")
			for i, note := range recovered.Blocking {
				if i > 0 {
					b.WriteString("；")
				}
				b.WriteString(boundedNote(note))
			}
			b.WriteString("\n\n")
		}
		for _, note := range recovered.Notes {
			b.WriteString("- " + boundedNote(note) + "\n")
		}
		b.WriteString("\n")
	}
	if len(recovered.Evidence) > 0 {
		b.WriteString("## Recovered Repository Evidence\n\n")
		b.WriteString("以下条目来自既往轮次真实工具调用的归档留证，并已用现有项目快照核实。只有标记为「已核实」且与当前快照一致的条目可以作为已核实事实；标记为「版本已变化」的以当前快照结果为准；标记为「未核实」的条目是缺口，不得当作已核实结论。历史对话里的助手文字断言不是已核实证据。\n\n")
		for _, it := range recovered.Evidence {
			writeEvidence(&b, it)
		}
	}
	writePromptHistory(&b, hist)
	if cur == nil {
		b.WriteString("## Current Operation\n\n提出人已点击「开始开发」。本轮没有新的用户发言：按上面的原始发言角色阅读历史，助手消息中的建议只是讨论内容，不是新增需求或授权依据。\n\n")
		return b.String()
	}
	b.WriteString("## Current Message\n\n")
	writePromptMessage(&b, cur.Role, *cur)
	return b.String()
}

func writeEvidence(b *strings.Builder, it evidenceItem) {
	b.WriteString("### " + it.Tool + " " + evidenceLabel(it) + "\n\n")
	prov := fmt.Sprintf("- Provenance: call=%s seq=%d time=%s kind=%s model=%s cli=%s", it.CallKey, it.CallSeq, it.CallTime, it.CallKind, it.CallModel, it.CallCLI)
	b.WriteString(clipRunes(prov, 500) + "\n")
	b.WriteString("- Tool input: " + clipRunes(it.Input, 300) + "\n")
	b.WriteString(fmt.Sprintf("- Archived result version: sha256:%s (%d chars)\n", it.ArchivedDigest, len(it.Archived)))
	switch it.Status {
	case "verified":
		b.WriteString("- Claim & Verification: 已核实，与当前项目快照一致（版本相同）\n")
	case "changed":
		b.WriteString(fmt.Sprintf("- Claim & Verification: 版本已变化——归档结果与当前项目快照不一致（归档 sha256:%s，当前 sha256:%s）；归档结果仅作历史来源，以下当前快照结果为准，旧结论须按当前结果重新核实。\n", it.ArchivedDigest, it.CurrentDigest))
	default:
		b.WriteString("- Claim & Verification: 未核实（" + boundedNote(it.Reason) + "）；不得作为已核实结论。\n")
	}
	b.WriteString("- Archived result (bounded):\n" + quotePrompt(clipRunes(it.Archived, recoverEvidenceRunes)) + "\n")
	if it.Status == "changed" || it.Status == "verified" {
		label := "Current project snapshot result (authoritative, bounded):"
		if it.Status == "verified" {
			label = "Current project snapshot result (verified identical, bounded):"
		}
		b.WriteString("- " + label + "\n" + quotePrompt(clipRunes(it.Current, recoverEvidenceRunes)) + "\n")
	}
	b.WriteString("\n")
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
