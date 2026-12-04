package bridge

import (
	"context"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/intake"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	recoveryReadTimeout  = 2 * time.Second
	recoveryCauseBudget  = 240
	reconcileCauseBudget = 3000
)

func taskMatchesBinding(task *daemonclient.Task, binding *store.Binding, route config.Route, node string) bool {
	return node != "" && node == binding.DaemonNodeID && validTask(task) &&
		task.ID == binding.TaskID && sameIssueKey(task.IssueKey, binding.IssueKey) &&
		strings.EqualFold(task.Repo, strings.TrimSpace(route.Repo))
}

// refreshedRecoveryTask checks the exact scope used for triage, then uses
// the new detail for all eligibility facts, including same-phase changes.
func (s *Service) refreshedRecoveryTask(ctx context.Context, client *daemonclient.Client,
	binding *store.Binding, route config.Route, previous daemonclient.TaskDetail) *daemonclient.TaskDetail {
	ctx, cancel := context.WithTimeout(ctx, recoveryReadTimeout)
	defer cancel()
	current, err := client.Task(ctx, binding.TaskID)
	if err != nil || !taskMatchesBinding(&current.Task, binding, route, client.ID()) ||
		current.Revision < previous.Revision || current.State != previous.State {
		return nil
	}
	live, err := s.Store.BindingByThread(ctx, binding.Bot, binding.ChatID, binding.RootMessageID, binding.ThreadID)
	if err != nil || !taskMatchesBinding(&current.Task, live, route, client.ID()) ||
		live.RootMessageID != binding.RootMessageID || live.ThreadID != binding.ThreadID ||
		live.RequesterOpenID != binding.RequesterOpenID {
		return nil
	}
	if kind := attentionKindFor(current.State); kind != "" {
		if !validAttention(previous.Attention, previous.ID, kind) ||
			!sameOpenAttention(current.Attention, previous.Attention) {
			return nil
		}
	}
	return &current
}

func sameOpenAttention(current, expected *daemonclient.Attention) bool {
	return expected != nil && validAttention(current, expected.TaskID, expected.Kind) &&
		current.ID == expected.ID && current.Revision == expected.Revision
}

// recoveryCommands accepts validated task detail. A nil message addresses
// configured merge approvers in a broadcast. Interactive command guards
// use the sender and message shape from the original request.
func recoveryCommands(route config.Route, binding *store.Binding, detail *daemonclient.TaskDetail, msg *Message) []string {
	if detail == nil {
		return nil
	}
	if kind := attentionKindFor(detail.State); kind != "" && !validAttention(detail.Attention, detail.ID, kind) {
		return nil
	}
	if msg == nil && detail.State != stateReconcile {
		return nil
	}
	privileged := len(route.MergeApprovers) > 0
	if msg != nil {
		if msg.SenderOpenID == "" {
			return nil
		}
		privileged = !hasGuardDisqualifier(*msg) && isApprover(route, msg.SenderOpenID)
	}
	switch detail.State {
	case stateRunning, stateReviewing:
		return []string{"/steer <修改意见>"}
	case stateNeedsInput:
		return []string{"/reply <答复内容>"}
	case stateReadyMerge:
		commands := []string{"/reply <返工意见>"}
		if privileged && !isQuestionForm(msg.Text) && !approvalStale(*msg, detail.Attention) {
			commands = append(commands, "「批准」或 /approve")
		}
		return commands
	case stateReconcile:
		if !privileged {
			return nil
		}
		commands := []string{"/resume"}
		if strings.HasPrefix(detail.PendingEffect, "merge:") {
			commands = append(commands, "/resolve-unmerged")
		}
		if reconcileCancelAvailable(*detail) {
			commands = append(commands, "/cancel")
		}
		return commands
	case stateQueued, stateWaitingDeps:
		if !hasGuardDisqualifier(*msg) && canCancel(binding, route, *msg) &&
			detail.PendingEffect == "" && detail.Revision > 0 {
			return []string{"/cancel"}
		}
	}
	return nil
}

