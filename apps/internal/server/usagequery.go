package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// Usage query (#645) -------------------------------------------------------
//
// The Server aggregates the per-request usage facts Team and Intake already
// archive inside their existing records — no separate usage store, no new
// writer. Intake facts live on protocol.IntakeCall.Facts inside the intake
// archive; Team facts plug into the same collector once their boundary is
// confirmed. Everything downstream — deduplication, day bucketing, sums —
// speaks usage.Fact, so the aggregate can always be drilled back to the
// archived record and the original bytes its fact cites.

// usageEntry is one request fact plus the outer context it was archived
// under. Dimensions the source cannot prove stay empty.
//
// The credential-attribution fields (#1194) are computed before any
// filtering: sel is the record's own launch/call selection (team journal
// sidecar or Intake call field), cite the citation it is served under
// (the record's ID, else the archived original's digest), and
// attrState/attrReason the per-request known/unknown verdict. They stay
// private to the collector; the exported UsageDetail sidecar fields are
// materialized only for admin callers.
type usageEntry struct {
	p.UsageDetail
	sel        *p.CredentialSelection
	cite       string
	attrState  string
	attrReason string
}

// launchRef is one launch identity and the archived originals it cites.
type launchRef struct {
	digest   string
	evidence string
	// selectionDigest cites the launch's credential-selection sidecar
	// original (#1194, protocol.CredentialSelectionName) when the summary
	// lists one; sel is the validated record read back from that original.
	selectionDigest string
	sel             *p.CredentialSelection
	eventID         string
	sum             p.JournalSummary
	project, issue  string
}

// collectUsage gathers every archived usage entry from both sources, plus
// the distinct credential-selection records they cite (#1194). withSel is
// the admin flag: selection records are admin-private evidence, so only an
// admin query reads their bytes at all — an ordinary read never opens a
// selection original and never emits a selection-shaped gap, so the mere
// existence of a private record stays undisclosed.
// Per-scope read failures become bounded gaps — a scope that cannot be
// read is reported, never silently served as zero.
func (s *Server) collectUsage(ctx context.Context, withSel bool) ([]usageEntry, []credentialSelRef, []p.LogGap) {
	var out []usageEntry
	var sels []credentialSelRef
	var gaps []p.LogGap
	intake, isels, ig := s.collectIntakeUsage(ctx, withSel)
	team, tsels, tg := s.collectTeamUsage(ctx, withSel)
	out = append(out, intake...)
	out = append(out, team...)
	sels = append(sels, isels...)
	sels = append(sels, tsels...)
	gaps = append(gaps, ig...)
	gaps = append(gaps, tg...)
	return out, sels, gaps
}

// collectIntakeUsage gathers the archived Intake per-request facts. The
// call's credential-selection field is admin-private evidence: withSel
// false (an ordinary read) never validates, attaches or reports it, so the
// record stays unread and its presence undisclosed.
func (s *Server) collectIntakeUsage(ctx context.Context, withSel bool) ([]usageEntry, []credentialSelRef, []p.LogGap) {
	var out []usageEntry
	var sels []credentialSelRef
	var gaps []p.LogGap
	convs := filepath.Join(s.root, intakeArchiveRoot, "conversations")
	names, err := os.ReadDir(convs)
	if err != nil {
		if !os.IsNotExist(err) {
			gaps = append(gaps, p.LogGap{Scope: "intake_archive/conversations", Reason: Safe(err)})
		}
		return out, sels, gaps
	}
	for _, name := range names {
		if !name.IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return out, sels, gaps
		}
		rows, err := entries[p.IntakeRecord](filepath.Join(convs, name.Name()))
		if err != nil {
			gaps = append(gaps, p.LogGap{Scope: "intake:" + name.Name(), Reason: Safe(err)})
			continue
		}
		// One malformed record fails its conversation only, as a gap: the
		// rest of the archive stays queryable and the gap names the scope.
		scope := p.IntakeScope{}
		saw := false
		bad := false
		for i := range rows {
			r := rows[i]
			if r.Scope.Channel == "" || r.Key == "" {
				bad = true
				break
			}
			if !saw {
				scope, saw = r.Scope, true
			} else if r.Scope != scope {
				bad = true
				break
			}
		}
		if bad {
			gaps = append(gaps, p.LogGap{Scope: "intake:" + name.Name(), Reason: "malformed archived intake record"})
			continue
		}
		for i := range rows {
			if rows[i].Call == nil {
				continue
			}
			if withSel && rows[i].Call.CredentialSelection != nil && !intakeSelectionScoped(rows[i].Call.CredentialSelection, rows[i]) {
				// One malformed or mis-scoped record fails its conversation
				// only; the record itself is never served.
				gaps = append(gaps, p.LogGap{Scope: "intake:" + name.Name(), Reason: "mis-scoped archived intake credential selection record"})
			}
			ents, sel := s.intakeUsageEntries(rows[i], withSel)
			out = append(out, ents...)
			if sel != nil {
				sels = append(sels, *sel)
			}
		}
	}
	return out, sels, gaps
}

