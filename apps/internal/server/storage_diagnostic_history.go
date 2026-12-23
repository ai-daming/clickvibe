package server

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func (s *Server) recordRunnerStorageDiagnostic(runner string, d p.ExecutionDiagnostic) {
	var detail string
	switch d.Phase {
	case "runner exit":
		detail = "Runner 进程异常退出"
	case "claim":
		detail = "Runner 领取任务失败"
	case "drain":
		detail = "Runner 补送未完成"
	case "team process":
		detail = "Runner 监测到 Team 进程故障"
	case "sweep":
		detail = "Runner 清理失败"
	case "heartbeat":
		detail = "Runner 心跳上报失败"
	case "storage report":
		detail = "Runner 存储上报失败"
	default:
		return
	}
	at, err := time.Parse(time.RFC3339Nano, d.Time)
	if err != nil {
		return
	}
	s.recordStorageEvent(d.ID, storageHistoryEvent{At: at, Scope: storageScopeRef{Source: runner},
		Kind: storageHistoryProcessFault, Outcome: "failed", Detail: detail})
}

func (s *Server) recordTeamStorageDiagnostic(e p.Event) {
	if e.Kind != p.TeamDiagnosticKind {
		return
	}
	at, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return
	}
	s.recordStorageEvent(e.ID, storageHistoryEvent{At: at, Scope: s.storageFactScope(e.Project, e.Issue),
		Kind: storageHistoryProcessFault, Outcome: "failed", Detail: "Team 进程异常退出"})
}
