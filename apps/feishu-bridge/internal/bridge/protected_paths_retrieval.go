package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	approvalPathsCommand = "/approval-paths"
	// Leave space for range labels, the next command, and the requester mention.
	approvalPathsPageRunes = 2200
	// Bounds only the single evidence GET; the reply write happens after it.
	approvalPathsReadTimeout = 2 * time.Second
)

func (s *Service) replyApprovalPaths(ctx context.Context, binding *store.Binding, msg Message,
	client *daemonclient.Client, detail daemonclient.TaskDetail, args []string) error {
	reply := func(text string) error {
		return s.enqueueHint(ctx, binding, msg, text, "approval-paths")
	}
	badCommand := func() error {
		return reply("请单独发送 /approval-paths <审批版本>，续页请使用上一条证据回复中的命令。")
	}
	if len(args) < 1 || len(args) > 3 || strings.ContainsAny(msg.Text, "\r\n") {
		return badCommand()
	}
	revision, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || revision < 1 {
		return badCommand()
	}
	start, offset := 1, 0
	if len(args) >= 2 {
		start, err = strconv.Atoi(args[1])
		if err != nil || start < 1 {
			return badCommand()
		}
	}
	if len(args) == 3 {
		offset, err = strconv.Atoi(args[2])
		if err != nil || offset < 1 {
			return badCommand()
		}
	}
	if detail.State != stateReadyMerge || !validAttention(detail.Attention, detail.ID, kindReadyToMerge) ||
		detail.Attention.Revision != revision {
		return reply("此版本已无开放的合并审批，请查看本话题的最新审批通知。")
	}

	readCtx, cancel := context.WithTimeout(ctx, approvalPathsReadTimeout)
	evidence, err := client.ApprovalPaths(readCtx, detail.ID, revision, start)
	cancel()
	if parentErr := ctx.Err(); parentErr != nil {
		return parentErr
	}
	if err != nil {
		var apiErr *daemonclient.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return reply("此审批版本或页码没有可读取的受保护路径证据。旧审批可能只有通知中的摘要。")
		}
		// Completing the inbox item depends on persisting the hint.
		retry := fmt.Sprintf("%s %d", approvalPathsCommand, revision)
		if len(args) >= 2 {
			retry += " " + strconv.Itoa(start)
		}
		if offset > 0 {
			retry += " " + strconv.Itoa(offset)
		}
		return reply("受保护路径证据暂时读取失败（" + s.approvalPathsCause(err) + "）。请稍后重新发送以下指令。\n" + retry)
	}
	if len(evidence.Paths) == 0 || start > evidence.Total || len(evidence.Paths)-1 > evidence.Total-start {
		return reply("此审批版本没有可读取的受保护路径证据。")
	}
	return reply(s.approvalPathsPage(evidence, revision, start, offset))
}

// approvalPathsCause renders a fixed failure label with an optional reason from
// a structured Control API error.
func (s *Service) approvalPathsCause(err error) string {
	var apiErr *daemonclient.Error
	if errors.As(err, &apiErr) {
		status := strconv.Itoa(apiErr.Status)
		label := "服务返回 HTTP " + status
		// The client also uses Error for unstructured response snippets.
		if apiErr.Code == "http_error" || apiErr.Message == status+" "+http.StatusText(apiErr.Status) {
			return label
		}
		reason := stripExecutionControls(recoveryEscape.ReplaceAllString(apiErr.Message, ""))
		reason = s.redactRecoveryCredentials(RedactCredentials(reason))
		reason = oneLine(protectedPathEscapes.Replace(reason), 120)
		if reason == "" {
			return label
		}
		return label + "：" + reason
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "读取超时"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return "读取超时"
		}
		return "连接守护进程失败"
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return "连接中断"
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &syntaxErr) || errors.As(err, &typeErr) {
		return "响应解码失败"
	}
	return "读取失败"
}

func (s *Service) approvalPathsPage(evidence daemonclient.ApprovalPaths, revision int64, start, offset int) string {
	var text strings.Builder
	fmt.Fprintf(&text, "受保护路径 · 审批版本 %d · 共 %d 条", revision, evidence.Total)
	remaining := approvalPathsPageRunes - utf8.RuneCountInString(text.String())
	next := start
	for _, path := range evidence.Paths {
		literal := []rune(s.protectedPathLiteral(path))
		if offset >= len(literal) {
			return "文件名的续读位置已不可用，请从该文件的起始页重新查询。"
		}
		label := fmt.Sprintf("\n%d. ", next)
		if offset > 0 {
			label = fmt.Sprintf("\n%d. （从字符 %d 续读）", next, offset+1)
		}
		room := remaining - utf8.RuneCountInString(label)
		if len(literal)-offset > room {
			if next == start {
				// A single path can exceed a page. The offset counts runes
				// in the displayed literal, so adjacent fragments join.
				text.WriteString(label + string(literal[offset:offset+room]))
				fmt.Fprintf(&text, "\n本文件未显示完。续读 %s %d %d %d", approvalPathsCommand, revision, next, offset+room)
				return text.String()
			}
			break
		}
		text.WriteString(label + string(literal[offset:]))
		remaining = room - len(literal) + offset
		next++
		offset = 0
	}
	if next <= evidence.Total {
		fmt.Fprintf(&text, "\n续页 %s %d %d", approvalPathsCommand, revision, next)
	}
	return text.String()
}
