package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"mvdan.cc/sh/v3/syntax"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/feishu"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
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
	name := SanitizeSummary(label, 60)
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
// carry. Explicit Bearer values need no minimum length; short secret
// assignments (token=abc) and env-style assignments (GOFLAGS=...) are
// covered so clipped command text never keeps even a short value.
var secretFragments = regexp.MustCompile(
	`(?i)gh[pousr]_[0-9a-zA-Z]{16,}|github_pat_[0-9a-zA-Z_]{22,}|` +
		`(\bbearer[\s\v\p{Z}\x{0085}]+)[^\s\v\p{Z}\x{0085}"']+|` +
		`((?:authorization|access[_-]?token|token|secret|password|passwd|pwd|pass|pw|auth)["':= ]{1,3})[^\s\p{Z}"']{8,}|` +
		`((?i:\b(?:access[_-]?token|token|secret|password|passwd|pwd|pass|pw|auth)=))[^\s\p{Z}"']{1,}|` +
		`((?-i:\b[A-Z][A-Z0-9_]{2,30}=))(?:(\x60*)\[REDACTED\](\x60*)|[^\s\p{Z}"']{4,})|` +
		`[a-z][a-z0-9+.-]*://[^\s/@]+:[^\s/@]+@`)

// workerSendPayload matches the private instruction payload behind a
// cv-worker send: everything after the fixed verb stays hidden.
var workerSendPayload = regexp.MustCompile(`(?is)(\bcv-worker\s+send\s+).*$`)

const executionKeyName = `(?:[a-z0-9_-]*[_-])?api[_-]?key|(?:[a-z0-9_-]*[_-])?(?:token|secret|password)|` + privateKeyName

var (
	executionKeyAssignment = regexp.MustCompile(`(?i)\b(?:` + executionKeyName + `)` + "[\"'`]?" + `[\s\v\p{Z}\x{0085}]*[:=]`)
	quotedExecutionKeyName = regexp.MustCompile(`(?i)\A(?:` + executionKeyName + `)\z`)
)

// Find keys on the original text so a credential containing a key never
// interrupts its enclosing value. Keep the key and any balanced quotes.
func redactExecutionKeyAssignments(text string) string {
	hits := executionKeyAssignment.FindAllStringIndex(text, -1)
	if len(hits) == 0 {
		return text
	}
	var result strings.Builder
	cursor := 0
	for i, hit := range hits {
		if hit[0] < cursor {
			continue
		}
		at := executionKeyValueStart(text, hit[1])
		if at == len(text) || nextAuthScheme.MatchString(text[at:]) || (i+1 < len(hits) && hits[i+1][0] == at) {
			continue
		}
		private := privateKeyAssignment.MatchString(text[hit[0]:hit[1]])
		start, end := at, len(text)
		switch quote := text[at]; {
		case private && quote == '`':
			start, end = privateKeyBacktickValue(text, at)
		case quote == '\'' || quote == '"' || quote == '`':
			if close := quotedExecutionKeyValueEnd(text, at, quote, private); close >= 0 {
				after := executionKeyValueStart(text, close+1)
				if after < len(text) && (text[after] == ':' || text[after] == '=') &&
					quotedExecutionKeyName.MatchString(text[at+1:close]) {
					continue // the value slot holds the next quoted key
				}
				if !private || !privateKeyQuotedSuffix(text[close+1:]) {
					start, end = at+1, close
				}
			}
		default:
			plainStart := at
			// A shell-escaped opening quote (\"value\") in a legacy row used
			// to end the plain scan at the quote itself, leaving the secret
			// behind the mask. Treat the escaped quote as the value's real
			// opening quote and mask through its matching closing quote.
			if text[at] == '\\' && at+1 < len(text) && strings.ContainsRune(`"'`+"`", rune(text[at+1])) {
				quote := text[at+1]
				// One scan over the literal boundaries: the value ends at the
				// escaped quote a shell still reads as its closing delimiter
				// (an escaped quote followed by whitespace or end of text),
				// so a later plain-quoted argument is never swallowed.
				if close := escapedQuotedValueEnd(text, at+1, quote); close >= 0 {
					start, end = at, close
				} else {
					// Unclosed: an older producer clipped the closing quote, so
					// no reliably identifiable end exists. Mask conservatively
					// through the rest of the line; later lines stay readable.
					start = at
					if nl := strings.IndexAny(text[at:], "\r\n"); nl >= 0 {
						end = at + nl
					} else {
						end = len(text)
					}
				}
				result.WriteString(text[cursor:start])
				result.WriteString("[REDACTED]")
				cursor = end
				continue
			}
			if rest, ok := strings.CutPrefix(text[at:], "[REDACTED]"); ok {
				plainStart = len(text) - len(rest)
			}
			if size := strings.IndexFunc(text[plainStart:], func(r rune) bool {
				return unicode.IsSpace(r) || strings.ContainsRune(`"'`+"`"+`,;)}]>&`, r)
			}); size >= 0 {
				end = plainStart + size
			}
			if private && ambiguousPrivateKeyValue(text, hit[1], at, end) {
				end = len(text)
			}
		}
		if start == end {
			continue
		}
		result.WriteString(text[cursor:start])
		result.WriteString("[REDACTED]")
		cursor = end
	}
	result.WriteString(text[cursor:])
	return result.String()
}

func executionKeyValueStart(text string, at int) int {
	for i, r := range text[at:] {
		if !unicode.IsSpace(r) {
			return at + i
		}
	}
	return len(text)
}

// escapedQuotedValueEnd finds the end of a value whose quotes are ALL
// backslash-escaped (\"…\") in one scan over the literal boundaries: the
// value ends at an escaped quote that a shell still reads as its closing
// delimiter — one directly followed by whitespace or end of text (the
// whole rune is decoded, so multi-byte spaces such as NBSP count), or by
// a plain quote that reopens the enclosing argument. Later plain-quoted
// arguments are never swallowed. It reports -1 when no such delimiter
// exists.
func escapedQuotedValueEnd(text string, at int, quote byte) int {
	for i := at + 1; i+1 < len(text); i++ {
		if text[i] == '\\' && text[i+1] == quote {
			if i+2 >= len(text) {
				return i + 2
			}
			r, _ := utf8.DecodeRuneInString(text[i+2:])
			if unicode.IsSpace(r) || strings.ContainsRune(`"'`+"`", rune(text[i+2])) {
				return i + 2
			}
			i++
		}
	}
	return -1
}

func quotedExecutionKeyValueEnd(text string, at int, quote byte, private bool) int {
	for i := at + 1; i < len(text); i++ {
		if text[i] == '\\' && quote != '`' {
			i++
		} else if text[i] == quote {
			if private && quote == '\'' && i+1 < len(text) && text[i+1] == quote {
				i++ // YAML single-quoted scalars escape a quote by doubling it.
				continue
			}
			return i
		}
	}
	return -1
}

// RedactCredentials masks credentials while preserving the text's formatting.
func RedactCredentials(text string) string {
	text = redactExecutionKeyAssignments(redactPrivatePEM(text))
	// Legacy snapshots can still contain invisible controls inside a key.
	// Keep their original formatting when the compact view finds no match.
	if strings.ContainsFunc(text, invisibleExecutionControl) {
		compact := stripExecutionControls(text)
		if redacted := redactExecutionKeyAssignments(redactPrivatePEM(compact)); redacted != compact {
			text = redacted
		}
	}
	return redactCredentialFragments(text)
}

func invisibleExecutionControl(r rune) bool {
	return (unicode.IsControl(r) && !unicode.IsSpace(r)) || unicode.Is(unicode.Cf, r)
}

func stripExecutionControls(text string) string {
	return strings.Map(func(r rune) rune {
		if invisibleExecutionControl(r) {
			return -1
		}
		return r
	}, text)
}

func redactCredentialFragments(text string) string {
	return workerSendPayload.ReplaceAllString(
		secretFragments.ReplaceAllString(text, "${1}${2}${3}${4}${5}[REDACTED]${6}"),
		"${1}[REDACTED]")
}

// SanitizeSummary flattens and redacts a summary before bounding it to max
// runes. Redaction runs BEFORE the fold so a multiline quoted credential is
// masked whole rather than split across the folded separators. The app
// renderer also calls it for legacy persisted worker summaries.
func SanitizeSummary(line string, max int) string {
	flat := strings.Join(strings.Fields(RedactCredentials(line)), " ")
	return truncateRunes(flat, max)
}

