package server

// Issue #1197 wave 2: the live-side projection helpers of GET
// /api/usage/runtime — the runner defaults fold (the runner's own latest
// #1193 report, plan-cited), and the team/member view (the exact
// /api/status facts with the per-member current-default fold from the same
// EffectiveModel resolution the management reads use, plus — on a history
// read — the member's last archived credential fact).

import (
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// runtimeRunnerDefaults folds one node's latest credential report into the
// runner's defaults entries: the report's own scope/role/project/identity
// conclusions, the configured candidate order kept verbatim, each
// candidate plan-cited from the confirmed #1196 plans, and the node's own
// report timestamp. Same-named models on another runner never mix in: the
// record is keyed by the exact runner ID.
func runtimeRunnerDefaults(rec credentialReportRecord, plans map[string]runtimePlanRef) []p.UsageRuntimeDefault {
	out := make([]p.UsageRuntimeDefault, 0, len(rec.Report.Usages))
	for _, u := range rec.Report.Usages {
		d := p.UsageRuntimeDefault{
			CredentialUsage: p.CredentialUsage{
				Scope:    u.Scope,
				Role:     u.Role,
				Project:  u.Project,
				Identity: u.Identity,
			},
			Candidates: make([]p.UsageRuntimeCandidate, 0, len(u.Candidates)),
			ReportedAt: rec.ReportedAt.UTC().Format(time.RFC3339),
		}
		for _, c := range u.Candidates {
			cand := p.UsageRuntimeCandidate{CredentialCandidate: c}
			if c.Credential.State == p.CredentialStateIdentified {
				if pl, ok := plans[c.Credential.ID]; ok {
					cand.PlanID, cand.PlanName = pl.id, pl.name
				}
			}
			d.Candidates = append(d.Candidates, cand)
		}
		out = append(out, d)
	}
	return out
}

// runtimeTeamView projects one live team view: the exact /api/status team
// facts and snapshot, each member joined with its current-config default
// and — when the history read proved one — its last archived credential
// fact. The member id is the identity id the Team binds; a scope the fold
// cannot resolve (an unregistered runner, an unknown identity) leaves the
// default empty: unknown, never guessed.
func (s *Server) runtimeTeamView(tv teamView, memberCreds map[string]p.CredentialRef, plans map[string]runtimePlanRef) p.UsageRuntimeTeam {
	out := p.UsageRuntimeTeam{
		Project:    tv.Project,
		Issue:      tv.Issue,
		Title:      tv.Title,
		Stage:      tv.Stage,
		RunnerID:   tv.RunnerID,
		RunnerName: tv.RunnerName,
		Waiting:    tv.Waiting,
		Started:    tv.Started,
		Snapshot:   tv.Snapshot,
		Members:    []p.UsageRuntimeMember{},
	}
	if tv.Snapshot == nil {
		return out
	}
	for _, m := range tv.Snapshot.Members {
		member := p.UsageRuntimeMember{MemberSnapshot: m}
		// Current-config default: the same authoritative fold, attributed
		// to the most specific contributing tier. A CURRENT fact — never
		// back-dated onto an older launch's record.
		if model, _, tier, err := s.effectiveModelTiered(tv.Project, tv.RunnerID, m.ID); err == nil && model != nil {
			member.Default = model.Model
			member.DefaultTier = tier
		}
		// Last archived credential fact of the same proven
		// project/issue/member: present only when a history read proved it.
		if cred, ok := memberCreds[tv.Project+"\x00"+tv.Issue+"\x00"+m.ID]; ok {
			member.CredentialState = cred.State
			member.CredentialID = cred.ID
			member.CredentialReason = cred.Reason
			if cred.State == p.CredentialStateIdentified {
				if pl, ok := plans[cred.ID]; ok {
					member.PlanID = pl.id
				}
			}
		}
		out.Members = append(out.Members, member)
	}
	return out
}
