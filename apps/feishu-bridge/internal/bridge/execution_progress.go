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
	case "reviewer", "review":
		return "Review"
	default:
		return "执行器"
	}
}

// executionWorkerTitle renders the label-first worker identity shown in the
// card list and timeline: the run label when known, a readable fallback
// otherwise, plus the actor's round suffix for subsequent turns. The 🛠️
// marker is baked into new titles and timeline lines so free-form labels are
// never mistaken for a role token; legacy "Worker #<id>…" text keeps
// rendering through the narrowly scoped role-icon compatibility path.
func executionWorkerTitle(label string, turn int) string {
	name := oneLine(label, 60)
	if name == "" {
		name = "Worker"
	}
	title := "🛠️ " + name
	if turn > 1 {
		title += fmt.Sprintf("（第 %d 轮）", turn)
	}
	return title
}

// legacyWorkerTitlePattern matches persisted legacy worker titles and the
// remainder behind them, e.g. "Worker #8（组件接入） · 正在分析".
var legacyWorkerTitlePattern = regexp.MustCompile(`^Worker #\d+(?:（([^）]*)）)?(.*)$`)

// actorWorkerTitlePattern extracts the label from a current title.
var actorWorkerTitlePattern = regexp.MustCompile(`^🛠️ (.*?)(?:（第 \d+ 轮）)?$`)

// executionWorkerLabel extracts the label embedded in a persisted worker
// title so a labelless update keeps the known label, whether it came from a
// legacy "Worker #<id>（label）" title or the current "🛠️ label（第 N 轮）" form.
func executionWorkerLabel(title string) string {
	if match := legacyWorkerTitlePattern.FindStringSubmatch(title); match != nil {
		return match[1]
	}
	if match := actorWorkerTitlePattern.FindStringSubmatch(title); match != nil {
		return match[1]
	}
	return ""
}

// DisplayWorkerTitle renders a persisted worker title for the card list and
// timeline: legacy "Worker #<id>（label）" titles lose the misleading global
// run id and gain the 🛠️ marker; current titles pass through unchanged.
func DisplayWorkerTitle(title string) string {
	if match := legacyWorkerTitlePattern.FindStringSubmatch(title); match != nil {
		label := match[1]
		if label == "" {
			label = "Worker"
		}
		return "🛠️ " + label + match[2]
	}
	if strings.HasPrefix(title, "🛠️ ") {
		return title // already in the current form
	}
	return "🛠️ " + title
}

// secretFragments matches credentials that execution card text may still
// carry. Explicit Bearer values need no minimum length.
var secretFragments = regexp.MustCompile(
	`(?i)gh[pousr]_[0-9a-zA-Z]{16,}|github_pat_[0-9a-zA-Z_]{22,}|` +
		`(\bbearer\s+)[^\s"']+|` +
		`((?:authorization|api[_-]?key|access[_-]?token|token|secret|password)["':= ]{1,3})[^\s"']{8,}|` +
		`[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@`)

// RedactCredentials masks credentials while preserving the text's formatting.
func RedactCredentials(text string) string {
	return secretFragments.ReplaceAllString(text, "${1}${2}[REDACTED]")
}

// SanitizeSummary flattens and redacts a summary before bounding it to max
// runes. The app renderer also calls it for legacy persisted worker summaries.
func SanitizeSummary(line string, max int) string {
	flat := strings.Join(strings.Fields(line), " ")
	return truncateRunes(RedactCredentials(flat), max)
}

// executionSummary folds a run result summary into one bounded redacted
// line for both the worker row activity and the timeline.
func executionSummary(summary string) string {
	return SanitizeSummary(summary, 120)
}

func executionRunLine(event string, run daemonclient.RunLifecycle) string {
	role := executionRole(run.Role, run.RunID, run.Label)
	if run.Role == "worker" {
		role = executionWorkerTitle(run.Label, executionActorTurn(run.ActorID, run.Attempt))
	}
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
		if summary := executionSummary(run.Summary); summary != "" {
			line += " · " + summary
		}
		return line
	case "done", "completed", "succeeded":
		line := role + " 已完成"
		if summary := executionSummary(run.Summary); run.Role == "worker" && summary != "" {
			line += " · " + summary
		}
		return line
	default:
		return ""
	}
}

// executionActorTurn gates the wire attempt as an actor turn: without an
// actor id the attempt never claims a turn (legacy frames stay turnless).
func executionActorTurn(actor string, attempt int64) int {
	if actor == "" || attempt < 1 {
		return 0
	}
	return int(attempt)
}