// executionSummary folds a run result summary into one bounded redacted
// line for both the worker row activity and the timeline.
func executionSummary(summary string) string {
	return SanitizeSummary(RedactExecutionPaths(summary), 120)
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

// executionOutcomeText renders the bare outcome without the actor prefix:
// the grouped detail window carries the actor title in its group header
// (issue #288), so only the outcome and its redacted summary remain. Empty
// for statuses without a displayable outcome (the timeline line gates the
// same cases).
func executionOutcomeText(run daemonclient.RunLifecycle) string {
	switch run.Status {
	case "failed", "interrupted", "cancelled", "stopped", "aborted", "unknown":
		text := "未完成"
		if summary := executionSummary(run.Summary); summary != "" {
			text += " · " + summary
		}
		return text
	case "done", "completed", "succeeded":
		if summary := executionSummary(run.Summary); run.Role == "worker" && summary != "" {
			return "已完成 · " + summary
		}
		return "已完成"
	default:
		return ""
	}
}

// executionGroupRole normalizes a wire role into the grouped detail
// window's closed role set. Lead and Reviewer keep their stable role
// groups; every execution unit (worker, merge and anything new) groups by
// its own actor/run identity under the worker role.
func executionGroupRole(role string) string {
	switch role {
	case "lead":
		return "lead"
	case "reviewer", "review":
		return "reviewer"
	default:
		return "worker"
	}
}

// executionDetail is one per-actor detail event flowing into the grouped
// rolling window (issue #288). Text is the bare detail without the actor
// prefix (the group header carries it).
type executionDetail struct {
	role    string
	actorID string
	runID   int64
	title   string
	text    string
}

// executionRunDetail builds the grouped detail behind a run.started /
// run.finished frame; nil when the frame carries no displayable detail.
// A dispatch never resets the window: the actor's details roll across
// attempts so the stable identity keeps its own history.
func executionRunDetail(event string, run daemonclient.RunLifecycle) *executionDetail {
	role := executionGroupRole(run.Role)
	turn := executionActorTurn(run.ActorID, run.Attempt)
	title := executionRole(run.Role, run.RunID, run.Label)
	if run.Role == "worker" {
		title = executionWorkerTitle(run.Label, turn)
	}
	if run.Label == "worktree setup" {
		role, title = "worker", "工作目录初始化"
	}
	detail := executionDetail{role: role, actorID: run.ActorID, runID: run.RunID, title: title}
	if event == "run.started" {
		if run.Role == "worker" {
			detail.text = "已派发"
		} else {
			detail.text = "已开始"
		}
		return &detail
	}
	detail.text = executionOutcomeText(run)
	if detail.text == "" {
		return nil
	}
	return &detail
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
// The returned detail feeds the actor's grouped rolling window (issue #288).
func executionRunUpdate(event string, run daemonclient.RunLifecycle) (string, time.Time, *store.ExecutionWorker, *executionDetail) {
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
		executionWorker(run.Role, run.RunID, run.ActorID, turn, run.Label, title, status, result, at),
		executionRunDetail(event, run)
}

var (
	gitActivity            = regexp.MustCompile(`(?:^|[\s;&|'"])git +(?:--no-pager +)?(status|diff|log|show)(?:[\s;&|'"]|$)`)
	workerActivity         = regexp.MustCompile(`(?:^|[\s;&|'"/])cv-worker +(spawn|send|abort|close|list|status|logs)(?:[\s;&|'"]|$)`)
	fileSearch             = regexp.MustCompile(`(?:^|[\s;&|'"])(rg|grep|find|ls)(?:[\s;&|'"]|$)`)
	packageAction          = regexp.MustCompile(`(?:^|[\s;&|'"])(?:npm|pnpm|yarn)\s+(?:--(?:prefix|dir)\s+\S+\s+)?(?:run\s+)?(ci|install|build|test|typecheck|lint|view|info)(?:[\s:;&|'"]|$)`)
	searchFlagQuotes       = strings.NewReplacer("\\\n", "", `"`, "", "'", "", `\`, "")
	quotedSearchCredential = regexp.MustCompile(`(?i)\b(?:authorization|cookie|[a-z0-9_-]*(?:token|secret|password|api[_-]?key)|passwd|pwd|pass|pw|auth)\s*[:=]\s*(?:"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*')`)
)

func executionSearchCommands(action string) (string, bool) {
	source := strings.TrimPrefix(action, "bash ")
	commands, err := searchCommands(source, true)
	if err != nil {
		return "", false
	}
	for i, command := range commands {
		if strings.ContainsFunc(command, func(r rune) bool { return unicode.IsControl(r) && !unicode.IsSpace(r) }) {
			return "", false
		}
		command = redactExecutionKeyAssignments(command)
		line := strings.Map(func(r rune) rune {
			if unicode.IsSpace(r) {
				return ' '
			}
			return r
		}, command)
		// Consume quoted assignments before the Bearer pass can hide a key
		// and leave its quoted value behind. Mask opaque Bearer values before
		// intake's narrower patterns, which also cover configured tokens.
		line = quotedSearchCredential.ReplaceAllString(line, "[REDACTED]")
		commands[i] = intake.SanitizeSecretsKeepLinks(redactCredentialFragments(line))
	}
	return truncateRunes(strings.Join(commands, "；"), 512), true
}

func searchCommands(source string, unwrapShell bool) ([]string, error) {
	var commands []string
	var nestedErr error
	err := syntax.NewParser().Stmts(strings.NewReader(source), func(stmt *syntax.Stmt) bool {
		syntax.Walk(stmt, func(node syntax.Node) bool {
			if nestedErr != nil {
				return false
			}
			switch node.(type) {
			case *syntax.CmdSubst, *syntax.ProcSubst, *syntax.Redirect, *syntax.FuncDecl:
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
							var nested []string
							nested, nestedErr = searchCommands(script.Value, false)
							commands = append(commands, nested...)
						}
					}
				}
			}
			return false
		})
		return nestedErr == nil
	})
	if err == nil {
		err = nestedErr
	}
	return commands, err
}

func searchCommandText(source string, words []*syntax.Word) string {
	args := make([]string, 0, len(words))
	binary := filepath.Base(words[0].Lit())
	for _, word := range words {
		arg := source[word.Pos().Offset():word.End().Offset()]
		flag := searchFlagQuotes.Replace(arg)
		if binary == "find" && slices.Contains([]string{"-exec", "-execdir", "-ok", "-okdir"}, flag) ||
			binary == "rg" && (flag == "--pre" || strings.HasPrefix(flag, "--pre=")) {
			args = append(args, "…")
			break
		}
		dynamicOption := false
		syntax.Walk(word, func(node syntax.Node) bool {
			switch part := node.(type) {
			case *syntax.SglQuoted:
				dynamicOption = dynamicOption || part.Dollar && (binary == "find" || binary == "rg")
			case *syntax.ParamExp, *syntax.ArithmExp:
				dynamicOption = dynamicOption || binary == "find"
			case *syntax.CmdSubst, *syntax.ProcSubst:
				dynamicOption = dynamicOption || binary == "find"
				arg = "…"
				return false
			}
			return true
		})
		if dynamicOption {
			// This argument can introduce an execution option.
			args = append(args, "…")
			break
		}
		args = append(args, arg)
	}
	return strings.Join(args, " ")
}

// executionThinkingPending is the detail text of an empty thinking event
// (issue #288): consecutive empty thinking of one actor dedups into this
// single marker instead of occupying a fresh detail slot each time. The
// pre-#288 wording stays a recognized marker so legacy persisted worker
// rows keep deduping.
const executionThinkingPending = "正在思考"

func executionEmptyThinking(activity string) bool {
	return activity == executionThinkingPending || activity == "正在分析"
}

func executionActivity(progress daemonclient.Progress) string {
	switch progress.Type {
	case transportNoticeType:
		_, text := transportNotice(progress.Action)
		return text
	case "thinking":
		// Only the explicitly public commentary / provider reasoning summary
		// flows here; it is redacted and bounded before clipping.
		if summary := SanitizeSummary(RedactExecutionPaths(progress.AnalysisSummary), 160); summary != "" {
			return executionThinkingPending + " · " + summary
		}
		return executionThinkingPending
	case "file_edit", "file_read":
		verb := "读取"
		if progress.Type == "file_edit" {
			verb = "修改"
		}
		path, ok := strings.CutPrefix(progress.Action, progress.Type+" ")
		if ok && filepath.IsLocal(path) && regexpTargetlike.MatchString(path) {
			return verb + " " + oneLine(RedactCredentials(path), 100)
		}
	case "bash":
		// A newer daemon suppresses an unsafe detail to the bare class and
		// attaches the closed-vocabulary command kind instead; the exact kind
		// maps to the same generic verbs the legacy projections render. Bare
		// bash without a kind, legacy details and safely projected details
		// keep their existing rendering below.
		if progress.Action == "bash" {
			switch progress.CommandKind {
			case "test":
				return "运行测试"
			case "build":
				return "运行构建"
			case "install":
				return "安装依赖"
			case "git":
				return "检查代码改动"
			}
		}
		// Worker-send instructions stay private: only the fixed generic
		// label surfaces, never the instruction payload.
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
		// Issue #288: only recognized, conservatively shaped calls (go
		// test/build/install, package build/test/install, lint tools and git checks)
		// project their concrete redacted detail through the shell AST.
		// Arbitrary commands, compound unrelated segments, "--"/"-" tails,
		// assignments, redirection, heredocs and substitutions never project
		// — they keep the generic verb, or no line at all.
		// A legacy action at the old 1024-rune cap may be a cut prefix.
		atLimit := utf8.RuneCountInString(progress.Action) >= 1024
		if !atLimit && !strings.ContainsAny(progress.Action, "\r\n") {
			if projected := executionSafeCommand(strings.TrimPrefix(progress.Action, "bash ")); projected != "" {
				if verb := executionCommandVerb(strings.Fields(projected)); verb != "" {
					return verb + " · " + projected
				}
				return ""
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
			if atLimit {
				return "查找项目文件（" + match[1] + "）"
			}
			if search, complete := executionSearchCommands(progress.Action); search != "" {
				return "查找项目文件 · " + search
			} else if !complete {
				return "查找项目文件（" + match[1] + "）"
			}
		}
	case "error", "tool_error", "stderr":
		// Brief tool and transport diagnostics may surface, redacted and
		// bounded like every public summary.
		return SanitizeSummary(RedactExecutionPaths(progress.Action), 160)
	}
	return ""
}

// recognizedProjectableCommand reports whether the call's binary and
// subcommand belong to the safe projection set: go test/build/install, lint and
// test tools, package build/test/install and git status/diff/log/show.
func recognizedProjectableCommand(words []string) bool {
	switch filepath.Base(strings.ToLower(words[0])) {
	case "go":
		return len(words) > 1 && slices.Contains([]string{"test", "build", "install"}, words[1])
	case "tsc", "eslint", "vitest", "pytest":
		return true
	case "npm", "pnpm", "yarn", "bun":
		rest := words[1:]
		for i := 0; i < len(rest); i++ {
			word := rest[i]
			if strings.HasPrefix(word, "-") {
				// A value-carrying flag consumes the next word as its value;
				// every word is charset-validated above either way.
				if !strings.Contains(word, "=") && i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-") {
					i++
				}
				continue
			}
			switch {
			case slices.Contains([]string{"install", "ci", "build", "test", "lint", "typecheck", "view", "info"}, word):
				return true
			case word == "run" && i+1 < len(rest) && !strings.HasPrefix(rest[i+1], "-"):
				return true
			default:
				return false // any other target stays hidden
			}
		}
		return false
	case "git":
		rest := words[1:]
		if len(rest) > 0 && rest[0] == "--no-pager" {
			rest = rest[1:]
		}
		return len(rest) > 0 && slices.Contains([]string{"status", "diff", "log", "show"}, rest[0])
	}
	return false
}

// executionCommandVerb maps a projected call to its human-readable verb;
// empty when the projected binary carries no safe verb (never shown).
func executionCommandVerb(words []string) string {
	switch filepath.Base(strings.ToLower(words[0])) {
	case "go":
		if len(words) > 1 {
			switch words[1] {
			case "test":
				return "运行测试"
			case "build":
				return "运行构建"
			case "install":
				return "安装依赖"
			}
		}
	case "tsc":
		return "运行类型检查"
	case "vitest", "pytest":
		return "运行测试"
	case "eslint":
		return "运行 lint"
	case "npm", "pnpm", "yarn", "bun":
		for _, word := range words[1:] {
			if strings.HasPrefix(word, "-") {
				continue
			}
			switch word {
			case "install", "ci":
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
			case "run":
				continue // the script name decides; scan on
			}
		}
	case "git":
		return "检查代码改动"
	}
	return ""
}

// safeCommandWord accepts only conservative tokens: plain flags with
// optional safe values, and relative targets. Shell metacharacters,
// substitutions, globs, assignment words and path traversal are refused
// outright; embedded dots (./..., main...HEAD) stay fine.
func safeCommandWord(text string) bool {
	if text == "--" || text == "-" || text == ".." || strings.HasPrefix(text, "../") ||
		strings.HasSuffix(text, "/..") || strings.Contains(text, "/../") ||
		strings.ContainsAny(text, "$`*?[]{}\"'<>&|;#") {
		return false
	}
	if regexpFlaglike.MatchString(text) {
		flag, value, assigned := strings.Cut(text, "=")
		if assigned {
			switch flag {
			case "-count", "-parallel":
				_, err := strconv.ParseUint(value, 10, 31)
				return err == nil
			case "--dir", "--prefix", "-run":
				return !strings.HasPrefix(value, "-") && safeCommandWord(value)
			case "--porcelain":
				return value == "v1" || value == "v2"
			default:
				return false
			}
		}
		return slices.Contains([]string{
			"-run", "-count", "-race", "-v", "-short", "-cover", "-failfast", "-parallel",
			"--noEmit", "--dir", "--prefix", "--frozen-lockfile", "--offline", "--no-pager",
			"--short", "--stat", "--name-only", "--name-status", "--cached", "--oneline",
			"--porcelain", "--staged", "--quiet",
		}, flag)
	}
	return filepath.IsLocal(text) && regexpTargetlike.MatchString(text)
}

var (
	regexpFlaglike   = regexp.MustCompile(`^--?[A-Za-z0-9][A-Za-z0-9._-]*(=[A-Za-z0-9@/._~-]+)?$`)
	regexpTargetlike = regexp.MustCompile(`^[A-Za-z0-9@/._+~-]+$`)
)

// executionSafeCommand projects one recognized, conservatively shaped call
// out of a bash action: a single plain command — no compound or unrelated
// segments, assignments, redirection, heredocs, background work or
// substitutions — whose words are all conservative flags or relative
// targets and whose binary belongs to the safe set. Anything else,
// unparsable scripts included, stays hidden (""). Redaction runs before
// clipping so no credential fragment survives at the cut.
func executionSafeCommand(source string) string {
	return projectExecutionCommand(source, true)
}

func projectExecutionCommand(source string, unwrap bool) string {
	if strings.TrimSpace(source) == "" {
		return ""
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return ""
	}
	stmts := file.Stmts
	if len(stmts) != 1 {
		return ""
	}
	stmt := stmts[0]
	if len(stmt.Redirs) != 0 || stmt.Background || stmt.Negated ||
		stmt.Cmd == nil {
		return ""
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || len(call.Args) > 12 || len(call.Assigns) != 0 {
		return ""
	}
	switch filepath.Base(call.Args[0].Lit()) {
	case "bash", "sh", "zsh":
		if unwrap && len(call.Args) == 3 && slices.Contains([]string{"-c", "-lc", "-cl"}, call.Args[1].Lit()) &&
			len(call.Args[2].Parts) == 1 {
			if script, ok := call.Args[2].Parts[0].(*syntax.SglQuoted); ok && !script.Dollar {
				return projectExecutionCommand(script.Value, false)
			}
		}
		return ""
	}
	words := make([]string, 0, len(call.Args))
	for _, word := range call.Args {
		text := source[word.Pos().Offset():word.End().Offset()]
		if !safeCommandWord(text) {
			return ""
		}
		words = append(words, text)
	}
	if !recognizedProjectableCommand(words) {
		return ""
	}
	return SanitizeSummary(strings.Join(words, " "), 200)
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
	return &store.ExecutionWorker{RunID: id, ActorID: actor, Turn: turn, Label: SanitizeSummary(label, 60), Title: title,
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
		executionEmptyThinking(update.Activity) && executionEmptyThinking(previous.Activity) &&
		executionGroupEndsInThinking(card.Groups, previous.ActorID, previous.RunID)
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
	executionReplyLimit  = 120
)

type executionReply struct {
	eventID  string
	metadata daemonclient.HumanReply
}

var errStaleExecutionReply = errors.New("execution reply predates the persisted card")

// executionSnapshot carries the Bridge's revision evidence alongside the
// existing outbox payload. Delivery and its PATCH journal preserve these
// fields without needing them to render or send the card.
type executionSnapshot struct {
	store.OutboundPayload
	TaskRevision    int64  `json:"execution_task_revision,omitempty"`
	ReplyRevision   int64  `json:"execution_reply_revision,omitempty"`
	BranchHighlight string `json:"execution_branch_highlight,omitempty"`
}

func executionReplyLine(reply daemonclient.HumanReply) (line, fallbackReason string) {
	var source string
	switch reply.Source {
	case "web_console":
		source = "Web Console"
	case "github_comment":
		source = "GitHub"
	case "feishu":
		source = "飞书"
	case "":
		return executionResumedText, "missing_source"
	default:
		return executionResumedText, "unknown_source"
	}
	redacted := intake.SanitizeSecrets(stripExecutionControls(RedactCredentials(reply.Summary)))
	summary := RedactCredentials(strings.Join(strings.Fields(redacted), " "))
	if summary == "" {
		return executionResumedText, "blank_summary"
	}
	if utf8.RuneCountInString(summary) > executionReplyLimit {
		summary = truncateRunes(summary, executionReplyLimit-1)
	}
	return "收到回复（" + source + "）：" + summary, ""
}

func legacyReplyResume(from, to string) bool {
	return from == stateNeedsInput || (from == stateReadyMerge && to == stateRunning)
}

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

// matchExecutionGroup finds the group an actor's detail event belongs to:
// the stable role group for Lead and Reviewer, the persistent worker actor
// wherever its group sits, and the legacy exact run id otherwise — never
// carrying identities across distinct legacy runs. It reports -1 when no
// group matches.
func matchExecutionGroup(groups []store.ExecutionGroup, role, actorID string, runID int64) int {
	if role != "worker" {
		return slices.IndexFunc(groups, func(group store.ExecutionGroup) bool {
			return group.Role == role
		})
	}
	if actorID != "" {
		if index := slices.IndexFunc(groups, func(group store.ExecutionGroup) bool {
			return group.Role == "worker" && group.ActorID == actorID
		}); index != -1 {
			return index
		}
	}
	return slices.IndexFunc(groups, func(group store.ExecutionGroup) bool {
		return group.Role == "worker" && group.RunID == runID && (actorID == "" || group.ActorID == "")
	})
}

// executionGroupLastAt reports the group's freshest evidence for eviction:
// its latest event time, or the zero time when it has none.
func executionGroupLastAt(group store.ExecutionGroup) time.Time {
	if n := len(group.Events); n > 0 && !group.Events[n-1].At.IsZero() {
		return group.Events[n-1].At
	}
	return time.Time{}
}

// trimExecutionGroups caps the card's completed and untracked worker
// groups at ExecutionGroupLimit (issue #288), evicting the group whose
// latest event is oldest (earliest position breaks ties). Lead and
// Reviewer role groups and still-running worker groups — their Workers
// identity — survive regardless of age, so active work always keeps its
// grouped window however many finished workers accumulated.
func trimExecutionGroups(card *store.IntakeCard) {
	for {
		oldest, completed := -1, 0
		for i := range card.Groups {
			if card.Groups[i].Role != "worker" || card.Groups[i].IsRunning(card.Workers) {
				continue
			}
			completed++
			if oldest == -1 || executionGroupLastAt(card.Groups[i]).Before(executionGroupLastAt(card.Groups[oldest])) {
				oldest = i
			}
		}
		if oldest == -1 || completed <= store.ExecutionGroupLimit {
			return
		}
		card.Groups = slices.Delete(card.Groups, oldest, oldest+1)
	}
}

// appendExecutionDetail folds one actor's detail event into the card's
// single rolling chronology (issue #440): the self-contained
// "title · action" line lands in the ExecutionSteps window, whose folding
// keeps only the globally latest events — never a per-actor side window
// that would lose interleaved history before the render-time latest-16
// boundary. The step carries the actor/run identity so only the same
// executor's adjacent repeats fold, and legacy persisted groups (read by
// the recovery paths and the render-time merge) are no longer written. It
// reports whether a chronology step was appended.
func appendExecutionDetail(card *store.IntakeCard, detail executionDetail, at time.Time, title string) bool {
	if detail.text == "" {
		return false
	}
	text := detail.text
	if title != "" {
		text = title + " · " + detail.text
	}
	appendExecutionStep(card, store.ExecutionStep{Text: text, At: at,
		Notice: store.ExecutionNotice{ActorID: detail.actorID, Role: detail.role, RunID: detail.runID}})
	return true
}

// executionPhaseStep renders the public phase transition line for the
// unified timeline (issue #440). Only named transitions between known
// phases carry one: an empty legacy phase cannot claim a named transition,
// replies and resumes announce their own step, and queued pauses plus the
// closed states announce themselves through the card header and result
// text.
func executionPhaseStep(from, to string) string {
	if from == "" || from == to {
		return ""
	}
	switch to {
	case stateRunning:
		return "开始开发"
	case stateReviewing:
		return "进入代码审查"
	case stateMerging:
		return "开始合并 PR"
	}
	return ""
}

// executionGroupEndsInThinking reports whether the worker's grouped window
// currently ends in the empty-thinking marker. Groups without any window
// (legacy cards) keep the row-level dedup, so a window whose last event is
// a detail or transport notice lets the next empty thinking through even
// though notices never touch the worker row.
func executionGroupEndsInThinking(groups []store.ExecutionGroup, actorID string, runID int64) bool {
	index := matchExecutionGroup(groups, "worker", actorID, runID)
	if index == -1 {
		return true
	}
	events := groups[index].Events
	return len(events) > 0 && events[len(events)-1].Text == executionThinkingPending
}

// runningExecutionGroups keeps the grouped detail windows of still-running
// workers across a resume via ExecutionGroup.IsRunning. Role groups and
// finished actors rebuild from the fresh round's events.
func runningExecutionGroups(groups []store.ExecutionGroup, workers []store.ExecutionWorker) []store.ExecutionGroup {
	kept := make([]store.ExecutionGroup, 0, len(groups))
	for _, group := range groups {
		if group.IsRunning(workers) {
			kept = append(kept, group)
		}
	}
	return kept
}

// executionMergedTitleMax bounds the single-line issue title carried on a
// merged compact snapshot (same budget as the standalone start message).
const executionMergedTitleMax = 120

const mergedStatsTimeout = 500 * time.Millisecond

type mergedStats struct {
	task   daemonclient.Task
	client *daemonclient.Client
}

// resolveMergedStats falls back to the notification's wall time if the
// run history is unavailable.
func (s *Service) resolveMergedStats(ctx context.Context, source mergedStats, card *store.IntakeCard) (string, string) {
	lookupCtx, cancel := context.WithTimeout(ctx, mergedStatsTimeout)
	detail, err := source.client.Task(lookupCtx, source.task.ID)
	cancel()
	if err == nil {
		switch {
		case len(detail.Runs) == 0:
			err = errors.New("empty run history")
		case !sameTask(&detail.Task, &source.task):
			err = errors.New("merged task detail identity mismatch")
		}
	}
	if err != nil {
		s.logger().Warn("merged stats unavailable; using notification timestamps",
			"cause", s.recoveryDiagnostic(source.client.ErrorSummary(err), recoveryCauseBudget),
			"issue_key", s.recoveryDiagnostic(source.task.IssueKey, 120))
		return s.summarizeMergedStats(source.task, nil)
	}
	// Prefer the notification's timestamp pair, which marks the merge.
	task := source.task
	if mergedWallMS(task) == 0 {
		task.CreatedAt, task.UpdatedAt = detail.CreatedAt, detail.UpdatedAt
	}
	applyTerminalExecutionUsage(card, detail.Runs)
	return s.summarizeMergedStats(task, detail.Runs)
}

// recordExecutionLine persists one execution-progress snapshot and enqueues
// its card write; the latest outbox snapshot is the card's durable timeline
// and worker activities keep filling it while the Lead awaits an answer. A
// non-nil detail feeds the actor's grouped rolling window (issue #288).
func (s *Service) recordExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, at time.Time, worker *store.ExecutionWorker, detail *executionDetail) error {
	_, err := s.enqueueExecutionLine(ctx, ref, eventID, line, final, at, worker, detail, store.ExecutionNotice{}, nil, nil, executionUsageDelta{}, nil, nil)
	return err
}

var errNoBoundExecutionCard = errors.New("no local execution card for progress")

func executionUsageMatchesRun(card *store.IntakeCard, usage executionUsageDelta) bool {
	for _, run := range card.ActiveRuns {
		if run.RunID == usage.runID && conflictingRunIdentity(store.RunUsage{Role: run.Role, ActorID: run.ActorID}, usage.RunUsage) {
			return false
		}
	}
	for _, worker := range card.Workers {
		if worker.RunID == usage.runID && conflictingRunIdentity(store.RunUsage{Role: "worker", ActorID: worker.ActorID}, usage.RunUsage) {
			return false
		}
	}
	return true
}

func boundExecutionCardScope(ref taskRef, row store.Outbox, snapshot executionSnapshot) bool {
	card := snapshot.IntakeCard
	// Root completion and intake promotion only fill missing binding
	// locators. Check the raw root as well as the effective delivery root
	// because an explicit reply target takes precedence over the raw root.
	return !row.Root && ref.taskID != "" && snapshot.ExecutionTaskID == ref.taskID &&
		card != nil && card.CardOnly && strings.EqualFold(row.IssueKey, ref.issueKey) &&
		row.Bot == ref.bot && row.ChatID == ref.chatID &&
		(row.ThreadID == "" || row.ThreadID == ref.threadID) &&
		store.CardPatchRootEligible(row, ref.rootMessage, true, ref.issueKey) &&
		store.EffectiveCardPatchRoot(snapshot.OutboundPayload, row.RootMessageID, ref.rootMessage) == ref.rootMessage
}

// A notification may extend an undispatched draft or a card with a receipt.
// Pending attempts, journaled PATCHes and parked rows need reconciliation.
func reusableExecutionCardRow(row store.Outbox, snapshot executionSnapshot) bool {
	switch row.Status {
	case store.OutboxPending:
		return row.FirstAttemptAt.IsZero() && row.MessageID == "" && snapshot.ExecutionCardPatchMessageID == ""
	case store.OutboxSent:
		return strings.TrimSpace(row.MessageID) != "" && (snapshot.ExecutionCardPatchMessageID == "" || snapshot.ExecutionCardPatchMessageID == row.MessageID)
	}
	return false
}

// canRefreshBoundExecutionCard admits a refresh only in the binding's
// existing scope and phase. A closed card (finished or waiting) is a frozen
// record (issue #417): background worker activity and usage refreshes never
// patch it again — usage evidence checkpoints locally instead.
func canRefreshBoundExecutionCard(ref taskRef, latest store.Outbox, previous executionSnapshot) bool {
	card := previous.IntakeCard
	if ref.state != "" || ref.rootMessage == "" || !boundExecutionCardScope(ref, latest, previous) ||
		card.Phase != ref.lastNotifiedState || !reusableExecutionCardRow(latest, previous) {
		return false
	}
	firstAnchor := executionCardKey(ref.issueKey)
	if card.Anchor != firstAnchor {
		resumeID, ok := strings.CutPrefix(card.Anchor, firstAnchor+"/resume/")
		if !ok || !validEventID(resumeID) {
			return false
		}
	}
	if latest.Key != card.Anchor && !strings.HasPrefix(latest.Key, card.Anchor+"/update/") {
		return false
	}
	return executionActive(card.Phase) && !card.Finished && !card.WaitingForInput
}

func (s *Service) proveBoundExecutionCard(ctx context.Context, ref taskRef, latest store.Outbox, previous executionSnapshot) (bool, error) {
	if !canRefreshBoundExecutionCard(ref, latest, previous) {
		return false, nil
	}
	anchorKey := previous.IntakeCard.Anchor
	if latest.Key == anchorKey {
		below, err := s.topicVisibleBelow(ctx, ref, latest)
		if err != nil {
			return false, err
		}
		return !below, nil
	}
	anchor, err := s.Store.OutboxItem(ctx, anchorKey)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var original executionSnapshot
	if err := json.Unmarshal(anchor.Payload, &original); err != nil {
		return false, err
	}
	below, err := s.topicVisibleBelow(ctx, ref, anchor)
	if err != nil {
		return false, err
	}
	if below {
		return false, nil
	}
	return boundExecutionCardScope(ref, anchor, original) && reusableExecutionCardRow(anchor, original) &&
		original.IntakeCard.Anchor == anchorKey &&
		(latest.Status != store.OutboxSent || latest.MessageID == anchor.MessageID), nil
}

// topicVisibleBelow consults the durable topic timeline for visible
// non-progress messages delivered below the delivered card anchor
// (issue #417). A delivered anchor's enqueue instant is the safe baseline
// for positions the table cannot know (pre-feature anchors, completions
// recorded after an admission): new post-upgrade conversation therefore
// stops patching a legacy card too. Messages the Bridge never observed —
// offline-window arrivals, unconfigured chats — stay unobservable and keep
// in-place patching allowed.
func (s *Service) topicVisibleBelow(ctx context.Context, ref taskRef, anchor store.Outbox) (bool, error) {
	if ref.bot == "" || ref.chatID == "" || ref.rootMessage == "" {
		return false, nil
	}
	return s.Store.TopicVisibleMessageBelowCard(ctx, ref.bot, ref.chatID, ref.rootMessage, ref.threadID, anchor.MessageID, anchor)
}

// executionCardBelowVisible resolves the anchor card row and checks the
// topic timeline for newer visible conversation below it.
func (s *Service) executionCardBelowVisible(ctx context.Context, ref taskRef, anchorKey string) (bool, error) {
	if anchorKey == "" {
		return false, nil
	}
	anchor, err := s.Store.OutboxItem(ctx, anchorKey)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.topicVisibleBelow(ctx, ref, anchor)
}

// enqueueExecutionLine persists one execution snapshot. A non-zero notice
// identity marks a transport notice, so consecutive identical notices share
// one durable timeline group. Ordinary detail events flow into their
// actor's grouped rolling window instead of the shared timeline.
func (s *Service) enqueueExecutionLine(ctx context.Context, ref taskRef, eventID, line, final string, at time.Time, worker *store.ExecutionWorker, detail *executionDetail, notice store.ExecutionNotice, stats *mergedStats, reply *executionReply, usage executionUsageDelta, run *store.ExecutionRun, pending *executionWindow) (bool, error) {
	if ref.issueKey == "" || ref.mode == config.NotifyQuiet || eventID == "" {
		return false, nil
	}
	waiting := ref.state == stateNeedsInput
	active := executionActive(ref.state)
	transport := notice != store.ExecutionNotice{} // non-zero identity marks a transport notice
	resumeCheck := reply == nil && active && line == "" && final == "" && worker == nil && usage.runID == 0
	visual := line != "" && (active || (waiting && worker != nil))
	if reply == nil && final == "" && !resumeCheck && !visual && !usage.valid() {
		return false, nil
	}
	firstAnchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestExecutionCardProgress(ctx, firstAnchor)
	first := isNotFound(err)
	if err != nil && !first {
		return false, err
	}
	var previous executionSnapshot
	if !first {
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return false, err
		}
	}
	if pending != nil && pending.dirty && pending.baseID == latest.ID &&
		pending.ref.taskID == ref.taskID && pending.ref.issueKey == ref.issueKey &&
		pending.ref.bot == ref.bot && pending.ref.chatID == ref.chatID &&
		pending.ref.threadID == ref.threadID && pending.ref.rootMessage == ref.rootMessage {
		previous = pending.snapshot
		cloned := cloneExecutionCard(previous.IntakeCard)
		previous.IntakeCard = &cloned
	}
	var cardProven bool
	if ref.localProgress {
		// A missing card still needs live discovery. With an existing card,
		// an unproven scope can only checkpoint the counters.
		if first {
			return false, errNoBoundExecutionCard
		}
		var err error
		if ref.rootMessage == "" {
			cardProven, err = s.proveDraftExecutionCard(ctx, ref, latest, previous)
		} else {
			cardProven, err = s.proveBoundExecutionCard(ctx, ref, latest, previous)
		}
		if err != nil {
			return false, err
		}
		if cardProven {
			ref.state, ref.branchHighlight = previous.IntakeCard.Phase, previous.BranchHighlight
			active, waiting = executionActive(ref.state), ref.state == stateNeedsInput
			visual = line != "" && (active || (waiting && worker != nil))
		}
	}
	var fallbackReason string
	if first {
		if final != "" || (resumeCheck && ref.lastAttentionID == 0) {
			return false, nil
		}
		if resumeCheck {
			// A task can first enter Feishu while waiting for human action,
			// before it has produced any progress card or run events.
			line = executionResumedText
			if legacyReplyResume(ref.lastNotifiedState, ref.state) {
				fallbackReason = "missing_metadata"
			}
		}
	}
	card := store.IntakeCard{Anchor: firstAnchor, Finished: final != "" || waiting, WaitingForInput: waiting, CardOnly: true, Phase: ref.state}
	if reply != nil {
		// Issue #417: a card opened by an accepted reply keeps being updated
		// in place by the running/reviewing transitions that follow it.
		card.ReplyCard = true
	}
	snapshot := executionSnapshot{TaskRevision: ref.revision, BranchHighlight: ref.branchHighlight}
	snapshot.ExecutionTaskID = ref.taskID
	if ref.state == stateMerged {
		card.MergedTitle = oneLine(ref.title, executionMergedTitleMax)
		card.PRURL = strings.TrimSpace(ref.prURL)
		card.PartialDelivery = ref.partialDelivery
	}

	old := previous.IntakeCard
	if old == nil {
		old = previous.ArchivedExecutionCard
	}
	sameTask := previous.ExecutionTaskID == ref.taskID
	otherTask := !sameTask && previous.ExecutionTaskID != "" && ref.taskID != ""
	// waitParked marks a card that currently carries the external-wait
	// overlay of issue #455: the parked card is open by construction, and
	// the admission that ends the park updates it in place instead of
	// opening a new card, appending exactly one auto-resume line.
	waitParked := !otherTask && old != nil && old.WaitSummary != ""
	if otherTask && (final != "" || (resumeCheck && ref.lastAttentionID == 0)) {
		return false, nil
	}
	if sameTask {
		if reply != nil {
			if ref.revision < previous.TaskRevision {
				return false, errStaleExecutionReply
			}
			if ref.revision <= previous.ReplyRevision {
				return false, nil
			}
		}
		snapshot.TaskRevision = max(snapshot.TaskRevision, previous.TaskRevision)
		snapshot.ReplyRevision = previous.ReplyRevision
	}
	if old != nil && !otherTask {
		card.LastExecutionEvent = old.LastExecutionEvent
	}
	if old != nil && sameTask {
		card.RunUsage = maps.Clone(old.RunUsage)
		card.LastUsageEvent = old.LastUsageEvent
	}

	checkpointKey := executionUsageKey(ref)
	var usageSnapshotID int
	if sameTask {
		usageSnapshotID = latest.ID
	}
	if err := s.restoreExecutionUsage(ctx, checkpointKey, ref.taskID, usageSnapshotID, &card); err != nil {
		return false, err
	}
	eventNumber, _ := strconv.ParseInt(eventID, 10, 64)
	if eventNumber > 0 && eventNumber <= card.LastExecutionEvent {
		return false, nil
	}

	knownRun := card.RunUsage[usage.runID]
	identityMatches := !conflictingRunIdentity(knownRun, usage.RunUsage) &&
		(old == nil || otherTask || executionUsageMatchesRun(old, usage))
	// Bare transport notices use their own scoped grouping identity. They
	// carry no usage evidence and cannot establish a run in the ledger.
	bareNotice := transport && !hasUsageEvidence(usage.RunUsage)
	visual = visual && (identityMatches || bareNotice)
	var priorWorkers []store.ExecutionWorker
	if old != nil && !otherTask {
		priorWorkers = old.Workers
		if sameTask && usage.ActorID == "" && usage.Role == "worker" && usage.runID > 0 {
			usage.ActorID = executionWorkerActors(old)[usage.runID]
		}
	}
	if visual && worker != nil {
		// Legacy frames can recover an actor from this exact run. Older
		// turns can still improve the ledger after their visible row is gone.
		if worker.ActorID == "" && knownRun.Role == "worker" && knownRun.ActorID != "" {
			worker.ActorID = knownRun.ActorID
			if detail != nil {
				detail.actorID = knownRun.ActorID
			}
		}
		match := matchExecutionWorker(priorWorkers, *worker)
		staleActivity := !transport && match.index != -1 && match.sameRun.RunID == worker.RunID &&
			!worker.UpdatedAt.IsZero() && worker.UpdatedAt.Before(match.sameRun.UpdatedAt) &&
			(!usage.Finished || workerTurnTerminal(match.sameRun.Status))
		enrichesTerminal := match.index != -1 && (match.duplicate != -1 ||
			(worker.ActorID != "" && priorWorkers[match.index].ActorID == ""))
		visual = !staleActivity && !match.superseded &&
			!(match.hasTerminalOutcome(worker.RunID) && (transport || (!usage.Finished && !enrichesTerminal)))
		if visual && match.index == -1 {
			visual = !(knownRun.Role == "worker" && knownRun.Finished) && !hasNewerExecutionWorkerRun(card, *worker)
		}
	}
	usageChanged := false
	if identityMatches && !bareNotice && (eventNumber == 0 || eventNumber > card.LastUsageEvent) {
		usageChanged = upsertExecutionUsage(&card, usage)
		usageChanged = usageChanged || knownRun.Finished != card.RunUsage[usage.runID].Finished
		if usageChanged {
			card.LastUsageEvent = max(card.LastUsageEvent, eventNumber)
		}
	}
	saveUsageOnly := func() (bool, error) {
		if !usageChanged {
			return false, nil
		}
		return false, s.checkpointExecutionUsage(ctx, checkpointKey, ref, eventID, card)
	}
	refreshUsageOnly := func() (bool, error) {
		if !usageChanged {
			return false, nil
		}
		if usage.Finished && !hasUsageEvidence(card.RunUsage[usage.runID]) {
			return saveUsageOnly()
		}
		canPatch := previous.IntakeCard != nil && !otherTask &&
			(active && !old.Finished && old.Phase != stateQueued && (old.Phase == ref.state || old.Phase == ""))
		if !canPatch && !ref.localProgress {
			proven, err := s.proveBoundExecutionCard(ctx, ref, latest, previous)
			if err != nil {
				return false, err
			}
			canPatch = proven
		}
		if !canPatch {
			return saveUsageOnly()
		}
		// Issue #417: a newer visible topic message below the card keeps the
		// usage refresh off the old message; counters checkpoint locally and
		// the next eligible progress opens a new card.
		below, err := s.executionCardBelowVisible(ctx, ref, old.Anchor)
		if err != nil {
			return false, err
		}
		if below {
			return saveUsageOnly()
		}
		old.RunUsage, old.LastUsageEvent = card.RunUsage, card.LastUsageEvent
		old.Heartbeat = !old.Finished && (active || executionActive(old.Phase))
		previous.ExecutionTaskID, previous.ExecutionCardPatchMessageID = ref.taskID, ""
		_, err = s.enqueueExecutionSnapshot(ctx, ref, old.Anchor+"/update/"+eventID, previous)
		return false, err
	}
	if reply == nil && final == "" && !resumeCheck && !visual {
		return refreshUsageOnly()
	}
	if visual {
		card.LastExecutionEvent = max(card.LastExecutionEvent, eventNumber)
	}

	key := firstAnchor
	if !first {
		if old != nil {
			// The target label travels as a visible progress line in the
			// existing card format. Strip it before updating rolling history.
			if n := len(old.ExecutionSteps); previous.BranchHighlight != "" && n > 0 &&
				old.ExecutionSteps[n-1].Text == previous.BranchHighlight {
				old.ExecutionSteps = old.ExecutionSteps[:n-1]
			}
			card.Anchor = old.Anchor
			key = card.Anchor + "/update/" + eventID
			if !otherTask {
				card.RetiredRunID = old.RetiredRunID
			}
			if !otherTask && final != "" && old.Finished && final == previous.Text && previous.BranchHighlight == ref.branchHighlight {
				return false, nil
			}
			// Issue #417: a card closed in needs_input, ready_to_merge,
			// reconcile, merged or cancelled is a frozen record. The update
			// that first closes an open card still patches it (old.Finished
			// is still false here); every later non-resume event — late
			// worker/usage frames, lifecycle changes and replays — either
			// opens a new card or leaves the record untouched. An attributed
			// card is required so legacy snapshots without a task id stay
			// resumable exactly as before.
			// The freeze reads the persisted terminal/wait state, so
			// historical anchors recorded before task attribution existed
			// (legacy JSON without ExecutionTaskID) freeze exactly the same
			// way; active transitions above still resume onto a new card.
			closedAnchor := !otherTask && old.Finished
			// A queued resume carrying an accepted human reply always opens a
			// new card instead of patching the closed one — attributed cards
			// and legacy snapshots without a task id alike — and running and
			// reviewing transitions then keep updating that card.
			replyOpens := reply != nil && !otherTask && old.Finished &&
				old.Phase != stateMerged && old.Phase != stateCancelled
			switch {
			case otherTask:
				card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
				key = card.Anchor
				if resumeCheck {
					appendExecutionStep(&card, store.ExecutionStep{Text: executionResumedText, At: at})
				}
			case replyOpens:
				card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
				key = card.Anchor
				card.ReplyCard = true
				for _, previousWorker := range old.Workers {
					if previousWorker.Status == "running" {
						card.Workers = append(card.Workers, previousWorker)
					}
				}
				card.Groups = runningExecutionGroups(old.Groups, card.Workers)
				card.ActiveRuns = old.ActiveRuns
			case active && !waitParked && (old.Finished || (old.Phase == stateQueued && !old.ReplyCard)):
				card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
				key = card.Anchor
				for _, previousWorker := range old.Workers {
					if previousWorker.Status == "running" {
						card.Workers = append(card.Workers, previousWorker)
					}
				}
				card.Groups = runningExecutionGroups(old.Groups, card.Workers)
				if !otherTask {
					card.ActiveRuns = old.ActiveRuns
				}
				if reply == nil && old.Phase == stateQueued && sameTask && snapshot.ReplyRevision > 0 && len(old.ExecutionSteps) > 0 {
					// A queued card has no worker updates, so its last step
					// is the accepted reply. Keep its original timestamp.
					appendExecutionStep(&card, old.ExecutionSteps[len(old.ExecutionSteps)-1])
				} else if reply == nil {
					appendExecutionStep(&card, store.ExecutionStep{Text: executionResumedText, At: at})
					if legacyReplyResume(old.Phase, ref.state) {
						fallbackReason = "missing_metadata"
					}
				}
			case closedAnchor:
				// Frozen: per-run accounting still checkpoints without any
				// card write, so nothing repaints the closed conversation.
				return saveUsageOnly()
			case resumeCheck && old.Phase == ref.state && previous.BranchHighlight == ref.branchHighlight:
				// Same active phase already persisted: nothing to update.
				return false, nil
			case reply != nil || final != "" || waiting || !old.Finished:
				card.Workers, card.OmittedSteps, card.Groups = old.Workers, old.OmittedSteps, old.Groups
				card.Timeline, card.ExecutionSteps = old.Timeline, old.ExecutionSteps
				if previous.ExecutionTaskID == "" || previous.ExecutionTaskID == ref.taskID {
					card.ActiveRuns = old.ActiveRuns
				}
				// Issue #440: a public phase transition joins the unified
				// timeline even though the header carries the phase — the
				// interleaved chronology stays readable without headers.
				// Replies, resume transitions and closed states announce
				// themselves through their own steps or the result text.
				if reply == nil && final == "" && !waiting {
					if waitParked {
						// Issue #455: admission out of a parked wait resumes
						// execution on the same card. The line is announced
						// once per episode: a same-episode retry or re-park
						// (a later claim of the same durable episode identity,
						// scoped to this card's own task) stays silent — the
						// park summary's 第 N 次 distinguished the repeated
						// attempts — while a genuinely new episode announces
						// itself again.
						if old.WaitResumed == "" || old.WaitResumed != old.WaitEpisode {
							appendExecutionStep(&card, store.ExecutionStep{Text: autoResumeStepText(old.WaitSince, at), At: at})
							card.WaitResumed = old.WaitEpisode
						}
					} else if step := executionPhaseStep(old.Phase, ref.state); step != "" {
						appendExecutionStep(&card, store.ExecutionStep{Text: step, At: at})
					}
				}
				if waitParked {
					// The park ended (admission, terminal or deterministic
					// pause): the wait summary leaves the card with it. The
					// episode identity rides on for repeat suppression; a
					// final closure below clears everything.
					card.WaitSummary, card.WaitSince = "", time.Time{}
				}
				if waitParked && final != "" {
					// Terminal and human-hand closures leave nothing behind:
					// no wait bookkeeping survives on a closed card.
					card.WaitEpisode, card.WaitResumed = "", ""
				}
				// The reply patch marks its card so running/reviewing keep
				// updating it; a queued pause patch clears the marker again.
				card.ReplyCard = reply != nil || old.ReplyCard && final == ""
				// Issue #417: eligible progress on an open card with a newer
				// visible topic message below it starts a new card — patching
				// would jump the fresh activity above that conversation. A
				// closure arriving after newer conversation must itself
				// appear at bottom, so it opens the new card carrying the
				// final state; only a closure that was still eligible at
				// enqueue time may patch in place, and the dispatch-level
				// check never drops it (final lifecycle status survives the
				// enqueue-to-dispatch race).
				if below, err := s.executionCardBelowVisible(ctx, ref, old.Anchor); err != nil {
					return false, err
				} else if below {
					if ref.localProgress && !cardProven {
						// An unproven reconnect scope only checkpoints.
						return saveUsageOnly()
					}
					card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
					key = card.Anchor
					card.ReplyCard = false
				}
			}
		}
	}
	if reply != nil {
		var text string
		text, fallbackReason = executionReplyLine(reply.metadata)
		snapshot.ReplyRevision = ref.revision
		// Two accepted replies can have the same text. The revision check
		// deduplicates replays, and each new acceptance gets its own step.
		card.ExecutionSteps = append(card.ExecutionSteps, store.ExecutionStep{Text: text, At: at})
		trimExecutionHistory(&card)
	}
	if visual && run != nil && !foldExecutionRun(&card, *run, false) {
		if worker == nil {
			return refreshUsageOnly()
		}
		match := matchExecutionWorker(card.Workers, *worker)
		if match.index == -1 || match.superseded || (match.duplicate == -1 &&
			(worker.ActorID == "" || card.Workers[match.index].ActorID != "")) {
			return refreshUsageOnly()
		}
	}
	if !applyExecutionLine(&card, line, at, worker, detail, notice) && (run == nil || worker != nil) {
		return refreshUsageOnly()
	}
	if worker != nil && !transport {
		syncExecutionWorkerRun(&card, worker.RunID)
	}
	if waiting && final == "" {
		final = executionWaitingText
	}
	if stats != nil {
		if _, err := s.Store.OutboxItem(ctx, key); err == nil {
			return false, nil
		} else if !isNotFound(err) {
			return false, err
		}
		card.MergedTiming, card.MergedTokens = s.resolveMergedStats(ctx, *stats, &card)
	}
	if snapshot.BranchHighlight != "" {
		card.ExecutionSteps = append(card.ExecutionSteps, store.ExecutionStep{Text: snapshot.BranchHighlight})
	}
	// Anchor rows are card creations: the app completes creates marked as
	// heartbeats without sending, so a new card never carries the flag.
	card.Heartbeat = key != card.Anchor && visual && active && ref.localProgress && !transport
	snapshot.Text, snapshot.ReplyTo, snapshot.IntakeCard = final, ref.rootMessage, &card
	enqueued, err := s.enqueueExecutionSnapshot(ctx, ref, key, snapshot)
	if enqueued && fallbackReason != "" {
		s.logger().Warn("execution reply summary unavailable; using fallback",
			"issue_key", ref.issueKey, "reason", fallbackReason)
	}
	return enqueued && (visual || reply != nil || resumeCheck || final != ""), err
}

func applyExecutionLine(card *store.IntakeCard, line string, at time.Time, worker *store.ExecutionWorker, detail *executionDetail, notice store.ExecutionNotice) bool {
	transport := notice != (store.ExecutionNotice{})
	var resolvedTitle string
	if worker != nil && !transport {
		resolved, ok := updateExecutionWorker(card, *worker)
		if !ok {
			return false
		}
		if resolved == "" {
			line = ""
		} else {
			resolvedTitle = resolved
			if resolved != worker.Title {
				// Keep the generated line in sync with the row's resolved title.
				line = strings.Replace(line, worker.Title, resolved, 1)
			}
		}
	}
	if transport {
		// Issue #440: every actor detail lands in the single rolling
		// chronology under its fixed safe label; the throttle ring and the
		// terminal/superseded checks above are unchanged, and counts and
		// time ranges survive through the chronology's same-actor adjacent
		// fold. Two distinct actors can share one display title; the step
		// identity keeps their repeats apart.
		if detail != nil {
			title := detail.title
			if resolvedTitle != "" {
				title = resolvedTitle
			}
			appendExecutionDetail(card, *detail, at, title)
		} else {
			appendExecutionStep(card, store.ExecutionStep{Text: line, At: at, Notice: notice})
		}
	} else if line != "" && detail != nil {
		// Issue #440: ordinary detail events roll into the shared rolling
		// chronology instead of a per-actor side window. The worker row's
		// resolved title wins over the frame's so a labelless update keeps
		// the known label. A deduped consecutive empty thinking changes
		// nothing and skips the whole snapshot.
		title := detail.title
		if resolvedTitle != "" {
			title = resolvedTitle
		}
		if !appendExecutionDetail(card, *detail, at, title) && worker == nil {
			return false
		}
	} else if line != "" {
		appendExecutionStep(card, store.ExecutionStep{Text: line, At: at})
	}
	return true
}

func (s *Service) enqueueExecutionSnapshot(ctx context.Context, ref taskRef, key string, snapshot executionSnapshot) (bool, error) {
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return false, fmt.Errorf("bridge: encode execution progress snapshot: %w", err)
	}
	return s.Store.EnqueueOutbox(ctx, store.Outbox{
		Key: key, IssueKey: ref.issueKey, Bot: ref.bot, ChatID: ref.chatID,
		RootMessageID: ref.rootMessage, ThreadID: ref.threadID, Payload: encoded,
	})
}