// collectTeamUsage gathers the per-launch usage records Team archived as
// journal originals (#645): every JournalKind summary event that cites a
// usage.json file entry contributes that launch's facts, and a launch
// archived before the usage pass is recovered from the evidence.json
// original it cites. A retransmission
// of the same launch is one launch: events sharing the launch identity are
// deduplicated before any count, so a resend never repeats missing reports.
// withSel selects the admin-private collection
// of the launch credential-selection sidecars (#1194): see collectUsage.
func (s *Server) collectTeamUsage(ctx context.Context, withSel bool) ([]usageEntry, []credentialSelRef, []p.LogGap) {
	var out []usageEntry
	var sels []credentialSelRef
	var gaps []p.LogGap
	es, err := s.LogsQuery(ctx, p.LogQuery{Kind: p.JournalKind})
	if err != nil {
		gaps = append(gaps, p.LogGap{Scope: "journal", Reason: Safe(err)})
		return out, sels, gaps
	}
	// Each project issue's events go through the same underlying per-issue
	// reader the issue list uses (#832), grouped by the event's own archived
	// scope so cross-project issues with the same number stay separate. The
	// entries stay undeduplicated here: the aggregate query filters first
	// and deduplicates once across both sources, so a request re-reported
	// by another launch keeps the record its filter selects.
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
	for _, k := range order {
		entries, launches, g := s.readTeamLaunches(ctx, groups[k], k.project, k.issue, withSel)
		out = append(out, entries...)
		for i := range launches {
			if l := launches[i]; l.sel != nil {
				sels = append(sels, credentialSelRef{sel: *l.sel, cite: selectionCitation(l.sel, l.selectionDigest)})
			}
		}
		gaps = append(gaps, g...)
	}
	return out, sels, gaps
}

// decodeJournalUsage parses the current usage.json body.
func decodeJournalUsage(body []byte) (p.JournalUsage, error) {
	var ju p.JournalUsage
	err := json.Unmarshal(body, &ju)
	return ju, err
}

// readLaunchUsage opens one archived original by digest, decodes it with
// decode and appends its entries under the launch's outer context. Every
// read or decode failure becomes a gap naming the launch scope and the
// launch's own proven time range (unknown boundaries stay empty); the rest
// of the archive stays queryable.
func (s *Server) readLaunchUsage(ctx context.Context, l launchRef, out *[]usageEntry, gaps *[]p.LogGap, digest string, decode func([]byte) (p.JournalUsage, error), rel string) {
	// The id is the launch's stable identity (launchIdentity), shared with
	// the per-issue reader (#832).
	id := launchIdentity(l.sum)
	window := func() p.LogGap {
		return p.LogGap{Scope: "journal:" + id, From: l.sum.StartedAt, To: l.sum.EndedAt}
	}
	stream, err := s.OpenLogOriginal(ctx, p.LogOriginalRef{Project: l.project, Issue: l.issue, Digest: digest})
	if err != nil {
		g := window()
		g.Reason = Safe(err)
		*gaps = append(*gaps, g)
		return
	}
	body, err := io.ReadAll(stream.Body)
	stream.Body.Close()
	if err != nil {
		g := window()
		g.Reason = Safe(err)
		*gaps = append(*gaps, g)
		return
	}
	ju, err := decode(body)
	if err != nil {
		g := window()
		g.Reason = "unparseable launch usage record"
		*gaps = append(*gaps, g)
		return
	}
	entries := teamUsageEntries(l.sum, l.project, l.issue, ju, l.sel,
		selectionCitation(l.sel, l.selectionDigest))
	for i := range entries {
		entries[i].RecordEventID = l.eventID
		entries[i].RecordDigest = digest
		entries[i].RecordRel = rel
		entries[i].RecordAttempt = l.sum.Attempt
	}
	*out = append(*out, entries...)
}

