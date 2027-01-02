package server

// Issue #1197 wave 1: the route and auth skeleton of GET /api/usage/runtime.
// This wave locks only the contract and the entry point — the projection
// itself is the Server wave's work, so the handler answers the honest
// skeleton: every source listed as unprojected, every slice present and
// empty, and no credential-shaped fact anywhere in the response. It reuses
// the console gate's admin stamp exactly like /api/model-quota-plans: an
// ordinary visitor (and any caller the Server did not verify) gets 401 and
// the mere existence of the projection discloses nothing.

import (
	"encoding/json"
	"net/http"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// serveUsageRuntime answers GET (and HEAD) of the runtime projection.
func (s *Server) serveUsageRuntime(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if _, admin := p.AdminUser(r.Context()); !admin {
		writeSnippetErr(w, http.StatusUnauthorized, "管理认证失败：运行与额度读取需要已通过认证的管理员凭据")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		report := p.UsageRuntimeReport{
			Generated:  s.now().UTC().Format(time.RFC3339),
			Sources:    runtimeSkeletonSources(),
			Runners:    []p.UsageRuntimeRunner{},
			Teams:      []p.UsageRuntimeTeam{},
			Executions: []p.UsageRuntimeExecution{},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(report)
	default:
		w.Header().Set("Allow", "GET, HEAD")
		writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// runtimeSkeletonSources is the wave-1 honest state: each planned source
// is named and marked unprojected, so the frontend can build against the
// shape without the contract pretending data exists.
func runtimeSkeletonSources() []p.UsageRuntimeSource {
	return []p.UsageRuntimeSource{
		{Name: p.UsageRuntimeSourceNameRunners, State: p.UsageRuntimeSourceUnprojected},
		{Name: p.UsageRuntimeSourceNameTeams, State: p.UsageRuntimeSourceUnprojected},
		{Name: p.UsageRuntimeSourceNameDefaults, State: p.UsageRuntimeSourceUnprojected},
		{Name: p.UsageRuntimeSourceNameExecutions, State: p.UsageRuntimeSourceUnprojected},
	}
}