// waitCardSummary renders the parked overlay's top summary line: “自动等待中：<原因> · 第 N 次 · 下次 HH:MM（北京时间）”. The daemon's
// overlay reason is already bounded and secret-redacted; the bridge only
// flattens it defensively. A missing next attempt stays truthful instead of
// inventing a schedule.
func waitCardSummary(wait daemonclient.ExternalWait) string {
	line := fmt.Sprintf("自动等待中：%s · 第 %d 次", waitCauseText(wait.Reason), max(wait.Attempts, 1))
	if wait.NextAttemptAt.IsZero() {
		return line + " · 下次尝试待定"
	}
	return line + " · 下次 " + wait.NextAttemptAt.In(waitNoticeZone).Format("15:04") + "（北京时间）"
}

// autoResumeStepText is the single timeline line an automatic admission
// appends to the parked card: “已自动恢复，等待 X 分钟”， minutes rounded up
// from the persisted wait start.
func autoResumeStepText(since, at time.Time) string {
	minutes := int(at.Sub(since) / time.Minute)
	if at.Sub(since)-time.Duration(minutes)*time.Minute > 0 {
		minutes++
	}
	if minutes < 1 {
		minutes = 1
	}
	return fmt.Sprintf("已自动恢复，等待 %d 分钟", minutes)
}

