package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"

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
	case "failed", "interrupted", "cancelled", "stopped", "aborted", "unknown":
		line := role + " 未完成"
		if summary := oneLine(run.Summary, 120); summary != "" {
			line += " · " + summary
		}
		return line
	case "done", "completed", "succeeded":
		line := role + " 已完成"
		if summary := oneLine(run.Summary, 120); run.Role == "worker" && summary != "" {
			line += " · " + summary
		}
		return line
	default:
		return ""
	}
}

var (
	gitActivity    = regexp.MustCompile(`(?:^|[\s;&|'"])git +(?:--no-pager +)?(status|diff|log|show)(?:[\s;&|'"]|$)`)
	workerActivity = regexp.MustCompile(`(?:^|[\s;&|'"/])cv-worker +(spawn|send|abort|close|list|status|logs)(?:[\s;&|'"]|$)`)
	fileSearch     = regexp.MustCompile(`(?:^|[\s;&|'"])(rg|grep|find|ls)(?:[\s;&|'"]|$)`)
	packageAction  = regexp.MustCompile(`(?:^|[\s;&|'"])(?:npm|pnpm|yarn)\s+(?:--(?:prefix|dir)\s+\S+\s+)?(?:run\s+)?(ci|install|build|test|typecheck|lint|view|info)(?:[\s:;&|'"]|$)`)
	searchLine     = strings.NewReplacer("\n", `\n`, "\r", `\r`, "\t", `\t`)
)

func executionSearchCommands(action string) (string, bool) {
	source := strings.TrimPrefix(action, "bash ")
	commands, err := searchCommands(source, true)
	return truncateRunes(searchLine.Replace(strings.Join(commands, "；")), 512), err == nil
}

func searchCommands(source string, unwrapShell bool) ([]string, error) {
	var commands []string
	err := syntax.NewParser().Stmts(strings.NewReader(source), func(stmt *syntax.Stmt) bool {
		syntax.Walk(stmt, func(node syntax.Node) bool {
			switch node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.Redirect:
				return false
			}
			call, ok := node.(*syntax.CallExpr)
			if !ok {
				return true
			}
			if len(call.Args) == 0 {
				return false
			}
			switch filepath.Base(call.Args[0].Lit()) {
			case "rg", "grep", "find", "ls":
				commands = append(commands, searchCommandText(source, call.Args))
			case "bash", "sh", "zsh":
				if unwrapShell && len(call.Args) == 3 && slices.Contains([]string{"-c", "-lc", "-cl"}, call.Args[1].Lit()) {
					if parts := call.Args[2].Parts; len(parts) == 1 {
						if script, ok := parts[0].(*syntax.SglQuoted); ok && !script.Dollar {
							nested, _ := searchCommands(script.Value, false)
							commands = append(commands, nested...)
						}
					}
				}
			}
			return false
		})
		return true
	})
	return commands, err
}

func searchCommandText(source string, words []*syntax.Word) string {
	args := make([]string, 0, len(words))
	find := filepath.Base(words[0].Lit()) == "find"
	for _, word := range words {
		if find && slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, word.Lit()) {
			args = append(args, "…")
			break
		}
		arg := source[word.Pos().Offset():word.End().Offset()]
		syntax.Walk(word, func(node syntax.Node) bool {
			switch node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst:
				arg = "…"
				return false
			}
			return true
		})
		args = append(args, arg)
	}
	return strings.Join(args, " ")
}

func executionActivity(progress daemonclient.Progress) string {
	switch progress.Type {
	case "thinking":
		if summary := oneLine(progress.AnalysisSummary, 160); summary != "" {
			return "分析摘要 · " + summary
		}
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
		// Keep general shell actions summarized and expose only file-search arguments.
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
			case "view", "info":
				return "查询依赖信息"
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
			if search, complete := executionSearchCommands(progress.Action); search != "" {
				return "查找项目文件 · " + search
			} else if !complete {
				return "查找项目文件（" + match[1] + "）"
			}
		}
	}
	return ""
}

func executionWorker(role string, id int64, label, status, activity string, at time.Time) *store.ExecutionWorker {
	if role != "worker" || id == 0 {
		return nil
	}
	return &store.ExecutionWorker{RunID: id, Title: executionRole(role, id, label), Status: status, Activity: activity, UpdatedAt: at}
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
		(update.Activity == "正在分析" && previous.Activity == update.Activity)) {
		return false
	}
	if update.UpdatedAt.IsZero() {
		update.UpdatedAt = previous.UpdatedAt
	}
	card.Workers[index] = update
	return true
}

func executionActive(state string) bool {
	return state == stateRunning || state == stateReviewing || state == stateMerging
}

