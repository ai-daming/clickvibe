package bridge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/daemonclient"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

const (
	approvalPathsCommand = "/approval-paths"
	// Leave space for range labels, the next command, and the requester mention.
	approvalPathsPageRunes = 2200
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

	evidence, err := client.ApprovalPaths(ctx, detail.ID, revision, start)
	if err != nil {
		var apiErr *daemonclient.Error
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			return reply("此审批版本或页码没有可读取的受保护路径证据。旧审批可能只有通知中的摘要。")
		}
		return err
	}
	if len(evidence.Paths) == 0 || start > evidence.Total || len(evidence.Paths)-1 > evidence.Total-start {
		return reply("此审批版本没有可读取的受保护路径证据。")
	}
	return reply(s.approvalPathsPage(evidence, revision, start, offset))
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
