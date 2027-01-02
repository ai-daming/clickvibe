package server

// Issue #1197 wave 2: the Go projection of GET /api/usage/runtime. The
// handler keeps the wave-1 entry discipline — console gate's admin stamp
// exactly like /api/model-quota-plans (an ordinary visitor gets 401 and the
// mere existence of the projection discloses nothing), no-store, GET/HEAD
// only — and answers the real projection:
//
//   - live refresh (plain GET): runners, teams and current-config defaults,
//     read without touching the historical archive; the executions source
//     is marked stale, never back-filled from a previous read.
//   - history=1: the same response shape with the executions source
//     independently refreshed through its own bounded archived read; the
//     per-member credential join (the same proven project/issue/member's
//     last #1194 selection fact) is refreshed with it.
//
// A source that cannot be read never blocks the others: its own state and
// bounded detail say so, and every other slice stays queryable.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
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
		report := s.usageRuntimeReport(r.Context(), r.URL.Query().Get("history") == "1")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(report)
	default:
		w.Header().Set("Allow", "GET, HEAD")
		writeSnippetErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// runtimeExecutionsStaleDetail is the live read's honest executions state:
// the evidence exists behind history=1 and is not refreshed — never
// back-filled from a previous read, never presented as empty current fact.
const runtimeExecutionsStaleDetail = "实时读取不刷新历史执行证据；传 history=1 单独刷新"

// runtimeTruncatedDetail states the executions bound and the partial read
// semantics: the shown executions are the most recent of the archive, and
// older launches stay queryable through the existing /api/usage location
// contract.
func runtimeTruncatedDetail() string {
	return "已按最近 " + strconv.Itoa(RuntimeExecutionBound) + " 条执行截断；更早的执行仍可通过用量明细定位"
}

// usageRuntimeReport assembles the whole projection. Every source is read
// for itself; a failed read degrades only its own state and detail.
func (s *Server) usageRuntimeReport(ctx context.Context, history bool) p.UsageRuntimeReport {
	generated := s.now().UTC().Format(time.RFC3339)
	report := p.UsageRuntimeReport{
		Generated:  generated,
		Sources:    []p.UsageRuntimeSource{},
		Runners:    []p.UsageRuntimeRunner{},
		Teams:      []p.UsageRuntimeTeam{},
		Executions: []p.UsageRuntimeExecution{},
	}
	// Defaults source: the #1193 credential reports (runner-configured
	// sources) plus the #1196 confirmed-plan index both live behind it. A
	// failed report read degrades the defaults source alone; the runner and
	// member projections above keep everything that did read.
	records, recordsErr := s.loadCredentialReports()
	plans, plansErr := s.runtimePlanIndex()
	defaultsState, defaultsDetail := p.UsageRuntimeSourceOK, ""
	if recordsErr != nil {
		defaultsState, defaultsDetail = p.UsageRuntimeSourceError, Safe(recordsErr)
	}
	if plansErr != nil {
		report.Gaps = append(report.Gaps, p.LogGap{Scope: "model_quota_plans", Reason: Safe(plansErr)})
	}
	// Executions source: refreshed only on the explicit history read.
	execState, execDetail := p.UsageRuntimeSourceStale, runtimeExecutionsStaleDetail
	var memberCreds map[string]p.CredentialRef
	var memberSels map[string]p.CredentialSelection
	var execs []p.UsageRuntimeExecution
	if history {
		var execErr error
		var truncated bool
		var execGaps []p.LogGap
		execs, memberCreds, memberSels, truncated, execGaps, execErr = s.collectRuntimeExecutions(ctx, plans)
		if execErr != nil {
			execState, execDetail = p.UsageRuntimeSourceError, Safe(execErr)
			execs = nil
		} else {
			execState = p.UsageRuntimeSourceOK
			if truncated {
				execDetail = runtimeTruncatedDetail()
			} else {
				execDetail = ""
			}
			report.Gaps = append(report.Gaps, execGaps...)
		}
	}
	report.Executions = append(report.Executions, execs...)
	// Runners source: the exact /api/status registry facts, with this
	// runner's own latest report folded in as defaults. The source date is
	// the latest heartbeat the registry itself proves — never the response
	// time; a registry with no runner proves no date.
	views := s.runnerViews(s.now())
	runnerUpdated := ""
	report.Runners = make([]p.UsageRuntimeRunner, 0, len(views))
	for _, v := range views {
		rn := p.UsageRuntimeRunner{
			ID:       v.ID,
			Name:     v.Name,
			Online:   v.Online,
			LastSeen: v.LastSeen.UTC().Format(time.RFC3339),
			Capacity: v.Capacity,
			Active:   v.Active,
		}
		if stamp := v.LastSeen.UTC().Format(time.RFC3339); stamp > runnerUpdated {
			runnerUpdated = stamp
		}
		if defaultsState == p.UsageRuntimeSourceOK {
			if rec, ok := records[v.ID]; ok {
				rn.Defaults = runtimeRunnerDefaults(rec, plans)
			}
		}
		report.Runners = append(report.Runners, rn)
	}
	// Teams source: the exact /api/status team facts with the per-member
	// current-default fold and — on a history read — the last archived
	// credential fact of the same proven project/issue/member. The live
	// team snapshot carries no timestamp of its own, so the source proves
	// no date: unknown stays empty, never the response time.
	teams := s.activeTeams()
	report.Teams = make([]p.UsageRuntimeTeam, 0, len(teams))
	for _, tv := range teams {
		report.Teams = append(report.Teams, s.runtimeTeamView(tv, memberCreds, memberSels, plans))
	}
	// Source dates come only from each source's own proven observations:
	// the defaults source dates by its latest accepted report, the
	// executions source by its latest dated archived record. A failed or
	// empty read keeps the last proven date only when it is already in
	// hand and otherwise states no date at all — the response time is
	// `generated`, never reassigned onto a source.
	defaultsUpdated := ""
	if recordsErr == nil {
		for _, rec := range records {
			if stamp := rec.ReportedAt.UTC().Format(time.RFC3339); stamp > defaultsUpdated {
				defaultsUpdated = stamp
			}
		}
	}
	execUpdated, execLatest := "", int64(-1)
	for i := range execs {
		if stamp, rec := execs[i].Selection.OccurredAt, runtimeRecency(execs[i].Selection.OccurredAt); rec > execLatest {
			execUpdated, execLatest = stamp, rec
		}
	}
	report.Sources = append(report.Sources,
		p.UsageRuntimeSource{Name: p.UsageRuntimeSourceNameRunners, State: p.UsageRuntimeSourceOK, UpdatedAt: runnerUpdated},
		p.UsageRuntimeSource{Name: p.UsageRuntimeSourceNameTeams, State: p.UsageRuntimeSourceOK},
		p.UsageRuntimeSource{Name: p.UsageRuntimeSourceNameDefaults, State: defaultsState, UpdatedAt: defaultsUpdated, Detail: defaultsDetail},
		p.UsageRuntimeSource{Name: p.UsageRuntimeSourceNameExecutions, State: execState, UpdatedAt: execUpdated, Detail: execDetail},
	)
	return report
}