const (
	executionWaitingText = "等待补充信息"
	executionResumedText = "已收到回复，继续执行"
)

func appendExecutionStep(card *store.IntakeCard, line string, at time.Time) {
	steps := card.ExecutionSteps
	if n := len(steps); n > 0 && steps[n-1].Text == line && !at.IsZero() {
		last := &steps[n-1]
		if !last.At.IsZero() && !at.Before(last.At) {
			if last.Since.IsZero() {
				last.Since = last.At
			}
			last.At, last.Count = at, max(last.Count, 1)+1
			return
		}
	}
	card.ExecutionSteps = append(steps, store.ExecutionStep{Text: line, At: at})
	trimExecutionHistory(card)
}

func trimExecutionHistory(card *store.IntakeCard) {
	if omitted := len(card.ExecutionSteps) - store.ExecutionHistoryLimit; omitted > 0 {
		card.OmittedSteps += omitted
		card.ExecutionSteps = card.ExecutionSteps[omitted:]
	}
}

// The latest outbox snapshot is the card's durable timeline. Worker
// activities continue filling it while the Lead awaits an answer.
func (s *Service) recordExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, at time.Time, worker *store.ExecutionWorker) error {
	if ref.issueKey == "" || ref.mode == config.NotifyQuiet || eventID == "" {
		return nil
	}
	waiting := ref.state == stateNeedsInput
	active := executionActive(ref.state)
	resumeCheck := active && line == "" && final == "" && worker == nil
	if final == "" && !resumeCheck && (line == "" || (!active && !(waiting && worker != nil))) {
		return nil
	}
	firstAnchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestExecutionCardProgress(ctx, firstAnchor)
	first := isNotFound(err)
	if err != nil && !first {
		return err
	}
	if first {
		if final != "" || (resumeCheck && ref.lastAttentionID == 0) {
			return nil
		}
		if resumeCheck {
			// A task can first enter Feishu while waiting for human action,
			// before it has produced any progress card or run events.
			line = executionResumedText
		}
	}
	card := store.IntakeCard{Anchor: firstAnchor, Finished: final != "" || waiting, WaitingForInput: waiting, CardOnly: true, Phase: ref.state}
	key := firstAnchor
	if !first {
		var previous store.OutboundPayload
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return err
		}
		if old := previous.IntakeCard; old != nil {
			card.Anchor = old.Anchor
			key = card.Anchor + "/update/" + eventID
			card.LastExecutionEvent = old.LastExecutionEvent
			if final != "" && old.Finished && final == previous.Text {
				return nil
			}
			switch {
			case active && old.Finished:
				card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
				key = card.Anchor
				for _, previousWorker := range old.Workers {
					if previousWorker.Status == "running" {
						card.Workers = append(card.Workers, previousWorker)
					}
				}
				appendExecutionStep(&card, executionResumedText, at)
			case resumeCheck && old.Phase == ref.state:
				// Same active phase already persisted: nothing to update.
				return nil
			case final != "" || waiting || !old.Finished:
				card.Workers, card.OmittedSteps = old.Workers, old.OmittedSteps
				for _, oldLine := range old.Timeline {
					appendExecutionStep(&card, oldLine, time.Time{})
				}
				card.ExecutionSteps = append(card.ExecutionSteps, old.ExecutionSteps...)
				trimExecutionHistory(&card)
			}
		}
	}
	if id, err := strconv.ParseInt(eventID, 10, 64); err == nil {
		if id <= card.LastExecutionEvent {
			return nil
		}
		card.LastExecutionEvent = id
	}
	if worker != nil && !updateExecutionWorker(&card, *worker) {
		return nil
	}
	if line != "" {
		appendExecutionStep(&card, line, at)
	}
	if waiting && final == "" {
		final = executionWaitingText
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
		final = executionWaitingText
	case stateReadyMerge:
		final = "验证结束 · 等待合并审批"
	case stateReconcile:
		final = "本轮执行暂停 · 等待人工核对"
	case stateMerged:
		final = "已合并交付"
	case stateCancelled:
		final = "任务已取消"
	}
	// Final states always refresh the card; active states refresh it on
	// phase changes only — including direct active-to-active transitions —
	// so same-active replays stay suppressed.
	if final != "" || (executionActive(task.State) && task.State != binding.LastNotifiedState) {
		ref := boundTaskRef(route, binding, &task)
		if err := s.recordExecutionLine(ctx, ref, fmt.Sprintf("state/%s/%d", task.State, task.Revision), "", final, task.UpdatedAt, nil); err != nil {
			return err
		}
	}
	s.indexTask(st, route, binding, &task)
	return s.notifyTaskEvent(ctx, route, binding, task, st.client)
}