// enqueueExecutionWait updates the live execution card for a task parked on
// an external failure (issue #455). The overlay is progress, not a human
// hand-off: the original open card keeps being updated in place — its
// timeline, workers and merge lifecycle context (#382) survive — with the
// wait line at the top and no mention or to-do anywhere. A card closed by
// an earlier pause opens a fresh resume anchor, because frozen cards are
// never patched (issue #417). Replays collapse through the snapshot
// revision; re-parks and retry-now re-renders update the same card.
func (s *Service) enqueueExecutionWait(ctx context.Context, ref taskRef, task *daemonclient.Task, pending *executionWindow) (bool, error) {
	if ref.issueKey == "" || ref.mode == config.NotifyQuiet || task.ExternalWait == nil {
		return false, nil
	}
	wait := *task.ExternalWait
	eventID := fmt.Sprintf("state/queued/%d", task.Revision)
	firstAnchor := executionCardKey(ref.issueKey)
	latest, err := s.Store.LatestExecutionCardProgress(ctx, firstAnchor)
	first := isNotFound(err)
	if err != nil && !first {
		return false, err
	}
	var previous executionSnapshot
	if !first {
		if err := json.Unmarshal(latest.Payload, &previous); err != nil {
			return false, err
		}
	}
	if pending != nil && pending.dirty && pending.baseID == latest.ID &&
		pending.ref.taskID == ref.taskID && pending.ref.issueKey == ref.issueKey &&
		pending.ref.bot == ref.bot && pending.ref.chatID == ref.chatID &&
		pending.ref.threadID == ref.threadID && pending.ref.rootMessage == ref.rootMessage {
		previous = pending.snapshot
		cloned := cloneExecutionCard(previous.IntakeCard)
		previous.IntakeCard = &cloned
	}
	old := previous.IntakeCard
	if old == nil {
		old = previous.ArchivedExecutionCard
	}
	if !first && previous.ExecutionTaskID != "" && previous.ExecutionTaskID != ref.taskID {
		return false, nil // another task owns this card anchor
	}
	if !first && task.Revision > 0 && task.Revision <= previous.TaskRevision {
		return false, nil // replay or stale observation
	}
	summary := waitCardSummary(wait)
	since := wait.FirstFailedAt
	if since.IsZero() {
		since = task.UpdatedAt
	}
	// The durable episode identity (issue #455 release hardening): the
	// exact RFC3339Nano first-failure instant. It scopes the one-resume-line
	// contract to this episode and task.
	episode := since.UTC().Format(time.RFC3339Nano)
	card := store.IntakeCard{Anchor: firstAnchor, CardOnly: true, Phase: stateQueued}
	key := firstAnchor
	if !first && old != nil && !old.Finished && old.Anchor != "" {
		// Issue #455 requires the ORIGINAL progress card to stay open when
		// the task enters waiting — even when a newer visible topic message
		// sits below it: the wait patch is progress on the card's own
		// lifecycle, not new activity jumping above a conversation (#417's
		// below-visible rule still governs every other update). The card is
		// patched in place at its original anchor.
		cloned := cloneExecutionCard(old)
		card = cloned
		card.Anchor = old.Anchor
		key = old.Anchor + "/update/" + eventID
	} else if !first {
		// A closed card is a frozen record: the wait opens a fresh anchor
		// below it instead of repainting history (#417 unchanged).
		card.Anchor = fmt.Sprintf("%s/resume/%d", firstAnchor, latest.ID)
		key = card.Anchor
	}
	card.Phase, card.CardOnly = stateQueued, true
	card.Finished, card.WaitingForInput, card.ReplyCard, card.Heartbeat = false, false, false, false
	card.WaitSummary, card.WaitSince, card.WaitEpisode = summary, since, episode
	if wait.Phase == stateMerging {
		step := store.ExecutionStep{Text: "合并交付阶段等待外部恢复", At: task.UpdatedAt}
		if len(card.ExecutionSteps) == 0 || card.ExecutionSteps[len(card.ExecutionSteps)-1].Text != step.Text {
			appendExecutionStep(&card, step)
		}
	}
	snapshot := executionSnapshot{
		TaskRevision: task.Revision, BranchHighlight: ref.branchHighlight,
		ExecutionTaskID: ref.taskID, ReplyTo: ref.rootMessage, IntakeCard: &card,
	}
	return s.enqueueExecutionSnapshot(ctx, ref, key, snapshot)
}