// teamUsageEntries turns one launch's usage record into per-request entries
// under the launch's outer context. The bounded missing count becomes that
// many missing-report facts, dated by the launch's own timing; a launch
// that cannot prove its request count contributes no guessed count.
func teamUsageEntries(sum p.JournalSummary, project, issue string, ju p.JournalUsage, sel *p.CredentialSelection, cite string) []usageEntry {
	at := sum.StartedAt
	if at == "" {
		at = sum.EndedAt
	}
	var out []usageEntry
	for _, f := range ju.Facts {
		e := usageEntry{UsageDetail: p.UsageDetail{
			Project: project, Issue: issue, Channel: "team",
			Role: sum.Role, Agent: sum.Member, CLI: sum.CLI,
			RecordChannel: "team", RecordKey: sum.Session,
			RecordKind: p.JournalKind, CallKind: sum.Outcome,
			RecordTime: sum.EndedAt,
			Fact:       f,
		}}
		e.sel, e.cite = sel, cite
		out = append(out, e)
	}
	for i := 0; i < ju.Counts.Missing; i++ {
		e := usageEntry{UsageDetail: p.UsageDetail{
			Project: project, Issue: issue, Channel: "team",
			Role: sum.Role, Agent: sum.Member, CLI: sum.CLI,
			RecordChannel: "team", RecordKey: sum.Session,
			RecordKind: p.JournalKind, CallKind: sum.Outcome,
			RecordTime: sum.EndedAt,
			// No identity on purpose: an empty usage.Key can never be
			// merged away by guesswork, and the count itself is the only
			// provable fact about these requests.
			Fact: usage.Fact{OccurredAt: at},
		}}
		e.sel, e.cite = sel, cite
		out = append(out, e)
	}
	return out
}

// intakeUsageEntries turns one archived Intake call record into per-request
// entries, plus the call's own credential-selection record (#1194) when one
// is archived and correctly scoped. A selection is trusted only when its
// source is Intake and its own outer locator names exactly the archived
// record's scope (project, channel, conversation and record key): a record
// whose selection quotes another conversation, key or project never proves
// this call's credential choice. A call with per-request facts contributes
// them; an older call with only a provable request count contributes that
// many missing-report facts (existing records with no usage evidence count
// as missing, never as zero, and never stack on top of an already itemized
// call). A malformed or mis-scoped selection is reported by the caller as a
// gap and never served.
func (s *Server) intakeUsageEntries(r p.IntakeRecord, withSel bool) ([]usageEntry, *credentialSelRef) {
	call := r.Call
	var sel *p.CredentialSelection
	var cite string
	// The call's own selection field is admin-private evidence (#1194): an
	// ordinary read never attaches it, so no selection bytes influence the
	// public rows and no gap hints at the record's existence.
	if withSel && call.CredentialSelection != nil {
		cs := *call.CredentialSelection
		if cs.Validate() == nil && intakeSelectionScoped(&cs, r) {
			sel = &cs
			cite = selectionCitation(&cs, "")
		}
	}
	base := usageEntry{
		UsageDetail: p.UsageDetail{
			Project:            r.Scope.Project,
			Channel:            r.Scope.Channel,
			Role:               "intake",
			CLI:                call.CLI,
			RecordChannel:      r.Scope.Channel,
			RecordConversation: r.Scope.Conversation,
			RecordKey:          r.Key,
			RecordKind:         r.Kind,
			CallKind:           call.Kind,
			RecordTime:         r.Time,
			RecordAttempt:      call.Attempt,
			Issue:              call.Issue,
		},
	}
	base.sel, base.cite = sel, cite
	var out []usageEntry
	if len(call.Facts) > 0 {
		for _, f := range call.Facts {
			e := base
			e.Fact = f
			e.RecordDigest, e.RecordRel = intakeNativeOriginal(call, f.File)
			out = append(out, e)
		}
		return out, intakeSelRef(sel, cite)
	}
	if call.Usage.Requests <= 0 {
		return nil, intakeSelRef(sel, cite)
	}
	for i := 0; i < call.Usage.Requests; i++ {
		e := base
		// The synthesized fact carries no CLI and no session identity on
		// purpose: an empty usage.Key can never deduplicate, so an old
		// unproven count is never merged away by guesswork. The CLI stays
		// visible on the entry context above.
		e.Fact = usage.Fact{
			OccurredAt: r.Time,
		}
		out = append(out, e)
	}
	return out, intakeSelRef(sel, cite)
}

