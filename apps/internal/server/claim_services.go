package server

import (
	"context"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) taskServicesDispatchBlock(ctx context.Context, project p.Project) string {
	if len(project.Services) == 0 {
		return ""
	}
	req := p.CapabilityRequirement{Kind: p.CapabilityKindEntry, ID: p.TaskServicesEntry}
	if s.claimerMeetsCapability(ctx, req, "") {
		return ""
	}
	return "任务服务准入：当前 Runner 未确认可用的隔离容器运行时，依赖服务的检查尚未执行。"
}
