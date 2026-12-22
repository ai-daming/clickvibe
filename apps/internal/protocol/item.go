package protocol

import (
	"errors"
	"strings"
)

var ErrIssueNotFound = errors.New("issue not found")

// An active Lead answers in the Issue thread. Otherwise the channel can
// only report facts, irrespective of the words in the user's message.
func (it Item) Reply() string {
	if it.Status == "running" {
		return ""
	}
	return "#" + it.Issue.ID + " " + it.description()
}

func (it Item) Created() string {
	text := "已创建 Issue #" + it.Issue.ID + "。" + it.description()
	if it.Issue.URL != "" {
		text += "\n" + it.Issue.URL
	}
	return text
}

func (it Item) description() string {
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
		msg = "正在等待你的答复。"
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
		if it.WaitKind == "checks" {
			// The persisted wait line in Detail is the single authoritative
			// rendering of a hosted-CI wait — count, absolute next check and
			// cause. The sentence here is only the fallback for a Detail-less
			// item, never a second copy beside the wait line.
			msg = ""
			if strings.TrimSpace(Diagnostic(it.Detail)) == "" {
				msg = "正在等待 CI 检查完成，通过后自动合入，无需人工介入。"
			}
		} else {
			msg = "当前受阻。"
		}
	case "closed":
		msg = "已关闭。"
		if it.PR.Merged {
			msg = "已完成。"
		}
	default:
		msg = "状态暂时无法确认。"
	}
	switch it.Status {
	case "blocked", "needs_input", "paused", "cancelled", "available", "queue":
		if detail := strings.TrimSpace(Diagnostic(it.Detail)); detail != "" {
			msg += "\n" + detail
		}
	}
	if it.PR.URL != "" {
		msg += "\n" + it.PR.URL
	}
	return msg
}
