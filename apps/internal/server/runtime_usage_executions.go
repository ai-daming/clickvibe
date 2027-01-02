package server

// Issue #1197 wave 2: the bounded archived-executions read behind GET
// /api/usage/runtime?history=1. The Server never derives a selection: it
// reads back the #1194 records the producers archived — the Team launch's
// selection sidecar through its journal summary citation, and the Intake
// call's own selection field as its own source — and groups the records of
// ONE model call into one execution using the producers' own evidence.
//
// One execution is one launch lineage. The producers mark it themselves:
// a Team round's fallback candidates carry the round's own non-sensitive
// call marker (CredentialSelection.CallID) on every attempt, so the same
// model call's launches — adjacent launch numbers, incrementing attempt
// ordinals — stay one execution by direct evidence. Records without the
// marker (old archives) merge only under the conservative legacy rule:
// the same proven identity (session, member, delegation, instance,
// device, record context) plus a strictly incrementing attempt next to a
// failure-switch record. Anything else — a reused session, a new
// instance, a separate delegation, another record context — is a separate
// execution, by proven identity rather than by name or by time.
//
// A failed team query never suppresses the independent Intake source: the
// failed read is recorded as a bounded gap and every readable Intake
// execution survives; per-scope read failures become bounded gaps too.
//
// Bounds: the team side reads the newest journal summary events through
// the existing indexed log query (Limit), the intake side reads its own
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

// runtimeExecKey is one proven execution identity: the producers' own
// identity fields of a JournalUsageLaunch plus the record's outer locator
// (device, record channel/conversation/key). The launch and attempt
// ordinals stay out — they differ between the fallback launches of one
// model call — but everything else that differs makes a different
// execution: a reused session, a new run instance, a separate delegation,
// another Runner device or another record context never share an
// execution.
type runtimeExecKey struct {
	source, project, issue, session, member, instance    string
	delegation                                           int
	device, recordChannel, recordConversation, recordKey string
}

func runtimeExecKeyOf(sel p.CredentialSelection) runtimeExecKey {
	return runtimeExecKey{
		source:             sel.Source,
		project:            sel.Project,
		issue:              sel.Issue,
		session:            sel.Launch.Session,
		member:             sel.Launch.Member,
		instance:           sel.Launch.Instance,
		delegation:         sel.Launch.Delegation,
		device:             sel.Device,
		recordChannel:      sel.RecordChannel,
		recordConversation: sel.RecordConversation,
		recordKey:          sel.RecordKey,
	}
}

// runtimeAttempt is one archived selection record with its own launch
// summary when the team source proved one — the summary's terminal
// Outcome/Cause classify the execution's end without new collection.
type runtimeAttempt struct {
	sel p.CredentialSelection
	sum *p.JournalSummary
}

// runtimeMemberCred is one member's last archived credential fact with the
// provenance that decides "last": the record's own time and attempt, plus
// the record itself for the live join's run evidence.
type runtimeMemberCred struct {
	ref     p.CredentialRef
	recency int64
	attempt int
	sel     p.CredentialSelection
}