// intakeSelRef wraps a valid intake selection for the report sidecar; an
// invalid one was never attached.
func intakeSelRef(sel *p.CredentialSelection, cite string) *credentialSelRef {
	if sel == nil {
		return nil
	}
	return &credentialSelRef{sel: *sel, cite: cite}
}

// intakeSelectionScoped reports whether an archived call's own selection
// record is correctly scoped to the record it was archived under: Intake
// provenance and an outer locator naming exactly the record's scope —
// project, channel, conversation and record key, and when either side
// states an issue, exactly that issue.
func intakeSelectionScoped(sel *p.CredentialSelection, r p.IntakeRecord) bool {
	return sel.Validate() == nil && sel.Source == p.CredentialSourceIntake &&
		sel.RecordChannel == r.Scope.Channel &&
		sel.RecordConversation == r.Scope.Conversation &&
		sel.RecordKey == r.Key &&
		sel.Project == r.Scope.Project &&
		(sel.Issue == "" || r.Call == nil || r.Call.Issue == "" || sel.Issue == r.Call.Issue)
}

// intakeNativeOriginal resolves the archived native-session original a
// fact cites inside the same call: the exact call.Native entry whose rel
// names that file. A legacy call or a fact without a matching recorded
// entry stays unproven (empty), never guessed from sibling files.
func intakeNativeOriginal(call *p.IntakeCall, file string) (digest, rel string) {
	if call == nil || file == "" {
		return "", ""
	}
	for _, en := range call.Native {
		if strings.TrimPrefix(en.Rel, "native/") == file && p.ValidIntakeDigest(en.Digest) {
			return en.Digest, en.Rel
		}
	}
	return "", ""
}