func (s *Service) notifyIndexedTask(ctx context.Context, st *nodeState, route config.Route, binding *store.Binding, task daemonclient.Task, reply *executionReply) error {
	var final string
	prior := st.taskIndex[task.ID]
	// Detect an admission ending a parked wait (issue #455): the persisted
	// card snapshot still carries the wait overlay. The auto-resume is
	// announced by the card's own line — no lifecycle message may fire.
	autoResumed := false
	if executionActive(task.State) {
		autoResumed = s.cardCarriesWaitOverlay(ctx, task)
	}
	switch task.State {
	case stateNeedsInput:
		final = executionWaitingText
	case stateReadyMerge:
		final = "验证结束 · 等待合并审批"
	case stateReconcile:
		final = "本轮执行暂停 · 等待人工核对"
	case stateMerged:
		final = feishu.MergedFinalText(task.PartialDelivery != nil)
	case stateCancelled:
		final = "任务已取消"
	case stateQueued, stateWaitingDeps:
		if task.ExternalWait != nil && task.State == stateQueued {
			// Parked on an external failure (issue #455): progress, not a
			// human hand-off — the live card stays open with the wait
			// summary and no final text closes it.
		} else if executionActive(prior.state) || executionActive(binding.LastNotifiedState) {
			final = "等待调度"
		}
	}
	ref := s.executionTaskRef(route, binding, &task)
	targetChanged := ref.branchHighlight != prior.branchHighlight
	// Refresh on phase or target changes. The persisted snapshot suppresses
	// a same-phase replay after a cold start.
	if reply != nil || final != "" || (executionActive(task.State) && (task.State != binding.LastNotifiedState || targetChanged)) {
		eventID := fmt.Sprintf("state/%s/%d", task.State, task.Revision)
		if reply != nil {
			eventID = reply.eventID
		}
		var stats *mergedStats
		if task.State == stateMerged && st.client != nil {
			stats = &mergedStats{task: task, client: st.client}
		}
		enqueued, err := s.enqueueExecutionLine(ctx, ref, eventID, "", final, task.UpdatedAt, nil, nil,
			store.ExecutionNotice{}, stats, reply, executionUsageDelta{}, nil, st.execution[task.ID])
		if errors.Is(err, errStaleExecutionReply) {
			return nil
		} else if err != nil {
			return err
		}
		if enqueued {
			delete(st.execution, task.ID)
			delete(st.progress, ref.issueKey)
		}
	}
	if task.ExternalWait != nil && task.State == stateQueued {
		if enqueued, err := s.enqueueExecutionWait(ctx, ref, &task, st.execution[task.ID]); err != nil {
			return err
		} else if enqueued {
			delete(st.execution, task.ID)
			delete(st.progress, ref.issueKey)
		}
	}
	s.indexTask(st, route, binding, &task)
	return s.notifyTaskEvent(ctx, route, binding, task, st.client, autoResumed)
}