// executionRunUpdate renders the timeline line and aggregated worker row for
// one run.started/run.finished frame. Worker rows carry the actor identity
// and its 1-based turn so subsequent turns collapse onto one row per actor.
func executionRunUpdate(event string, run daemonclient.RunLifecycle) (string, time.Time, *store.ExecutionWorker) {
	at := run.StartedAt
	if event == "run.finished" {
		at = run.FinishedAt
	}
	turn := executionActorTurn(run.ActorID, run.Attempt)
	title := executionRole(run.Role, run.RunID, run.Label)
	if run.Role == "worker" {
		title = executionWorkerTitle(run.Label, turn)
	}
	status, result := "running", ""
	if event == "run.finished" {
		status, result = run.Status, executionSummary(run.Summary)
	}
	return executionRunLine(event, run), at,
		executionWorker(run.Role, run.RunID, run.ActorID, turn, run.Label, title, status, result, at)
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
	case transportNoticeType:
		_, text := transportNotice(progress.Action)
		return text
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

const transportNoticeType = "transport_notice"

type transportNoticeKind uint8

const (
	transportUnknown transportNoticeKind = iota
	transportReconnect
	transportFallback
	transportFallbackHTTPS
)

var transportCount = regexp.MustCompile(`^reconnect ([1-9][0-9]{0,2})/([1-9][0-9]{0,2})$`)

// Only exact wire forms earn the specific labels. A recognizable action
// with malformed detail still gets its fixed, generic label.
func transportNotice(action string) (transportNoticeKind, string) {
	if action == "fallback https" {
		return transportFallbackHTTPS, "已切换至 HTTPS 传输"
	}
	if match := transportCount.FindStringSubmatch(action); match != nil {
		n, _ := strconv.Atoi(match[1])
		total, _ := strconv.Atoi(match[2])
		if n <= total {
			return transportReconnect, "连接重试中（" + match[1] + "/" + match[2] + "）"
		}
	}
	fields := strings.Fields(action)
	if len(fields) > 0 {
		switch strings.ToLower(fields[0]) {
		case "reconnect":
			return transportReconnect, "连接重试中"
		case "fallback":
			return transportFallback, "传输方式降级"
		}
	}
	return transportUnknown, ""
}

// executionNoticeIdentity normalizes a notice's task/actor identity: the
// persistent actor when known, the legacy role/run pair otherwise. It is
// shared by the suppression key and the persisted step so throttled and
// accepted notices group by exactly the same evidence.
func executionNoticeIdentity(taskID, actorID, role string, runID int64) store.ExecutionNotice {
	if actorID != "" {
		return store.ExecutionNotice{TaskID: taskID, ActorID: actorID}
	}
	return store.ExecutionNotice{TaskID: taskID, Role: role, RunID: runID}
}

func executionWorker(role string, id int64, actor string, turn int, label, title, status, activity string, at time.Time) *store.ExecutionWorker {
	if role != "worker" || id == 0 {
		return nil
	}
	return &store.ExecutionWorker{RunID: id, ActorID: actor, Turn: turn, Label: label, Title: title,
		Status: status, Activity: activity, UpdatedAt: at}
}

// workerTurnTerminal reports whether a worker status is a turn outcome a
// frame can only leave behind through a newer actor turn.
func workerTurnTerminal(status string) bool {
	return status != "" && status != "running"
}

type executionWorkerMatch struct {
	index      int
	duplicate  int
	sameRun    store.ExecutionWorker
	superseded bool
}

// Both worker row updates and timeline-only notices use the same persisted
// actor, run, and outcome evidence.
func matchExecutionWorker(workers []store.ExecutionWorker, update store.ExecutionWorker) executionWorkerMatch {
	match := executionWorkerMatch{index: -1, duplicate: -1}
	if update.ActorID != "" {
		// The actor identity wins over any run-only row anywhere in the slice.
		match.index = slices.IndexFunc(workers, func(worker store.ExecutionWorker) bool {
			return worker.ActorID == update.ActorID
		})
	}
	if match.index == -1 {
		// Legacy fallback: the exact run id only.
		match.index = slices.IndexFunc(workers, func(worker store.ExecutionWorker) bool {
			return worker.RunID == update.RunID
		})
	}
	if match.index == -1 {
		return match
	}
	previous := workers[match.index]
	turnKnown := previous.Turn > 0 && update.Turn > 0
	match.superseded = update.RunID < previous.RunID || (turnKnown && update.Turn < previous.Turn)
	if match.superseded {
		return match
	}
	match.sameRun = previous
	if update.ActorID != "" && previous.ActorID != "" {
		match.duplicate = slices.IndexFunc(workers, func(worker store.ExecutionWorker) bool {
			return worker.ActorID == "" && worker.RunID == update.RunID
		})
		if match.duplicate != -1 && (previous.RunID != update.RunID || !workerTurnTerminal(previous.Status)) {
			match.sameRun = workers[match.duplicate]
		}
	}
	return match
}

func (match executionWorkerMatch) hasTerminalOutcome(runID int64) bool {
	return match.index != -1 && match.sameRun.RunID == runID && workerTurnTerminal(match.sameRun.Status)
}

// updateExecutionWorker folds one worker event into the card's aggregated
// rows and returns the resolved worker title for the timeline line. It
// reports false when the update leaves the card unchanged and returns an
// empty title when only the worker row changes. When the actor id
// is known the row is matched by that identity first, wherever it sits in
// the slice (a run-only row never wins over an existing actor row), and a
// run-only row of the very same run is reconciled away so the aggregated
// counts never double-count; legacy frames fall back to the exact run id
// only, never carrying identities across distinct legacy runs. A turn
// restarts from a terminal outcome through a newer attempt or — when either
// attempt is missing — a newer run of the same actor; late old
// progress/finish and same-turn running frames after a terminal outcome are
// rejected, timeline line included. An exact legacy row can still gain its
// actor identity after completion. A labelless update preserves the known
// label while the row title keeps the current round suffix.
func updateExecutionWorker(card *store.IntakeCard, update store.ExecutionWorker) (string, bool) {
	match := matchExecutionWorker(card.Workers, update)
	if match.superseded {
		return "", false
	}
	if match.index == -1 {
		card.Workers = append(card.Workers, update)
		return update.Title, true
	}
	index, duplicate, sameRun := match.index, match.duplicate, match.sameRun
	previous := card.Workers[index]
	turnKnown := previous.Turn > 0 && update.Turn > 0
	newTurn := (turnKnown && update.Turn > previous.Turn) || update.RunID > previous.RunID
	keepOutcome := update.Status == "running" && match.hasTerminalOutcome(update.RunID)
	enrichActor := previous.ActorID == "" && update.ActorID != ""
	heartbeat := !newTurn && update.Status == "running" && previous.Status == "running" &&
		update.Activity == "正在分析" && previous.Activity == "正在分析"
	// An unchanged activity still needs a snapshot when it enriches or
	// reconciles the worker row.
	if (keepOutcome || heartbeat) && duplicate == -1 && !enrichActor && update.Turn <= previous.Turn {
		return "", false
	}
	applied := previous
	if enrichActor {
		applied.ActorID = update.ActorID // enrich, never duplicate
	}
	if update.Turn > applied.Turn {
		applied.Turn = update.Turn
	}
	if applied.Label == "" {
		applied.Label = executionWorkerLabel(previous.Title)
	}
	if keepOutcome && sameRun.Label != "" {
		applied.Label = sameRun.Label
	}
	if update.Label != "" {
		applied.Label = update.Label
	}
	applied.Title = executionWorkerTitle(applied.Label, applied.Turn)
	applied.RunID = update.RunID
	if keepOutcome {
		applied.Status, applied.Activity, applied.UpdatedAt = sameRun.Status, sameRun.Activity, sameRun.UpdatedAt
	} else if !heartbeat {
		applied.Status, applied.Activity = update.Status, update.Activity
		if !update.UpdatedAt.IsZero() {
			applied.UpdatedAt = update.UpdatedAt
		}
	}
	card.Workers[index] = applied
	if duplicate != -1 {
		card.Workers = slices.Delete(card.Workers, duplicate, duplicate+1)
	}
	if keepOutcome || heartbeat {
		return "", true
	}
	return applied.Title, true
}

func executionActive(state string) bool {
	return state == stateRunning || state == stateReviewing || state == stateMerging
}

const (
	executionWaitingText = "等待补充信息"
	executionResumedText = "已收到回复，继续执行"
)

// appendExecutionStep appends one timeline step, folding a consecutive
// identical step with the same notice identity into the last step's group
// — first time, latest time, count. Ordinary steps carry a zero Notice, so
// they never merge into a notice group nor absorb one.
func appendExecutionStep(card *store.IntakeCard, step store.ExecutionStep) {
	steps := card.ExecutionSteps
	if n := len(steps); n > 0 && steps[n-1].Text == step.Text && !step.At.IsZero() &&
		steps[n-1].Notice == step.Notice {
		last := &steps[n-1]
		if !last.At.IsZero() && !step.At.Before(last.At) {
			if last.Since.IsZero() {
				last.Since = last.At
			}
			last.At, last.Count = step.At, max(last.Count, 1)+1
			return
		}
	}
	card.ExecutionSteps = append(steps, step)
	trimExecutionHistory(card)
}

func trimExecutionHistory(card *store.IntakeCard) {
	if omitted := len(card.ExecutionSteps) - store.ExecutionHistoryLimit; omitted > 0 {
		card.OmittedSteps += omitted
		card.ExecutionSteps = card.ExecutionSteps[omitted:]
	}
}

// executionMergedTitleMax bounds the single-line issue title carried on a
// merged compact snapshot (same budget as the standalone start message).
const executionMergedTitleMax = 120

// recordExecutionLine persists one execution-progress snapshot and enqueues
// its card write; the latest outbox snapshot is the card's durable timeline
// and worker activities keep filling it while the Lead awaits an answer.
func (s *Service) recordExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, at time.Time, worker *store.ExecutionWorker) error {
	_, err := s.enqueueExecutionLine(ctx, ref, eventID, line, final, at, worker, store.ExecutionNotice{})
	return err
}