// UsageQuery serves the aggregate-and-drill read over the archived facts.
// Requests are deduplicated by usage.Key before any sum (replay, repeated
// sync and dual observation channels never double count), bucketed by the
// moment the request actually happened in the query timezone, and grouped
// by every dimension the row carries. A fact whose timestamp is missing or
// unreadable buckets as "unknown" and never matches a day filter — an
// unread period is never presented as zero.
func (s *Server) UsageQuery(ctx context.Context, q p.UsageQuery) (p.UsageReport, error) {
	if err := q.Validate(); err != nil {
		return p.UsageReport{}, fmt.Errorf("%w: %v", p.ErrUsageQuery, err)
	}
	if _, err := q.Location(); err != nil {
		return p.UsageReport{}, fmt.Errorf("%w: %v", p.ErrUsageQuery, err)
	}
	if err := ctx.Err(); err != nil {
		return p.UsageReport{}, err
	}
	// The credential filter (#1194) is admin-restricted: a non-admin caller
	// is rejected outright, so an ordinary read can never narrow by — or
	// infer anything from — the credential attribution.
	_, admin := p.AdminUser(ctx)
	if q.Credential != "" && !admin {
		return p.UsageReport{}, fmt.Errorf("%w: credential 查询仅限管理员", p.ErrUsageQuery)
	}
	entries, sels, gaps := s.collectUsage(ctx, admin)
	// Per-request attribution is proven on the full collected set before
	// any narrowing, so the credential filter never decides attribution.
	attributeUsage(entries)
	// The device dimension (#1194) is part of the admin credential
	// association: on the admin surface a positively attributed request
	// names its selection's archived device before narrowing, so the device
	// filter and the rows carry it. Ordinary callers keep the legacy blank
	// device and never see the association.
	if admin {
		mapAttributedDevice(entries)
	}
	// Selections are marked before the dedupe collapse, so a request
	// observed under two rotated selections keeps both records visible
	// while its own attribution stays unknown. The pre-filter mark keeps
	// the launch's own provable request presence: a selection whose
	// archived request rows were missing or unreadable is never treated as
	// provably outside the filter, so it stays queryable instead of being
	// suppressed by an absence the archive could not prove.
	allContributed := map[string]bool{}
	for i := range entries {
		if entries[i].sel != nil {
			allContributed[entries[i].cite] = true
		}
	}
	entries = filterUsage(entries, q)
	// Selections contributed by the matching set are marked before the
	// dedupe collapse, so a request observed under two rotated selections
	// keeps both records visible while its own attribution stays unknown.
	// The date filter is the one narrowing filterUsage does not carry (it
	// buckets rows later), so the contributed mark applies it here too — a
	// selection whose collected requests provably fall outside the queried
	// day is outside the intended filters.
	loc, _ := q.Location()
	contributed := map[string]bool{}
	for _, e := range entries {
		if e.sel != nil && (q.Date == "" || usageDay(e.Fact.OccurredAt, loc) == q.Date) {
			contributed[e.cite] = true
		}
	}
	deduped := dedupeUsage(entries)
	if admin {
		materializeCredentialSidecars(deduped)
		// The per-request plan citation (#1197) is admin-only and additive:
		// it follows each row's own proven attribution. A failed plan read
		// degrades to a bounded gap and uncited rows — never a guessed plan.
		plans, perr := s.runtimePlanIndex()
		if perr == nil {
			materializeCredentialPlans(deduped, plans)
		} else {
			gaps = append(gaps, p.LogGap{Scope: "model_quota_plans", Reason: Safe(perr)})
		}
	}
	report := buildUsageReport(deduped, gaps, q, s.now().UTC().Format(time.RFC3339Nano))
	if admin {
		report.Selections = selectionsForReport(sels, contributed, allContributed, q)
		report.Unattributed = countUnattributed(deduped)
	}
	return report, nil
}

