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
// and — when the history read proved one AND the archived record provably
// belongs to this very run (same session, instance and Runner) — its last
// archived credential fact. A member's roster ID is a per-run label, never
// an identity: the identity tier resolves only through the snapshot's own
// public logical identity (the frozen specialist definition ID); a member
// without that evidence gets the proven project/runner scope default, and
// unknown stays unknown, never guessed from a member name.
func (s *Server) runtimeTeamView(tv teamView, memberCreds map[string]p.CredentialRef, memberSels map[string]p.CredentialSelection, plans map[string]runtimePlanRef) p.UsageRuntimeTeam {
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
		// to the most specific contributing tier. The identity tier needs
		// the snapshot's explicit identity evidence; a member name is never
		// an identity. Without that evidence the project/runner scope
		// default still resolves — a CURRENT fact, never back-dated onto an
		// older launch's record.
		if model, _, tier, err := s.memberEffectiveModel(tv.Project, tv.RunnerID, m.Identity); err == nil && model != nil {
			member.Default = model.Model
			member.DefaultTier = tier
		}
		// Last archived credential fact, only when the archived record
		// provably belongs to THIS run: same project/issue, same session,
		// same instance and — when the record names a device — the same
		// Runner. An old run's or another Runner's same-named member never
		// fills this run's live member.
		if cred, ok := memberCreds[tv.Project+"\x00"+tv.Issue+"\x00"+m.ID]; ok && runtimeMemberRunProven(tv, m, memberSels[tv.Project+"\x00"+tv.Issue+"\x00"+m.ID]) {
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

// memberEffectiveModel resolves one snapshot member's current-config
// default: with explicit identity evidence through the identity fold,
// without it through the project/runner scope fold only.
func (s *Server) memberEffectiveModel(project, runner, identity string) (*p.IdentityModel, string, string, error) {
	if identity != "" {
		if model, scope, tier, err := s.effectiveModelTiered(project, runner, identity); err == nil && model != nil {
			return model, scope, tier, nil
		}
	}
	return s.effectiveScopeModel(project, runner)
}

// runtimeMemberRunProven reports whether the member's last archived team
// credential record provably belongs to the live team's run: the record
// must carry this run's session and instance, and its device — when
// recorded — must be this team's Runner. A fact without that positive
// evidence joins nothing: an old run or another Runner's same-named member
// is never presented as this member's credential.
func runtimeMemberRunProven(tv teamView, m p.MemberSnapshot, sel p.CredentialSelection) bool {
	snap := tv.Snapshot
	if snap == nil || snap.Session == "" || sel.Source != p.CredentialSourceTeam {
		return false
	}
	if sel.Project != tv.Project || sel.Issue != tv.Issue || sel.Launch.Member != m.ID {
		return false
	}
	if sel.Launch.Session != snap.Session || sel.Launch.Instance == "" || sel.Launch.Instance != snap.Instance {
		return false
	}
	if sel.Device != "" && tv.RunnerID != "" && sel.Device != tv.RunnerID {
		return false
	}
	return true
}