// Only known terminal statuses establish that every previous run settled.
func reconcileCancelAvailable(detail daemonclient.TaskDetail) bool {
	if detail.Runs == nil {
		return false
	}
	for _, run := range detail.Runs {
		switch run.Status {
		case "done", "completed", "succeeded", "finished", "failed", "interrupted", "cancelled", "stopped", "aborted":
		default:
			return false
		}
	}
	return true
}

func recoveryNotice(text string, route config.Route, binding *store.Binding, detail *daemonclient.TaskDetail, msg *Message) string {
	commands := recoveryCommands(route, binding, detail, msg)
	if len(commands) == 0 {
		return text
	}
	prefix := "当前可用指令："
	if msg == nil {
		prefix = "\n项目管理员可回复 "
	}
	return text + prefix + strings.Join(commands, "、") + "。"
}

const slashRejection = "该指令在当前阶段不可用或格式有误。"

func triageFailure(cause string) string {
	if cause == "" {
		return "暂时无法处理这条消息。"
	}
	return "暂时无法处理这条消息（" + cause + "）。"
}

func (s *Service) enqueueRecovery(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, detail *daemonclient.TaskDetail, text, tag string) error {
	return s.enqueueHint(ctx, binding, msg, recoveryNotice(text, route, binding, detail, &msg), tag)
}

func (s *Service) enqueueModelRecovery(ctx context.Context, binding *store.Binding, route config.Route,
	msg Message, client *daemonclient.Client, previous daemonclient.TaskDetail, text, tag string) error {
	return s.enqueueRecovery(ctx, binding, route, msg, s.refreshedRecoveryTask(ctx, client, binding, route, previous), text, tag)
}

var (
	recoveryEscape         = regexp.MustCompile("\\x1b\\[[0-?]*[ -/]*[@-~]")
	recoveryAuthorization  = regexp.MustCompile(`(?i)\b(?:bearer|basic)[\s:=]+[a-z0-9._~+/=-]+`)
	recoveryAssignment     = regexp.MustCompile(`(?i)\b(?:authorization|cookie|[a-z0-9_-]*(?:token|secret|password|passwd|api[_-]?key))["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;&}]+)`)
	recoveryURLCredentials = regexp.MustCompile(`(?i)(://)[^\s/@]+:[^\s/@]+@`)
	recoveryAPIKey         = regexp.MustCompile(`\b(?:sk-[a-zA-Z0-9_-]{16,}|AKIA[A-Z0-9]{16}|xox[a-z]-[A-Za-z0-9-]{8,}|AIza[A-Za-z0-9_-]{30,})\b`)
)

// recoveryDiagnostic is shared by interactive and broadcast failures.
// Redaction precedes flattening and clipping so neither can expose a
// fragment of an otherwise recognizable credential.
func (s *Service) recoveryDiagnostic(text string, budget int) string {
	text = recoveryEscape.ReplaceAllString(text, "")
	redact := func(secret string) {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	if s.Config != nil {
		for _, node := range s.Config.Daemons {
			redact(node.Token)
		}
		for _, bot := range s.Config.Bots {
			redact(bot.AppSecret)
		}
	}
	for _, name := range intake.FrontDeskPassEnv {
		upper := strings.ToUpper(name)
		for _, credential := range []string{"KEY", "TOKEN", "SECRET", "PASSWORD", "CREDENTIAL"} {
			if strings.Contains(upper, credential) {
				redact(os.Getenv(name))
				break
			}
		}
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = recoveryURLCredentials.ReplaceAllString(text, "${1}[REDACTED]@")
	text = recoveryAuthorization.ReplaceAllString(text, "[REDACTED]")
	text = recoveryAssignment.ReplaceAllString(text, "[REDACTED]")
	text = recoveryAPIKey.ReplaceAllString(text, "[REDACTED]")
	return oneLine(intake.SanitizeSecretsKeepLinks(text), budget)
}