// filterUsage keeps the entries whose archived dimensions and usage state
// match the query. A fact without a usable timestamp never matches a day
// filter; the day filter is applied later, on the computed bucket.
func filterUsage(in []usageEntry, q p.UsageQuery) []usageEntry {
	out := in[:0:0]
	for _, e := range in {
		if q.Project != "" && e.Project != q.Project {
			continue
		}
		if q.Issue != "" && e.Issue != q.Issue {
			continue
		}
		// A session names a Team launch; an Intake record key that happens
		// to equal it is a different namespace and must not match.
		if q.Session != "" && (e.RecordChannel != "team" || e.RecordKey != q.Session) {
			continue
		}
		if q.Channel != "" && e.Channel != q.Channel {
			continue
		}
		if q.Conversation != "" && e.RecordConversation != q.Conversation {
			continue
		}
		if q.Role != "" && e.Role != q.Role {
			continue
		}
		if q.Agent != "" && e.Agent != q.Agent {
			continue
		}
		if q.Device != "" && e.Device != q.Device {
			continue
		}
		if q.CLI != "" && e.CLI != q.CLI {
			continue
		}
		if q.Provider != "" && e.Fact.Provider != q.Provider {
			continue
		}
		if q.Model != "" && e.Fact.Model != q.Model {
			continue
		}
		if q.State != "" && e.Fact.State() != usage.State(q.State) {
			continue
		}
		// Credential narrowing (#1194, admin-verified upstream): only a
		// request whose per-request attribution is proven may match, and it
		// matches the selection's archived credential ID exactly.
		if q.Credential != "" &&
			(e.attrState != p.CredentialAttributionKnown || e.sel == nil ||
				e.sel.Credential.ID != q.Credential) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// dedupeUsage collapses duplicate observations of the same request with
// usage.Merge — the single merge path Team, Intake and the Server share —
// and keeps the context of the winning (highest-ranked origin) observation.
// A fact with an empty key cannot be proven duplicate and stays as-is.
func dedupeUsage(in []usageEntry) []usageEntry {
	byKey := map[string][]usageEntry{}
	out := make([]usageEntry, 0, len(in))
	var keyed []int
	for i, e := range in {
		if k := e.Fact.Key(); k == "" {
			out = append(out, e)
		} else {
			byKey[k] = append(byKey[k], e)
			keyed = append(keyed, i)
		}
	}
	seen := map[string]bool{}
	for _, i := range keyed {
		k := in[i].Fact.Key()
		if seen[k] {
			continue
		}
		seen[k] = true
		group := byKey[k]
		facts := make([]usage.Fact, len(group))
		for j, e := range group {
			facts[j] = e.Fact
		}
		merged, _ := usage.Merge(nil, facts)
		e := group[0]
		// The context follows the observation that won the merge.
		for _, g := range group {
			if g.Fact.Origin == merged[0].Origin {
				e = g
				break
			}
		}
		e.Fact = merged[0]
		// Attribution replay (#1194): a retransmission or repeated delivery
		// of the same request keeps its proven credential attribution even
		// when the winning observation's own record predates it. The replay
		// is strictly same-scope: the winner's record locator (its own
		// selection's, or its archived record fields when it predates any
		// selection) must equal the proven member's record namespace, so a
		// different source or record that happens to share the request key
		// never attributes its credential here — and a proven
		// session-rotated verdict is negative evidence that a replay must
		// never overwrite with a borrowed known.
		if e.attrState != p.CredentialAttributionKnown &&
			e.attrReason != p.CredentialAttributionReasonSessionRotated {
			ns := entryNamespace(e)
			for _, g := range group {
				if g.attrState == p.CredentialAttributionKnown &&
					entryNamespace(g) == ns {
					e.sel, e.cite = g.sel, g.cite
					e.attrState, e.attrReason = g.attrState, g.attrReason
					break
				}
			}
		}
		out = append(out, e)
	}
	return out
}

// usageDay buckets one RFC 3339 timestamp into its calendar day in loc.
// Empty or unreadable timestamps bucket as "unknown" — the request stays
// visible and countable, it is never reassigned to another day.
func usageDay(occurredAt string, loc *time.Location) string {
	if occurredAt == "" {
		return "unknown"
	}
	at, err := time.Parse(time.RFC3339, occurredAt)
	if err != nil {
		return "unknown"
	}
	return at.In(loc).Format("2006-01-02")
}

// usageRowKey is the grouping key across all dimensions of one row.
func usageRowKey(date, project, issue, channel, role, agent, device, cli, provider, model string) string {
	return strings.Join([]string{date, project, issue, channel, role, agent, device, cli, provider, model}, "\x1f")
}

func entryRowKey(date string, e usageEntry) string {
	return usageRowKey(date, e.Project, e.Issue, e.Channel, e.Role, e.Agent, e.Device, e.CLI, e.Fact.Provider, e.Fact.Model)
}

func dimRowKey(date string, r p.UsageRow) string {
	return usageRowKey(date, r.Project, r.Issue, r.Channel, r.Role, r.Agent, r.Device, r.CLI, r.Provider, r.Model)
}

// addUsageToRow folds one deduplicated fact into its row. Counts separate
// reported usage, a measured true zero and a missing report; token sums
// keep nil when no fact reported the item; cost buckets keep their source,
// currency, basis and pricing version, and requests without a verifiable
// money fact show up as CostUnknown.
func addUsageToRow(row *p.UsageRow, f usage.Fact) {
	row.Requests++
	switch f.State() {
	case usage.StateReported:
		row.Reported++
	case usage.StateTrueZero:
		row.TrueZero++
	default:
		row.Missing++
	}
	addTokenSum(&row.InputTokens, f.InputTokens)
	addTokenSum(&row.OutputTokens, f.OutputTokens)
	addTokenSum(&row.CacheReadTokens, f.CacheReadTokens)
	addTokenSum(&row.CacheWriteTokens, f.CacheWriteTokens)
	if f.Cost == nil {
		row.CostUnknown++
		return
	}
	at := -1
	for i, c := range row.Costs {
		if c.Currency == f.Cost.Currency && c.Basis == f.Cost.Basis &&
			c.PricingVersion == f.Cost.PricingVersion && c.Source == f.Cost.Source {
			at = i
			break
		}
	}
	if at < 0 {
		row.Costs = append(row.Costs, p.UsageCostRow{
			Currency:       f.Cost.Currency,
			Basis:          f.Cost.Basis,
			PricingVersion: f.Cost.PricingVersion,
			Source:         f.Cost.Source,
		})
		at = len(row.Costs) - 1
	}
	row.Costs[at].Requests++
	if f.Cost.Amount != nil {
		v := f.Cost.Amount
		if row.Costs[at].Amount == nil {
			row.Costs[at].Amount = new(float64)
		}
		*row.Costs[at].Amount += *v
	}
}

// addTokenSum sums one token item into the row. Unknown stays nil.
func addTokenSum(dst **int64, v *int64) {
	if v == nil {
		return
	}
	if *dst == nil {
		*dst = new(int64)
	}
	**dst += *v
}

// sortUsageRows orders rows by date (unknown last), then the remaining
// dimensions, so the same query reads the same way twice.
func sortUsageRows(rows []p.UsageRow) {
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if (a.Date == "unknown") != (b.Date == "unknown") {
			return a.Date != "unknown"
		}
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		return dimRowKey(a.Date, a) < dimRowKey(b.Date, b)
	})
}

