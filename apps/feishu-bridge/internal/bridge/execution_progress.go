package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func executionCardKey(issue string) string {
	return outboxKey("execution-card", strings.ToLower(issue))
}

func executionRole(role string, id int64, label string) string {
	switch role {
	case "lead":
		return "Lead"
	case "worker":
		name := "Worker"
		if id > 0 {
			name = fmt.Sprintf("Worker #%d", id)
		}
		if label != "" {
			name += "（" + oneLine(label, 60) + "）"
		}
		return name
	case "reviewer", "review":
		return "Review"
	default:
		return "执行器"
	}
}

func executionRunLine(event string, run daemonclient.RunLifecycle) string {
	role := executionRole(run.Role, run.RunID, run.Label)
	if run.Label == "worktree setup" {
		role = "工作目录初始化"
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
		if run.Summary != "" && (run.Role != "worker" || run.RunID == 0) {
			line += " · " + oneLine(run.Summary, 200)
		}
		return line
	case "done", "completed", "succeeded":
		return role + " 已完成"
	default:
		return ""
	}
}

func executionWorkerResult(run daemonclient.RunLifecycle) string {
	switch run.Status {
	case "failed", "interrupted", "cancelled", "stopped", "unknown":
		return oneLine(run.Summary, 200)
	default:
		return ""
	}
}

var (
	gitActivity    = regexp.MustCompile(`(?:^|[\s;&|'"])git +(?:--no-pager +)?(status|diff|log|show)(?:[\s;&|'"]|$)`)
	workerActivity = regexp.MustCompile(`(?:^|[\s;&|'"/])cv-worker +(spawn|send|abort|close|list|status|logs)(?:[\s;&|'"]|$)`)
	fileSearch     = regexp.MustCompile(`(?:^|[\s;&|'"])(rg|grep|find|ls)(?:[\s;&|'"]|$)`)
	packageAction  = regexp.MustCompile(`(?:^|[\s;&|'"])(?:npm|pnpm|yarn)\s+(?:--(?:prefix|dir)\s+\S+\s+)?(?:run\s+)?(ci|install|build|test|typecheck|lint)(?:[\s:;&|'"]|$)`)
)

func executionActivity(progress daemonclient.Progress) string {
	switch progress.Type {
	case "thinking":
		return "正在分析"
	case "file_edit", "file_read":
		verb := "读取文件"
		if progress.Type == "file_edit" {
			verb = "修改文件"
		}
		path, ok := strings.CutPrefix(progress.Action, progress.Type+" ")
		if ok && filepath.IsLocal(path) && !strings.ContainsAny(path, "\r\n\t") {
			return verb + " " + oneLine(path, 100)
		}
	case "bash":
		// Summarize recognizable actions without sending raw shell arguments.
		command := strings.ToLower(progress.Action)
		if match := workerActivity.FindStringSubmatch(command); len(match) != 0 {
			switch match[1] {
			case "spawn":
				return "派发 Worker"
			case "send":
				return "向 Worker 发送指令"
			case "abort":
				return "中止 Worker 当前轮次"
			case "close":
				return "回收 Worker 工作区"
			case "list", "status":
				return "查询 Worker 状态"
			case "logs":
				return "检查 Worker 日志"
			}
		}
		if match := packageAction.FindStringSubmatch(command); len(match) != 0 {
			switch match[1] {
			case "ci", "install":
				return "安装依赖"
			case "build":
				return "运行构建"
			case "test":
				return "运行测试"
			case "typecheck":
				return "运行类型检查"
			case "lint":
				return "运行 lint"
			}
		}
		switch {
		case strings.Contains(command, " tsc "):
			return "运行类型检查"
		case strings.Contains(command, "go build"):
			return "运行构建"
		case strings.Contains(command, "go test"), strings.Contains(command, "vitest"), strings.Contains(command, "pytest"):
			return "运行测试"
		case strings.Contains(command, "eslint"):
			return "运行 lint"
		}
		if match := gitActivity.FindStringSubmatch(command); len(match) != 0 {
			return "检查代码改动（git " + match[1] + "）"
		}
		if match := fileSearch.FindStringSubmatch(command); len(match) != 0 {
			return "查找项目文件（" + match[1] + "）"
		}
	}
	return ""
}

func executionWorker(role string, id int64, label, status, activity string) *store.ExecutionWorker {
	if role != "worker" || id == 0 {
		return nil
	}
	return &store.ExecutionWorker{RunID: id, Title: executionRole(role, id, label), Status: status, Activity: activity}
}

func updateExecutionWorker(card *store.IntakeCard, update store.ExecutionWorker) bool {
	index := slices.IndexFunc(card.Workers, func(worker store.ExecutionWorker) bool { return worker.RunID == update.RunID })
	if index == -1 {
		card.Workers = append(card.Workers, update)
		return true
	}
	previous := card.Workers[index]
	if update.Title == executionRole("worker", update.RunID, "") {
		update.Title = previous.Title
	}
	if update.Status == "running" && (previous.Status != "running" ||
		(update.Activity == "正在分析" && previous.Activity != "")) {
		return false
	}
	card.Workers[index] = update
	return previous != update
}

func executionActive(state string) bool {
	return state == stateRunning || state == stateReviewing || state == stateMerging
}

// The latest outbox snapshot is the card's durable timeline. Replayed
// events reuse their keys, and a fresh run starts a new timeline in the
// existing card message rather than reopening an old Feishu conversation.
func (s *Service) recordExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, worker *store.ExecutionWorker) error {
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
			card.Workers = previous.IntakeCard.Workers
		}
	}
	if worker != nil && !updateExecutionWorker(&card, *worker) {
		return nil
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
		if err := s.recordExecutionLine(ctx, ref, fmt.Sprintf("state/%s/%d", task.State, task.Revision), "", final, nil); err != nil {
			return err
		}
	}
	s.indexTask(st, route, binding, &task)
	return s.notifyTaskEvent(ctx, route, binding, task, st.client)
}
