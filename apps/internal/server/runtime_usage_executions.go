package server

// Issue #1197 wave 2: the bounded archived-executions read behind GET
// /api/usage/runtime?history=1. The Server never derives a selection: it
// reads back the #1194 records the producers archived — the Team launch's
// selection sidecar through its journal summary citation, and the Intake
// call's own selection field as its own source — and groups the records of
// ONE launch lineage into one execution using the producers' own identity
// fields (session, member, delegation, launch, instance). Attempt differs
// inside one lineage: a switch-induced retry is one execution's later
// attempt, never a second execution and never a second switch. A reused
// session (new instance or new launch number) and a separate delegation
// are separate executions, by proven identity rather than by name.
//
// Bounds: the team side reads the newest journal summary events through the
// existing indexed log query (Limit), the intake side reads its own
// existing archive path, and the merged executions are capped to the most
// recent ones; the cap and the truncation are stated on the executions
// source itself. A plain live refresh never calls any of this.

import (
	"context"
	"sort"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// The executions bounds, stated on the response when truncation happened.
// The journal-event bound keeps the indexed read from walking deep history;
// the execution bound caps the served result to the most recent launches.
const (
	// RuntimeExecutionBound caps the served executions to the most recent.
	RuntimeExecutionBound = 50
	// runtimeJournalEventBound caps the newest journal summary events the
	// indexed read considers per history refresh.
	runtimeJournalEventBound = 400
)

// runtimePlanRef is one confirmed #1196 plan citation behind a credential.
type runtimePlanRef struct{ id, name string }

// runtimePlanIndex maps every credential a confirmed plan contains to that
// plan. Unconfirmed groups are projections of current reports, not proven
// membership: they cite nothing here.
func (s *Server) runtimePlanIndex() (map[string]runtimePlanRef, error) {
	view, err := s.ModelQuotaPlans()
	if err != nil {
		return nil, err
	}
	out := make(map[string]runtimePlanRef)
	for _, pl := range view.Plans {
		if pl.Status != ModelQuotaPlanStatusConfirmed {
			continue
		}
		for _, m := range pl.Members {
			out[m.CredentialID] = runtimePlanRef{id: pl.ID, name: pl.Name}
		}
	}
	return out, nil
}

// runtimeExecKey is one launch lineage: the producers' own identity fields
// of a JournalUsageLaunch minus the attempt ordinal. Records that differ in
// any of these never share an execution — that difference is exactly a
// reused session, a switch-induced new lineage or a separate delegation,
// and only the evidence itself decides.
type runtimeExecKey struct {
	source, project, issue, session, member, instance string
	delegation, launch                                int
}

func runtimeExecKeyOf(sel p.CredentialSelection) runtimeExecKey {
	return runtimeExecKey{
		source:     sel.Source,
		project:    sel.Project,
		issue:      sel.Issue,
		session:    sel.Launch.Session,
		member:     sel.Launch.Member,
		instance:   sel.Launch.Instance,
		delegation: sel.Launch.Delegation,
		launch:     sel.Launch.Launch,
	}
}

// runtimeMemberCred is one member's last archived credential fact with the
// provenance that decides "last": the record's own time and attempt.
type runtimeMemberCred struct {
	ref     p.CredentialRef
	recency int64
	attempt int
}

// collectRuntimeExecutions reads the bounded recent execution evidence.
// memberCreds maps "project\x00issue\x00member" to the member's LAST
// archived team selection credential — the same proven project/issue/
// member, last fact wins, never merged with the live snapshot. A failed
// team query fails the executions source (returned error); per-scope read
// failures become bounded gaps and every readable execution survives.
func (s *Server) collectRuntimeExecutions(ctx context.Context, plans map[string]runtimePlanRef) (execs []p.UsageRuntimeExecution, memberCreds map[string]p.CredentialRef, truncated bool, gaps []p.LogGap, err error) {
	execs = []p.UsageRuntimeExecution{}
	creds := map[string]runtimeMemberCred{}
	// Team side: the newest journal summaries through the indexed query.
	es, qerr := s.LogsQuery(ctx, p.LogQuery{Kind: p.JournalKind, Limit: runtimeJournalEventBound})
	if qerr != nil {
		return execs, memberCreds, false, gaps, qerr
	}
	type scopeKey struct{ project, issue string }
	groups := map[scopeKey][]p.Event{}
	order := []scopeKey{}
	for i := range es {
		e := es[i]
		if e.Project == "" || e.Issue == "" {
			continue
		}
		k := scopeKey{e.Project, e.Issue}
		if _, seen := groups[k]; !seen {
			order = append(order, k)
		}
		groups[k] = append(groups[k], e)
	}
	byKey := map[runtimeExecKey][]p.CredentialSelection{}
	for _, k := range order {
		_, launches, g := s.readTeamLaunches(ctx, groups[k], k.project, k.issue, true)
		gaps = append(gaps, g...)
		for i := range launches {
			if l := launches[i]; l.sel != nil {
				runtimeAddSelection(byKey, creds, *l.sel)
			}
		}
	}
	// Intake side: its own existing archive path, its own source label.
	_, isels, ig := s.collectIntakeUsage(ctx, true)
	gaps = append(gaps, ig...)
	for i := range isels {
		runtimeAddSelection(byKey, creds, isels[i].sel)
	}
	// One execution per lineage; attempts in time order, final selection
	// last. Executions newest first, undated last; capped to the bound.
	for _, attempts := range byKey {
		runtimeSortAttempts(attempts)
		final := attempts[len(attempts)-1]
		e := p.UsageRuntimeExecution{Selection: final, Attempts: attempts}
		if final.Credential.State == p.CredentialStateIdentified {
			if pl, ok := plans[final.Credential.ID]; ok {
				e.PlanID, e.PlanName = pl.id, pl.name
			}
		}
		e.FailureClass = runtimeFailureClass(final, attempts)
		execs = append(execs, e)
	}
	sort.SliceStable(execs, func(a, b int) bool {
		return runtimeRecency(execs[a].Selection.OccurredAt) > runtimeRecency(execs[b].Selection.OccurredAt)
	})
	if len(execs) > RuntimeExecutionBound {
		execs = execs[:RuntimeExecutionBound]
		truncated = true
	}
	memberCreds = map[string]p.CredentialRef{}
	for ck, c := range creds {
		memberCreds[ck] = c.ref
	}
	return execs, memberCreds, truncated, gaps, nil
}

// runtimeAddSelection files one archived selection record under its launch
// lineage and, for team records, refreshes the member's last known
// credential fact: the record's own time decides, an exact tie breaks on
// the attempt ordinal, and an unparsable stamp never beats a dated one.
func runtimeAddSelection(byKey map[runtimeExecKey][]p.CredentialSelection, creds map[string]runtimeMemberCred, sel p.CredentialSelection) {
	k := runtimeExecKeyOf(sel)
	byKey[k] = append(byKey[k], sel)
	if sel.Source != p.CredentialSourceTeam {
		return
	}
	ck := sel.Project + "\x00" + sel.Issue + "\x00" + sel.Launch.Member
	cur := runtimeMemberCred{ref: sel.Credential, recency: runtimeRecency(sel.OccurredAt), attempt: sel.Launch.Attempt}
	if prev, ok := creds[ck]; ok && runtimeCredOlder(cur, prev) {
		return
	}
	creds[ck] = cur
}

// runtimeCredOlder reports whether cur is older than prev.
func runtimeCredOlder(cur, prev runtimeMemberCred) bool {
	if cur.recency != prev.recency {
		return cur.recency < prev.recency
	}
	return cur.attempt <= prev.attempt
}

// runtimeRecency ranks an RFC 3339 stamp for newest-first ordering; an
// undated record sorts last, never invented into a time.
func runtimeRecency(stamp string) int64 {
	if stamp == "" {
		return -1
	}
	if t, err := time.Parse(time.RFC3339, stamp); err == nil {
		return t.UnixNano()
	}
	return -1
}

// runtimeSortAttempts orders one execution's attempt records in time order
// (undated and unparsable stamps keep the archive's own attempt order).
func runtimeSortAttempts(attempts []p.CredentialSelection) {
	sort.SliceStable(attempts, func(a, b int) bool {
		ra, rb := runtimeRecency(attempts[a].OccurredAt), runtimeRecency(attempts[b].OccurredAt)
		if ra != rb {
			return ra < rb
		}
		return attempts[a].Launch.Attempt < attempts[b].Launch.Attempt
	})
}

// runtimeFailureClass names the failure the records' OWN evidence states.
// The newest recorded cause wins: the final attempt's switch cause, then
// its skipped causes, then the earlier attempts' in reverse order. A
// cooldown-skip final states cooldown; a terminal failure whose cause the
// archive never classified states the generic error — and a record with no
// failure evidence at all (unknown outcome, unreported or confirmed
// consumption) states no class: missing evidence is never inferred as
// normal.
func runtimeFailureClass(final p.CredentialSelection, attempts []p.CredentialSelection) string {
	if final.Kind == p.CredentialSelectionCooldownSkip {
		return p.UsageRuntimeFailureCooldownSkipped
	}
	reasons := make([]string, 0, len(attempts)*2)
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		if a.SwitchReason != "" {
			reasons = append(reasons, a.SwitchReason)
		}
		for _, sk := range a.Skipped {
			reasons = append(reasons, sk.Reason)
		}
	}
	for _, r := range reasons {
		if c := runtimeCauseClass(r); c != "" {
			return c
		}
	}
	if final.Outcome == p.CredentialOutcomeFailed {
		return p.UsageRuntimeFailureError
	}
	return ""
}

// runtimeCauseClass classifies one bounded, redacted cause string. A 429
// stays a rate-limit verdict and never becomes a quota one; a cause the
// evidence does not classify stays unclassified — the caller decides
// whether the record is a failure at all.
func runtimeCauseClass(reason string) string {
	s := strings.ToLower(reason)
	switch {
	case containsAnySub(s, "rate_limit", "rate limit", "429"):
		return p.UsageRuntimeFailureRateLimited
	case containsAnySub(s, "quota", "billing", "insufficient"):
		return p.UsageRuntimeFailureQuotaExhausted
	case containsAnySub(s, "auth", "401", "403", "unauthorized", "api key"):
		return p.UsageRuntimeFailureAuth
	case containsAnySub(s, "timeout", "timed out", "deadline"):
		return p.UsageRuntimeFailureTimeout
	}
	return ""
}

func containsAnySub(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
