package server

// Team-detail runtime projection (issue #832). The collaboration display
// already projects the issue's actual member instances from the archived
// team events; this file folds the shared runtime skeleton into the same
// response: the provable first start and run rounds (projectRuntimeStarts),
// each actual member's cumulative archived launch time, deduplicated
// reported usage and newest provable model, and the issue's usage read.
//
// Reuse rules, no new sources: member time accumulates only the archived
// journal launch spans (deduplicated by launch identity, so a retransmitted
// launch never doubles), usage aggregates the same deduplicated entries
// teamUsageFromEvents returns for the issue list, and a member's "current"
// model is stated only by the live snapshot bound to the active run and to
// that member — otherwise the newest reported model is shown as
// last-reported, never as current. A member the collaboration projection
// lacks but a CLI launch proves (journal-only) still gets its runtime
// facts. The live snapshot's member elapsed_seconds stays the current
// round's separate fact (report.Snapshot) and is never folded into
// cumulative seconds; a member with no provable facts stays honestly
// absent, a launch with unprovable time stays a stated gap, and a partial
// usage read stays visible as gaps — missing is never a zero.

import (
	"context"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// collaborationUsageDetailLimit bounds the drill-down details the team
// detail carries. The per-request provenance (record event, digest and
// original) stays attached to every served detail; the full, unbounded
// drill remains /api/usage, whose record locators these facts cite.
const collaborationUsageDetailLimit = 200

// collaborationRuntime assembles the issue's RuntimeReport from records
// that already exist. es must already be scoped to the project+issue (the
// caller's read; a failed read answers one error upstream, so no archive
// gaps exist at this point). d and l may be nil; snapshot must be the live
// lease's attached observation (nil when nothing runs — a stale snapshot
// never proves a current model). members are the collaboration projection's
// actual member instances, keyed by (session, member id).
func (s *Server) collaborationRuntime(ctx context.Context, es []p.Event, project, issue string, d *decision, l *lease, snapshot *p.TeamSnapshot, members []collabMember, now time.Time) *p.RuntimeReport {
	// The same deduplicated entries and launch summaries the issue list
	// reads — one request never counts twice, a retransmitted launch
	// collapses once, and unread originals become bounded gaps.
	entries, launches, gaps := s.teamUsageFromEvents(ctx, es, project, issue)
	active := ""
	if l != nil && !l.Released && now.Before(l.Until) {
		active = p.RunSession(l.Job.Claim)
	}
	report := projectRuntimeStarts(es, d, l, nil, now)
	facts, runtimeGaps := collaborationMemberFacts(members, launches, entries, gaps, snapshot, active)
	report.Members = facts
	report.Gaps = append(report.Gaps, runtimeGaps...)
	uq := p.UsageQuery{Project: project, Issue: issue, Limit: collaborationUsageDetailLimit}
	report.Usage = new(p.UsageReport)
	*report.Usage = buildUsageReport(entries, gaps, uq, s.now().UTC().Format(time.RFC3339Nano))
	return &report
}

// collaborationMemberFacts projects each member instance's cumulative
// facts, from the collaboration members plus any (session, member) a
// deduplicated launch proves that the collaboration projection lacks (a
// CLI archive with Session+Member but no profile events is still a runtime
// member). Members the archive proves nothing about keep their identity
// with no invented numbers: Seconds nil, Usage nil, LatestModel nil —
// absence, never zero. A launch whose start or end is unprovable contributes
// no time but stays a stated Runtime gap.
func collaborationMemberFacts(members []collabMember, launches []launchRef, entries []usageEntry, gaps []p.LogGap, snapshot *p.TeamSnapshot, active string) ([]p.MemberFacts, []p.LogGap) {
	if len(members) == 0 && len(launches) == 0 {
		return nil, nil
	}
	type memberKey struct{ session, id string }
	// Group the deduplicated launch spans and each member's gap scopes by
	// (session, member id) — the same key the collaboration projection
	// uses, so same-named members of different runs never share time.
	type memberRef struct {
		key  memberKey
		role string
	}
	refs := make([]memberRef, 0, len(members)+len(launches))
	seen := map[memberKey]bool{}
	for _, m := range members {
		k := memberKey{m.Session, m.ID}
		refs = append(refs, memberRef{k, m.Role})
		seen[k] = true
	}
	spans := map[memberKey][][2]time.Time{}
	scopes := map[memberKey]map[string]bool{}
	byEvent := map[string]string{} // journal summary event ID → owning run instance
	var timeGaps []p.LogGap
	for _, l := range launches {
		k := memberKey{l.sum.Session, l.sum.Member}
		if k.session != "" && k.id != "" && !seen[k] {
			refs = append(refs, memberRef{k, l.sum.Role})
			seen[k] = true
		}
		start, end := collaborationStamp(l.sum.StartedAt), collaborationStamp(l.sum.EndedAt)
		if !start.IsZero() && end.After(start) {
			spans[k] = append(spans[k], [2]time.Time{start, end})
		} else {
			// The span is unprovable: it contributes no time, and the
			// missing boundary stays a stated gap next to the proven ones.
			g := p.LogGap{Scope: "journal:" + launchIdentity(l.sum),
				Reason: "launch start or end unprovable; its span contributes no time"}
			if !start.IsZero() {
				g.From = start.UTC().Format(time.RFC3339Nano)
			}
			if !end.IsZero() {
				g.To = end.UTC().Format(time.RFC3339Nano)
			}
			timeGaps = append(timeGaps, g)
		}
		sc := scopes[k]
		if sc == nil {
			sc = map[string]bool{}
			scopes[k] = sc
		}
		sc["journal:"+launchIdentity(l.sum)] = true
		sc["journal:"+l.eventID] = true
		if l.eventID != "" && l.sum.Instance != "" {
			byEvent[l.eventID] = l.sum.Instance
		}
	}
	out := make([]p.MemberFacts, 0, len(refs))
	for _, r := range refs {
		k := r.key
		f := p.MemberFacts{Session: k.session, ID: k.id, Role: r.role}
		// Cumulative actually-executing time over this member's own
		// archived launches: the spans accumulate first and convert to
		// seconds once, so several short calls never lose their remainder
		// per span. The live snapshot's elapsed_seconds stays the current
		// round's separate fact and never folds in here.
		if ss := spans[k]; len(ss) > 0 {
			total := time.Duration(0)
			for _, sp := range ss {
				total += sp[1].Sub(sp[0])
			}
			if total > 0 {
				seconds := int(total / time.Second)
				f.Seconds = &seconds
			}
		}
		if kept, matched := collaborationMemberUsage(entries, gaps, scopes[k], k); matched > 0 {
			f.Usage = new(p.UsageSummary)
			*f.Usage = kept
		}
		f.LatestModel = collaborationLatestModel(entries, k.session, k.id, snapshot, active, byEvent)
		out = append(out, f)
	}
	return out, timeGaps
}

// collaborationMemberUsage folds the member's own deduplicated entries into
// one compact summary and returns the gaps that hit this member's launches.
// matched counts the member's own archived request facts (reported,
// true-zero and bounded missing alike): zero means the usage read proved no
// archived request for this member — absence, not a zero row.
func collaborationMemberUsage(entries []usageEntry, gaps []p.LogGap, scopes map[string]bool, k struct{ session, id string }) (p.UsageSummary, int) {
	keep := func(d p.UsageDetail) bool {
		return d.RecordChannel == "team" && d.RecordKey == k.session && d.Agent == k.id
	}
	matched := 0
	for i := range entries {
		if keep(entries[i].UsageDetail) {
			matched++
		}
	}
	if matched == 0 {
		return p.UsageSummary{}, 0
	}
	var mg []p.LogGap
	for _, g := range gaps {
		if scopes[g.Scope] {
			mg = append(mg, g)
		}
	}
	return usageSummaryFor(entries, mg, keep), matched
}

// collaborationLatestModel resolves one member's newest provable model. The
// live snapshot attached to the lease that holds the issue is the only
// source that may read as current — and only when the snapshot names a
// non-empty session bound to the active run and to this member's own run
// and member id, with no explicit idle/stopped/queued state. A re-lease's
// leftover old-session snapshot never marks an earlier run's member
// current. Otherwise the newest archived reported model stands as
// last-reported; with neither, there is no model fact at all, never a guess.
func collaborationLatestModel(entries []usageEntry, session, id string, snapshot *p.TeamSnapshot, active string, byEvent map[string]string) *p.LatestModel {
	if snapshot != nil && active != "" && snapshot.Session == active && snapshot.Session == session {
		for _, ms := range snapshot.Members {
			if ms.ID != id || ms.Model == "" {
				continue
			}
			switch ms.State {
			case "idle", "stopped", "queued":
				continue // an explicitly not-working member proves no live model
			}
			return &p.LatestModel{
				Model: ms.Model, Provider: ms.Provider,
				Source: p.ModelSourceSnapshot, Session: snapshot.Session, Instance: snapshot.Instance,
			}
		}
	}
	var best *p.UsageDetail
	var bestAt time.Time
	for i := range entries {
		e := &entries[i]
		if e.RecordChannel != "team" || e.RecordKey != session || e.Agent != id || e.Fact.Model == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, e.Fact.OccurredAt)
		if err != nil {
			continue // an unprovable instant cannot order model facts
		}
		if best == nil || at.After(bestAt) {
			best, bestAt = &e.UsageDetail, at
		}
	}
	if best == nil {
		return nil
	}
	lm := &p.LatestModel{
		Model: best.Fact.Model, Provider: best.Fact.Provider,
		Source: p.ModelSourceReported, OccurredAt: best.Fact.OccurredAt, Session: best.RecordKey,
	}
	// The digest two launches can share proves nothing about the run; the
	// entry's own journal event ties this fact to one launch, hence one
	// instance.
	if inst := byEvent[best.RecordEventID]; inst != "" {
		lm.Instance = inst
	}
	return lm
}

// collaborationStamp parses an archived RFC 3339 instant, or zero when the
// record proves no usable time.
func collaborationStamp(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}