// enqueueExecutionLine persists one execution snapshot. A non-zero notice
// identity marks a transport notice, so consecutive identical notices share
// one durable timeline group.
func (s *Service) enqueueExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, at time.Time, worker *store.ExecutionWorker, notice store.ExecutionNotice) (bool, error) {
	if ref.issueKey == "" || ref.mode == config.NotifyQuiet || eventID == "" {
		return false, nil
	}
	waiting := ref.state == stateNeedsInput
	active := executionActive(ref.state)
	transport := notice != store.ExecutionNotice{} // non-zero identity marks a transport notice
	resumeCheck := active && line == "" && final == "" && worker == nil
	if final == "" && !resumeCheck && (line == "" || (!active && !(waiting && worker != nil))) {
		return false, nil
	}
	firstAnchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestExecutionCardProgress(ctx, firstAnchor)
	first := isNotFound(err)
	if err != nil && !first {
		return false, err
	}
	if first {
		if final != "" || (resumeCheck && ref.lastAttentionID == 0) {
			return false, nil
		}
		if resumeCheck {
			// A task can first enter Feishu while waiting for human action,
			// before it has produced any progress card or run events.
			line = executionResumedText
		}
	}
	card := store.IntakeCard{Anchor: firstAnchor, Finished: final != "" || waiting, WaitingForInput: waiting, CardOnly: true, Phase: ref.state}
	if ref.state == stateMerged {
		// Merged compact summary inputs (issue #240): the bounded single-line
		// title and the delivered PR link from the bound task reference.
		card.MergedTitle = oneLine(ref.title, executionMergedTitleMax)
		card.PRURL = strings.TrimSpace(ref.prURL)
	}
	key := firstAnchor
	if !first {
		var previous store.OutboundPayload
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return false, err
		}
		if old := previous.IntakeCard; old != nil {
			// Check the previous workers before a resumed card drops terminal rows.
			if transport && worker != nil {
				match := matchExecutionWorker(old.Workers, *worker)
				if match.superseded || match.hasTerminalOutcome(worker.RunID) {
					return false, nil
				}
			}
			card.Anchor = old.Anchor
			key = card.Anchor + "/update/" + eventID
			card.LastExecutionEvent = old.LastExecutionEvent
			if final != "" && old.Finished && final == previous.Text {
				return false, nil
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
				appendExecutionStep(&card, store.ExecutionStep{Text: executionResumedText, At: at})
			case resumeCheck && old.Phase == ref.state:
				// Same active phase already persisted: nothing to update.
				return false, nil
			case final != "" || waiting || !old.Finished:
				card.Workers, card.OmittedSteps = old.Workers, old.OmittedSteps
				for _, oldLine := range old.Timeline {
					appendExecutionStep(&card, store.ExecutionStep{Text: oldLine})
				}
				card.ExecutionSteps = append(card.ExecutionSteps, old.ExecutionSteps...)
				trimExecutionHistory(&card)
			}
		}
	}
	if id, err := strconv.ParseInt(eventID, 10, 64); err == nil {
		if id <= card.LastExecutionEvent {
			return false, nil
		}
		card.LastExecutionEvent = id
	}
	if worker != nil && !transport {
		resolved, ok := updateExecutionWorker(&card, *worker)
		if !ok {
			return false, nil
		}
		if resolved == "" {
			line = ""
		} else if resolved != worker.Title {
			// Keep the generated line in sync with the row's resolved title.
			line = strings.Replace(line, worker.Title, resolved, 1)
		}
	}
	if transport {
		// Two distinct actors can share one display title; the identity
		// keeps their notice groups apart.
		appendExecutionStep(&card, store.ExecutionStep{Text: line, At: at, Notice: notice})
	} else if line != "" {
		appendExecutionStep(&card, store.ExecutionStep{Text: line, At: at})
	}
	if waiting && final == "" {
		final = executionWaitingText
	}
	encoded, err := encodePayload(store.OutboundPayload{Text: final, ReplyTo: ref.rootMessage, IntakeCard: &card})
	if err != nil {
		return false, err
	}
	return s.Store.EnqueueOutbox(ctx, store.Outbox{
		Key: key, IssueKey: ref.issueKey, Bot: ref.bot, ChatID: ref.chatID,
		RootMessageID: ref.rootMessage, ThreadID: ref.threadID, Payload: encoded,
	})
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
