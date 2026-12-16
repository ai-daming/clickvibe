package intake

import (
	"context"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func (s *Service) readLeadMaterials(ctx context.Context, options WorkerOptions, row store.IntakeRow, rec record, repo config.Repo, ids []string) (string, intakeagent.Request, error) {
	if len(ids) == 0 || len(ids) > 8 {
		return "", intakeagent.Request{}, ErrInvalid
	}
	req, cleanup, err := s.prepareModelRequest(ctx, options, row, rec, repo, ids)
	if err != nil {
		if cleanup != nil {
			cleanup()
		}
		return "", intakeagent.Request{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	var evidence strings.Builder
	hasImage := false
	for _, turn := range req.Turns {
		for _, ref := range turn.Attachments {
			if ref.Path != "" && ref.Kind == intakeagent.AttachmentKindImage {
				hasImage = true
			}
		}
		if turn.Role != intakeagent.RoleAssistant || turn.MessageID != "" {
			continue
		}
		evidence.WriteString(stripMaterialHeader(turn.Text))
	}
	if hasImage {
		if evidence.Len() > 0 && !strings.HasSuffix(evidence.String(), "\n") {
			evidence.WriteString("\n")
		}
		evidence.WriteString("工具只返回文本，图片请核对当前会话原始附件，不能基于本次结果声称核实图片。")
	}
	return evidence.String(), req, nil
}

func stripMaterialHeader(text string) string {
	line, rest, found := strings.Cut(text, "\n")
	if strings.HasPrefix(line, "消息 ") && strings.Contains(line, "的材料") {
		if found {
			return rest
		}
		return ""
	}
	return text
}