// cardCarriesWaitOverlay reports whether the task's latest persisted card
// snapshot carries the external-wait overlay of the same task — the durable
// evidence that this admission ends a parked wait rather than an ordinary
// requeue. A missing or foreign snapshot is not evidence.
func (s *Service) cardCarriesWaitOverlay(ctx context.Context, task daemonclient.Task) bool {
	latest, err := s.Store.LatestExecutionCardProgress(ctx, executionCardKey(task.IssueKey))
	if err != nil {
		return false
	}
	var previous executionSnapshot
	if json.Unmarshal(latest.Payload, &previous) != nil || previous.IntakeCard == nil {
		return false
	}
	return previous.ExecutionTaskID == task.ID && previous.IntakeCard.WaitSummary != ""
}

// foldExecutionRun uses event time for liveness and the actor's run/turn
// as the boundary for carrying start, action and outcome forward.
func foldExecutionRun(card *store.IntakeCard, update store.ExecutionRun, progress bool) bool {
	index := slices.IndexFunc(card.ActiveRuns, func(run store.ExecutionRun) bool {
		return run.Role == update.Role && update.ActorID != "" && run.ActorID == update.ActorID
	})
	if index == -1 {
		index = slices.IndexFunc(card.ActiveRuns, func(run store.ExecutionRun) bool {
			return run.Role == update.Role && run.RunID == update.RunID
		})
	}
	if index == -1 {
		update.ElapsedMS = observedRuntime(update)
		card.ActiveRuns = append(card.ActiveRuns, update)
		trimExecutionRuns(card)
		return true
	}

	previous := card.ActiveRuns[index]
	if update.RunID < previous.RunID || previous.Turn > 0 && update.Turn > 0 && update.Turn < previous.Turn ||
		previous.ActorID != "" && update.ActorID != "" && previous.ActorID != update.ActorID {
		return false
	}
	if update.RunID > previous.RunID {
		if progress {
			return false // a new run needs a lifecycle start or explicit recovery
		}
		card.RetiredRunID = max(card.RetiredRunID, previous.RunID)
		update.ElapsedMS = observedRuntime(update)
		card.ActiveRuns[index] = update
		return true
	}
	if progress && (previous.Finished || previous.Turn > 0 && update.Turn > previous.Turn || !update.LastObservedAt.IsZero() &&
		(!update.LastObservedAt.After(previous.LastObservedAt) || update.LastObservedAt.Before(previous.StartedAt))) {
		return false
	}
	if !progress && previous.Finished {
		return false
	}
	applied := previous
	if applied.ActorID == "" {
		applied.ActorID = update.ActorID
	}
	applied.Turn = max(applied.Turn, update.Turn)
	if applied.StartedAt.IsZero() {
		applied.StartedAt = update.StartedAt
	}
	if update.LastObservedAt.After(applied.LastObservedAt) {
		applied.LastObservedAt = update.LastObservedAt
	}
	if update.Title != "" {
		applied.Title = update.Title
	}
	if update.Activity != "" {
		applied.Activity = update.Activity
	}
	applied.ElapsedMS = max(applied.ElapsedMS, update.ElapsedMS)
	if !update.LastObservedAt.IsZero() {
		applied.ElapsedMS = observedRuntime(applied)
	}
	applied.Finished = update.Finished
	if applied == previous {
		return false
	}
	card.ActiveRuns[index] = applied
	return true
}