// collectRuntimeExecutions reads the bounded recent execution evidence.
// memberCreds maps "project\x00issue\x00member" to the member's LAST
// archived team selection credential — the same proven project/issue/
// member, last fact wins, never merged with the live snapshot. A failed
// team query is a bounded gap and the independent Intake source still
// contributes; per-scope read failures become bounded gaps and every
// readable execution survives.
func (s *Server) collectRuntimeExecutions(ctx context.Context, plans map[string]runtimePlanRef) (execs []p.UsageRuntimeExecution, memberCreds map[string]p.CredentialRef, memberSels map[string]p.CredentialSelection, truncated bool, gaps []p.LogGap, err error) {
	execs = []p.UsageRuntimeExecution{}
	creds := map[string]runtimeMemberCred{}
	// Team side: the newest journal summaries through the indexed query.
	// A failed query is this source's own bounded gap: the Intake side is
	// an independent read and never loses its data to it.
	es, qerr := s.LogsQuery(ctx, p.LogQuery{Kind: p.JournalKind, Limit: runtimeJournalEventBound})
	if qerr != nil {
		gaps = append(gaps, p.LogGap{Scope: "journal:query", Reason: Safe(qerr)})
		execs, memberCreds, memberSels = []p.UsageRuntimeExecution{}, map[string]p.CredentialRef{}, map[string]p.CredentialSelection{}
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
	byKey := map[runtimeExecKey][]runtimeAttempt{}
	for _, k := range order {
		_, launches, g := s.readTeamLaunches(ctx, groups[k], k.project, k.issue, true)
		gaps = append(gaps, g...)
		for i := range launches {
			l := launches[i]
			if l.sel == nil {
				continue
			}
			sum := l.sum
			runtimeAddSelection(byKey, creds, *l.sel, &sum)
		}
	}
	// Intake side: its own existing archive path, its own source label.
	_, isels, ig := s.collectIntakeUsage(ctx, true)
	gaps = append(gaps, ig...)
	for i := range isels {
		runtimeAddSelection(byKey, creds, isels[i].sel, nil)
	}
	// One execution per proven model call; attempts in time order, final
	// selection last. Executions newest first, undated last; capped to the
	// bound.
	for _, attempts := range byKey {
		runtimeSortAttempts(attempts)
		for _, group := range runtimeGroupLineage(attempts) {
			final := group[len(group)-1]
			e := p.UsageRuntimeExecution{Selection: final.sel, Attempts: selOnly(group)}
			if final.sum != nil {
				e.EndOutcome, e.EndCause = final.sum.Outcome, final.sum.Cause
			}
			if final.sel.Credential.State == p.CredentialStateIdentified {
				if pl, ok := plans[final.sel.Credential.ID]; ok {
					e.PlanID, e.PlanName = pl.id, pl.name
				}
			}
			e.FailureClass = runtimeFailureClass(final, group)
			execs = append(execs, e)
		}
	}
	sort.SliceStable(execs, func(a, b int) bool {
		return runtimeRecency(execs[a].Selection.OccurredAt) > runtimeRecency(execs[b].Selection.OccurredAt)
	})
	if len(execs) > RuntimeExecutionBound {
		execs = execs[:RuntimeExecutionBound]
		truncated = true
	}
	memberCreds = map[string]p.CredentialRef{}
	memberSels = map[string]p.CredentialSelection{}
	for ck, c := range creds {
		memberCreds[ck] = c.ref
		memberSels[ck] = c.sel
	}
	return execs, memberCreds, memberSels, truncated, gaps, nil
}

// selOnly strips the summaries back off a grouped lineage for the wire.
func selOnly(group []runtimeAttempt) []p.CredentialSelection {
	out := make([]p.CredentialSelection, 0, len(group))
	for i := range group {
		out = append(out, group[i].sel)
	}
	return out
}

// runtimeGroupLineage splits one identity's time-ordered attempts into the
// executions the producers' own evidence proves. The call marker is the
// direct anchor: records marked as the same model call stay together, and
// two different non-empty markers never merge. Unmarked records (old
// archives) merge only under the conservative legacy rule — a strictly
// incrementing attempt whose record carries failure-switch evidence, at
// the same or a later launch number. A restart (attempt 1 again, or a
// fallback record with no switch evidence) always starts a new execution;
// a missing archive or a new run instance never crosses one.
func runtimeGroupLineage(attempts []runtimeAttempt) [][]runtimeAttempt {
	var groups [][]runtimeAttempt
	for _, a := range attempts {
		if n := len(groups); n > 0 && runtimeSameCall(groups[n-1], a) {
			groups[n-1] = append(groups[n-1], a)
			continue
		}
		groups = append(groups, []runtimeAttempt{a})
	}
	return groups
}

// runtimeSameCall reports whether next provably continues prev's model
// call: a matching non-empty call marker on both records, or — only when
// at least one record has no marker — the conservative legacy evidence of
// one fallback step (attempt ordinal +1, same or later launch, and the
// next record's own failure-switch evidence).
func runtimeSameCall(prev []runtimeAttempt, next runtimeAttempt) bool {
	last := prev[len(prev)-1]
	if prev[0].sel.CallID != "" && next.sel.CallID != "" {
		return prev[0].sel.CallID == next.sel.CallID
	}
	return next.sel.Launch.Attempt == last.sel.Launch.Attempt+1 &&
		next.sel.Launch.Launch >= last.sel.Launch.Launch &&
		(next.sel.SwitchReason != "" || next.sel.PreviousProvider != "" ||
			next.sel.PreviousModel != "" || next.sel.Kind == p.CredentialSelectionFailureSwitch)
}

// runtimeAddSelection files one archived selection record under its proven
// identity and, for team records, refreshes the member's last known
// credential fact: the record's own time decides, an exact tie breaks on
// the attempt ordinal, and an unparsable stamp never beats a dated one.
func runtimeAddSelection(byKey map[runtimeExecKey][]runtimeAttempt, creds map[string]runtimeMemberCred, sel p.CredentialSelection, sum *p.JournalSummary) {
	k := runtimeExecKeyOf(sel)
	byKey[k] = append(byKey[k], runtimeAttempt{sel: sel, sum: sum})
	if sel.Source != p.CredentialSourceTeam {
		return
	}
	ck := sel.Project + "\x00" + sel.Issue + "\x00" + sel.Launch.Member
	cur := runtimeMemberCred{ref: sel.Credential, recency: runtimeRecency(sel.OccurredAt), attempt: sel.Launch.Attempt, sel: sel}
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

// runtimeSortAttempts orders one identity's attempt records in time order
// (undated and unparsable stamps keep the archive's own attempt order).
func runtimeSortAttempts(attempts []runtimeAttempt) {
	sort.SliceStable(attempts, func(a, b int) bool {
		ra, rb := runtimeRecency(attempts[a].sel.OccurredAt), runtimeRecency(attempts[b].sel.OccurredAt)
		if ra != rb {
			return ra < rb
		}
		return attempts[a].sel.Launch.Attempt < attempts[b].sel.Launch.Attempt
	})
}

// runtimeFailureClass names the failure the records' OWN evidence states.
// The terminal verdict comes first: the final attempt's launch summary —
// the same launch the final selection belongs to — records how that
// launch actually ended, so a first launch with no backup and an explicit
// timeout reads timeout, and a primary 429 whose backup ended in a
// timeout reads timeout, never the primary's cause. The primary's switch
// reason stays on its own attempt record for the trace-back. Only when
// the terminal summary classifies nothing does the evidence scan decide:
// the newest recorded switch/skip cause, then a failed outcome — and a
// record with no failure evidence at all (unknown outcome, unreported or
// confirmed consumption) states no class: missing evidence is never
// inferred as normal.
func runtimeFailureClass(final runtimeAttempt, attempts []runtimeAttempt) string {
	if final.sel.Kind == p.CredentialSelectionCooldownSkip {
		return p.UsageRuntimeFailureCooldownSkipped
	}
	if final.sum != nil {
		if c := runtimeCauseClass(final.sum.Cause); c != "" {
			return c
		}
		if c := runtimeEndOutcomeClass(final.sum.Outcome); c != "" {
			return c
		}
	}
	reasons := make([]string, 0, len(attempts)*2)
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i].sel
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
	if final.sel.Outcome == p.CredentialOutcomeFailed {
		return p.UsageRuntimeFailureError
	}
	return ""
}

// runtimeEndOutcomeClass maps a launch summary's recorded end outcome to a
// failure class. Only the outcomes that name the failure themselves map:
// ok and failover are not terminal failures, and an outcome the evidence
// does not classify stays unclassified for the caller's scan.
func runtimeEndOutcomeClass(outcome string) string {
	switch outcome {
	case "timeout", "watchdog":
		return p.UsageRuntimeFailureTimeout
	case "error":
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