// sortedUsageDetails orders details by their actual request time, newest
// first; facts without a usable timestamp sort last, in stable order. Each
// detail's day bucket is computed in the same query timezone the aggregate
// rows use, so a detail and its row always land on the same calendar day.
func sortedUsageDetails(in []usageEntry, loc *time.Location) []p.UsageDetail {
	out := make([]p.UsageDetail, len(in))
	for i, e := range in {
		e.Date = usageDay(e.Fact.OccurredAt, loc)
		out[i] = e.UsageDetail
	}
	sort.SliceStable(out, func(i, j int) bool {
		ti, erri := parseRFC3339(out[i].Fact.OccurredAt)
		tj, errj := parseRFC3339(out[j].Fact.OccurredAt)
		if erri != nil || errj != nil {
			return errj != nil && erri == nil
		}
		return ti.After(tj)
	})
	return out
}

func parseRFC3339(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, errors.New("no timestamp")
	}
	return time.Parse(time.RFC3339, s)
}

// serveUsage exposes the aggregate-and-drill usage read over HTTP through
// the console's existing BasicAuth branch (#645). Query parameters mirror
// protocol.UsageQuery's fields one to one; an invalid query answers 400
// with the bounded diagnostic, never a partial report.
func (s *Server) serveUsage(w http.ResponseWriter, r *http.Request) {
	if err := r.Context().Err(); err != nil {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	v := r.URL.Query()
	q := p.UsageQuery{
		Project:      v.Get("project"),
		Issue:        v.Get("issue"),
		Channel:      v.Get("channel"),
		Conversation: v.Get("conversation"),
		Session:      v.Get("session"),
		Role:         v.Get("role"),
		Agent:        v.Get("agent"),
		Device:       v.Get("device"),
		CLI:          v.Get("cli"),
		Provider:     v.Get("provider"),
		Model:        v.Get("model"),
		Credential:   v.Get("credential"),
		State:        v.Get("state"),
		Date:         v.Get("date"),
		TimeZone:     v.Get("time_zone"),
	}
	q.Limit, _ = strconv.Atoi(v.Get("limit"))
	report, err := s.UsageQuery(r.Context(), q)
	if err != nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(report)
}