func observedRuntime(run store.ExecutionRun) int64 {
	if !run.StartedAt.IsZero() && !run.LastObservedAt.Before(run.StartedAt) {
		return run.LastObservedAt.Sub(run.StartedAt).Milliseconds()
	}
	return max(0, run.ElapsedMS)
}

// The legacy row reconciles an actor with its run-only duplicate, including
// a terminal outcome that arrived without actor identity.
func syncExecutionWorkerRun(card *store.IntakeCard, runID int64) {
	index := slices.IndexFunc(card.Workers, func(worker store.ExecutionWorker) bool { return worker.RunID == runID })
	if index == -1 {
		return
	}
	worker := card.Workers[index]
	latest := -1
	for i, run := range card.ActiveRuns {
		if run.Role == "worker" && run.RunID == runID && (latest == -1 || run.Finished) {
			latest = i
		}
	}
	if latest == -1 {
		return
	}
	run := card.ActiveRuns[latest]
	run.ActorID, run.Turn, run.Title = worker.ActorID, worker.Turn, worker.Title
	run.Finished = workerTurnTerminal(worker.Status)
	if run.Finished {
		run.LastObservedAt = worker.UpdatedAt
	}
	card.ActiveRuns = slices.DeleteFunc(card.ActiveRuns, func(old store.ExecutionRun) bool {
		sameActor := old.Role == "worker" && worker.ActorID != "" && old.ActorID == worker.ActorID
		if sameActor && old.RunID != runID {
			card.RetiredRunID = max(card.RetiredRunID, old.RunID)
		}
		return old.Role == "worker" && old.RunID == runID || sameActor
	})
	card.ActiveRuns = append(card.ActiveRuns, run)
}

