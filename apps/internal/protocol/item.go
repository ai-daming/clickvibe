package protocol

import (
	"errors"
	"strings"
)

var ErrIssueNotFound = errors.New("issue not found")

// An active Lead answers in the Issue thread. Otherwise the channel can
// only report facts, irrespective of the words in the user's message.
// Reply renders the absolute next retry time of an automatic wait in
// DisplayZone; see waitnext.go.
func (it Item) Reply() string {
	if it.Status == "running" {
		return ""
	}
	text := "#" + it.Issue.ID + " " + it.description()
	if line := it.waitNextLine(); line != "" {
		text += "\n" + line
	}
	return text
}

func (it Item) Created() string {
	text := "已创建 Issue #" + it.Issue.ID + "。" + it.description()
	if it.Issue.URL != "" {
		text += "\n" + it.Issue.URL
	}
	return text
}

func (it Item) description() string {
	if it.WaitText != "" {
		return it.withPRLink(it.WaitText)
	}
	var msg string
	switch it.Status {
	case "available":
		msg = "等待 Team 领取。"
	case "starting":
		msg = "已领取，正在等待 Team 启动。"
	case "running":
		msg = "Team 正在执行。"
	case "approval":
		msg = "开发已完成，等待批准合并。"
	case "needs_input":
		_, msg = it.HandbackText()
	case "paused":
		msg = "已暂停。"
		if it.PR.Merged {
			msg = "已部分交付，等待确认下一步。"
		}
	case "cancelled":
		msg = "已取消。"
	case "queue":
		msg = "已通过独立审查，正在合并队列中等待按序合入。"
	case "blocked":
		if it.WaitKind != "" {
			// An automatic wait is the system retrying on its own schedule:
			// it never reads as a human to-do. The persisted wait line in
			// Detail is the single authoritative rendering — head with count
			// and the automatic nature, cause summarized in place by
			// waitCause (waitnext.go); the absolute next retry time is
			// appended by Reply from the structured WaitNext field, never
			// baked into the stored detail in the host's bare timezone.
			// A Detail that does not begin with a real generated wait-line
			// head — none at all, a bare cause on a very old record, or a
			// diagnostic that merely mentions 无需人工介入 mid-body — gets
			// the standalone sentence: WaitKind, not any wording in the
			// diagnostic, is the authority that the automatic-retry and
			// no-human wording stays explicit, with the (summarized or
			// verbatim redacted) cause on its own line.
			if _, _, ok := splitWaitHead(Diagnostic(it.Detail)); !ok {
				msg = waitAutoFallback(it.WaitKind, Diagnostic(it.Detail))
			}
		} else {
			msg = "当前受阻。"
		}
	case "closed":
		msg = "已关闭。"
		if it.PR.Merged {
			msg = "已完成。"
		} else if it.Result != nil && it.Result.Kind == ResultNoChanges {
			msg = "无需改动，工单已关闭。" + Diagnostic(it.Result.Detail)
		}
	default:
		msg = "状态暂时无法确认。"
	}
	switch it.Status {
	case "approval", "blocked", "needs_input", "paused", "cancelled", "available", "queue":
		if detail := strings.TrimSpace(Diagnostic(it.Detail)); detail != "" {
			// An automatic wait shows the common transient causes as the
			// short Chinese summary while keeping the wait line's head —
			// retry count and automatic, no-human wording — verbatim;
			// an unmatched cause keeps the stored redacted diagnostic.
			// Every other status keeps its cause verbatim — a genuine
			// human to-do never loses its reason.
			if it.Status == "blocked" && it.WaitKind != "" {
				// A current clock-free checks wait renders the schedule from
				// the structured WaitNext inside its heading; legacy heads
				// and other wait kinds keep their stored head verbatim.
				detail = waitLineWithNext(detail, it.WaitKind, it.WaitNext)
			}
			msg += "\n" + detail
		}
	}
	return it.withPRLink(msg)
}

func (it Item) withPRLink(msg string) string {
	if it.PR.URL != "" {
		msg += "\n" + it.PR.URL
	}
	return msg
}

// HandbackText derives the progress label and notice from verified facts.
// The human-readable detail may itself quote a question or an error.
func (it Item) HandbackText() (stage, notice string) {
	switch {
	case it.Proposal != nil:
		return "提案待确认", "请确认正文修改提案。"
	case it.Result == nil:
		return "待核实", "工单已交回，请核实情况。"
	case it.Result.Kind == ResultFailed:
		return "执行失败", "执行失败，请核对原因。"
	case it.Result.Kind == ResultNoChanges:
		return "无需改动", "团队报告无需改动，尚未确认结单。"
	case it.Result.HasQuestion():
		return "等待答复", "正在等待你的答复。"
	default:
		return "执行已停止", "执行已停止，请查看原因。"
	}
}
