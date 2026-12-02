package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func executionCardKey(issue string) string {
	return outboxKey("execution-card", strings.ToLower(issue))
}

func executionRole(role string) string {
	switch role {
	case "lead":
		return "Lead"
	case "worker":
		return "Worker"
	case "reviewer", "review":
		return "Review"
	default:
		return "执行器"
	}
}

func executionRunLine(event string, run daemonclient.RunLifecycle) string {
	role := executionRole(run.Role)
	if run.Label == "worktree setup" {
		role = "工作目录初始化"
	} else if run.Role == "worker" && run.Label != "" {
		role += " · " + oneLine(run.Label, 60)
	}
	if event == "run.started" {
		if run.Role == "worker" {
			return "已派发 " + role
		}
		return role + " 已开始"
	}
	switch run.Status {
	case "failed", "interrupted", "cancelled", "stopped", "unknown":
		line := role + " 未完成"
		if run.Summary != "" {
			line += " · " + oneLine(run.Summary, 200)
		}
		return line
	case "done", "completed", "succeeded":
		return role + " 已完成"
	default:
		return ""
	}
}

func executionActivity(progress daemonclient.Progress) string {
	role := executionRole(progress.Role)
	switch progress.Type {
	case "thinking":
		return role + " · 正在分析"
	case "file_edit", "file_read":
		verb := "读取文件"
		if progress.Type == "file_edit" {
			verb = "修改文件"
		}
		line := role + " · " + verb
		path, ok := strings.CutPrefix(progress.Action, progress.Type+" ")
		if ok && filepath.IsLocal(path) && !strings.ContainsAny(path, "\r\n\t") {
			line += " " + oneLine(path, 100)
		}
		return line
	case "bash":
		// Summarize recognizable actions without sending raw shell arguments.
		command := strings.ToLower(progress.Action)
		switch {
		case strings.Contains(command, "typecheck"), strings.Contains(command, " tsc "):
			return role + " · 类型检查"
		case strings.Contains(command, "run build"), strings.Contains(command, "build --"), strings.Contains(command, "go build"):
			return role + " · 运行构建"
		case strings.Contains(command, "run test"), strings.Contains(command, "go test"), strings.Contains(command, "vitest"), strings.Contains(command, "pytest"):
			return role + " · 运行测试"
		case strings.Contains(command, " install"), strings.Contains(command, "npm ci"):
			return role + " · 准备依赖"
		default:
			return role + " · 运行命令"
		}
	}
	return ""
}

func executionActive(state string) bool {
	return state == stateRunning || state == stateReviewing || state == stateMerging
}

// The latest outbox snapshot is the card's durable timeline. Replayed
// events reuse their keys, and a fresh run starts a new timeline in the
// existing card message rather than reopening an old Feishu conversation.
func (s *Service) recordExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string) error {
	if ref.issueKey == "" || ref.mode == config.NotifyQuiet || eventID == "" {
		return nil
	}
	if final == "" && (line == "" || !executionActive(ref.state)) {
		return nil
	}
	anchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestIntakeCardProgress(ctx, anchor, math.MaxInt)
	first := isNotFound(err)
	if err != nil && !first {
		return err
	}
	if first && final != "" {
		return nil
	}
	card := store.IntakeCard{Anchor: anchor, Finished: final != "", CardOnly: true}
	key := anchor
	if !first {
		key = anchor + "/update/" + eventID
		var previous store.OutboundPayload
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return err
		}
		if final != "" && previous.IntakeCard != nil && previous.IntakeCard.Finished && final == previous.Text {
			return nil
		}
		if previous.IntakeCard != nil && (final != "" || !previous.IntakeCard.Finished) {
			card.Timeline = previous.IntakeCard.Timeline
		}
	}
	if line != "" {
		if n := len(card.Timeline); n > 0 && card.Timeline[n-1] == line {
			return nil
		}
		card.Timeline = append(card.Timeline, line)
		if len(card.Timeline) > 16 {
			card.Timeline = card.Timeline[len(card.Timeline)-16:]
		}
	}
	encoded, err := encodePayload(store.OutboundPayload{Text: final, ReplyTo: ref.rootMessage, IntakeCard: &card})
	if err != nil {
		return err
	}
	_, err = s.Store.EnqueueOutbox(ctx, store.Outbox{
		Key: key, IssueKey: ref.issueKey, Bot: ref.bot, ChatID: ref.chatID,
		RootMessageID: ref.rootMessage, ThreadID: ref.threadID, Payload: encoded,
	})
	return err
}

func (s *Service) notifyIndexedTask(ctx context.Context, st *nodeState, route config.Route, binding *store.Binding, task daemonclient.Task) error {
	var final string
	switch task.State {
	case stateNeedsInput:
		final = "等待补充信息"
	case stateReadyMerge:
		final = "验证结束 · 等待合并审批"
	case stateReconcile:
		final = "本轮执行暂停 · 等待人工核对"
	case stateMerged:
		final = "已合并交付"
	case stateCancelled:
		final = "任务已取消"
	}
	if final != "" {
		ref := taskRef{issueKey: task.IssueKey, state: task.State, mode: route.NotifyMode, bot: binding.Bot,
			chatID: binding.ChatID, threadID: binding.ThreadID, rootMessage: binding.RootMessageID}
		if err := s.recordExecutionLine(ctx, ref, fmt.Sprintf("state/%s/%d", task.State, task.Revision), "", final); err != nil {
			return err
		}
	}
	s.indexTask(st, route, binding, &task)
	return s.notifyTaskEvent(ctx, route, binding, task, st.client)
}