// trimExecutionRuns caps the active-run ledger at store.ExecutionRunLimit,
// evicting finished runs first — the oldest stored observation first — and
// otherwise the oldest entry, so still-running work always survives.
func trimExecutionRuns(card *store.IntakeCard) {
	for len(card.ActiveRuns) > store.ExecutionRunLimit {
		oldest := -1
		for i := range card.ActiveRuns {
			if oldest == -1 {
				oldest = i
				continue
			}
			if card.ActiveRuns[i].Finished != card.ActiveRuns[oldest].Finished {
				if card.ActiveRuns[i].Finished {
					oldest = i // finished entries roll off before running ones
				}
				continue
			}
			if card.ActiveRuns[i].LastObservedAt.Before(card.ActiveRuns[oldest].LastObservedAt) {
				oldest = i
			}
		}
		card.RetiredRunID = max(card.RetiredRunID, card.ActiveRuns[oldest].RunID)
		card.ActiveRuns = slices.Delete(card.ActiveRuns, oldest, oldest+1)
	}
}

// cloneExecutionCard deep-copies a persisted card projection so a pending
// burst update can fold into an isolated copy: slice fields must never
// alias the stored snapshot while the copy is mutated before commit.
func cloneExecutionCard(card *store.IntakeCard) store.IntakeCard {
	cloned := *card
	cloned.RunUsage = maps.Clone(card.RunUsage)
	if card.Timeline != nil {
		cloned.Timeline = slices.Clone(card.Timeline)
	}
	if card.Workers != nil {
		cloned.Workers = slices.Clone(card.Workers)
	}
	if card.ExecutionSteps != nil {
		cloned.ExecutionSteps = slices.Clone(card.ExecutionSteps)
	}
	if card.ActiveRuns != nil {
		cloned.ActiveRuns = slices.Clone(card.ActiveRuns)
	}
	if card.Groups != nil {
		cloned.Groups = slices.Clone(card.Groups)
		for i := range cloned.Groups {
			cloned.Groups[i].Events = slices.Clone(cloned.Groups[i].Events)
		}
	}
	return cloned
}
