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
type usageEntry struct {
	p.UsageDetail
}

// launchRef is one launch identity and the archived originals it cites.
type launchRef struct {
	digest         string
	evidence       string
	eventID        string
	sum            p.JournalSummary
	project, issue string
}

// collectUsage gathers every archived usage entry from both sources.
// Per-scope read failures become bounded gaps — a scope that cannot be
// read is reported, never silently served as zero.
func (s *Server) collectUsage(ctx context.Context) ([]usageEntry, []p.LogGap) {
	var out []usageEntry
	var gaps []p.LogGap
	intake, ig := s.collectIntakeUsage(ctx)
	team, tg := s.collectTeamUsage(ctx)
	out = append(out, intake...)
	out = append(out, team...)
	gaps = append(gaps, ig...)
	gaps = append(gaps, tg...)
	return out, gaps
}

// collectIntakeUsage gathers the archived Intake per-request facts.
func (s *Server) collectIntakeUsage(ctx context.Context) ([]usageEntry, []p.LogGap) {
	var out []usageEntry
	var gaps []p.LogGap
	convs := filepath.Join(s.root, intakeArchiveRoot, "conversations")
	names, err := os.ReadDir(convs)
	if err != nil {
		if !os.IsNotExist(err) {
			gaps = append(gaps, p.LogGap{Scope: "intake_archive/conversations", Reason: Safe(err)})
		}
		return out, gaps
	}
	for _, name := range names {
		if !name.IsDir() {
			continue
		}
		if err := ctx.Err(); err != nil {
			return out, gaps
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
			out = append(out, s.intakeUsageEntries(rows[i])...)
		}
	}
	return out, gaps
}

// collectTeamUsage gathers the per-launch usage records Team archived as
// journal originals (#645): every JournalKind summary event that cites a
// usage.json file entry contributes that launch's facts, and a launch
// archived before the usage pass is recovered from the evidence.json
// original it cites. A retransmission
// of the same launch is one launch: events sharing the launch identity are
// deduplicated before any count, so a resend never repeats missing reports.
func (s *Server) collectTeamUsage(ctx context.Context) ([]usageEntry, []p.LogGap) {
	var out []usageEntry
	var gaps []p.LogGap
	es, err := s.LogsQuery(ctx, p.LogQuery{Kind: p.JournalKind})
	if err != nil {
		gaps = append(gaps, p.LogGap{Scope: "journal", Reason: Safe(err)})
		return out, gaps
	}
	// One launch, one record: the newest summary per launch identity wins,
	// so a retransmission with identical or refreshed files never doubles
	// a missing count. Facts themselves still go through usage.Merge.
	launches := map[string]launchRef{}
	order := []string{}
	for i := range es {
		e := es[i]
		if e.Project == "" || e.Issue == "" || e.Text == "" {
			continue
		}
		var sum p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &sum) != nil {
			gaps = append(gaps, p.LogGap{Scope: "journal:" + e.ID, Reason: "unparseable journal summary"})
			continue
		}
		digest, evidence := "", ""
		for _, f := range sum.Files {
			if f.Rel == p.JournalUsageName && f.Digest != "" {
				digest = f.Digest
			}
			if f.Rel == legacyEvidenceName && f.Digest != "" {
				evidence = f.Digest
			}
		}
		id := strings.Join([]string{sum.Session, sum.Member, sum.Role,
			strconv.Itoa(sum.Delegation), strconv.Itoa(sum.Launch),
			strconv.Itoa(sum.Attempt), sum.Instance}, "\x1f")
		if _, seen := launches[id]; !seen {
			order = append(order, id)
		}
		launches[id] = launchRef{digest: digest, evidence: evidence, eventID: e.ID, sum: sum, project: e.Project, issue: e.Issue}
	}
	for _, id := range order {
		if err := ctx.Err(); err != nil {
			return out, gaps
		}
		l := launches[id]
		if l.digest == "" {
			// A launch archived before the usage pass cites only its
			// evidence.json. Its request count is still provable there:
			// recover the facts from the archived original instead of
			// silently dropping the launch's missing reports. Producer
			// spools (lifecycle, message, tool, check, scene) are not CLI
			// launches and never carry either file; they stay out without
			// a gap.
			if l.sum.Kind != "" {
				continue
			}
			if l.evidence == "" {
				gaps = append(gaps, p.LogGap{Scope: "journal:" + id,
					Reason: "launch cites no usage record and no evidence; its request count is unprovable",
					From:   l.sum.StartedAt, To: l.sum.EndedAt})
				continue
			}
			s.readLaunchUsage(ctx, l, &out, &gaps, l.evidence, legacyJournalUsage, legacyEvidenceName)
			continue
		}
		s.readLaunchUsage(ctx, l, &out, &gaps, l.digest, decodeJournalUsage, p.JournalUsageName)
	}
	return out, gaps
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
	id := strings.Join([]string{l.sum.Session, l.sum.Member, l.sum.Role,
		strconv.Itoa(l.sum.Delegation), strconv.Itoa(l.sum.Launch),
		strconv.Itoa(l.sum.Attempt), l.sum.Instance}, "\x1f")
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
	entries := teamUsageEntries(l.sum, l.project, l.issue, ju)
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
func teamUsageEntries(sum p.JournalSummary, project, issue string, ju p.JournalUsage) []usageEntry {
	at := sum.StartedAt
	if at == "" {
		at = sum.EndedAt
	}
	var out []usageEntry
	for _, f := range ju.Facts {
		out = append(out, usageEntry{p.UsageDetail{
			Project: project, Issue: issue, Channel: "team",
			Role: sum.Role, Agent: sum.Member, CLI: sum.CLI,
			RecordChannel: "team", RecordKey: sum.Session,
			RecordKind: p.JournalKind, CallKind: sum.Outcome,
			RecordTime: sum.EndedAt,
			Fact:       f,
		}})
	}
	for i := 0; i < ju.Counts.Missing; i++ {
		out = append(out, usageEntry{p.UsageDetail{
			Project: project, Issue: issue, Channel: "team",
			Role: sum.Role, Agent: sum.Member, CLI: sum.CLI,
			RecordChannel: "team", RecordKey: sum.Session,
			RecordKind: p.JournalKind, CallKind: sum.Outcome,
			RecordTime: sum.EndedAt,
			// No identity on purpose: an empty usage.Key can never be
			// merged away by guesswork, and the count itself is the only
			// provable fact about these requests.
			Fact: usage.Fact{OccurredAt: at},
		}})
	}
	return out
}

// intakeUsageEntries turns one archived Intake call record into per-request
// entries. A call with per-request facts contributes them; an older call
// with only a provable request count contributes that many missing-report
// facts (existing records with no usage evidence count as missing, never
// as zero, and never stack on top of an already itemized call).
func (s *Server) intakeUsageEntries(r p.IntakeRecord) []usageEntry {
	call := r.Call
	base := usageEntry{
		p.UsageDetail{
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
	var out []usageEntry
	if len(call.Facts) > 0 {
		for _, f := range call.Facts {
			e := base
			e.Fact = f
			e.RecordDigest, e.RecordRel = intakeNativeOriginal(call, f.File)
			out = append(out, e)
		}
		return out
	}
	if call.Usage.Requests <= 0 {
		return nil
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
	return out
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
	loc, err := q.Location()
	if err != nil {
		return p.UsageReport{}, fmt.Errorf("%w: %v", p.ErrUsageQuery, err)
	}
	if err := ctx.Err(); err != nil {
		return p.UsageReport{}, err
	}
	entries, gaps := s.collectUsage(ctx)
	entries = filterUsage(entries, q)
	deduped := dedupeUsage(entries)

	report := p.UsageReport{
		Generated: s.now().UTC().Format(time.RFC3339Nano),
		TimeZone:  q.TimeZone,
		Rows:      []p.UsageRow{},
		Gaps:      gaps,
	}
	if report.TimeZone == "" {
		report.TimeZone = "UTC"
	}
	rows := map[string]*p.UsageRow{}
	order := []string{}
	for _, e := range deduped {
		date := usageDay(e.Fact.OccurredAt, loc)
		if q.Date != "" && date != q.Date {
			continue
		}
		e.Date = date
		key := entryRowKey(date, e)
		row, ok := rows[key]
		if !ok {
			row = &p.UsageRow{
				Date:     date,
				Project:  e.Project,
				Issue:    e.Issue,
				Channel:  e.Channel,
				Role:     e.Role,
				Agent:    e.Agent,
				Device:   e.Device,
				CLI:      e.CLI,
				Provider: e.Fact.Provider,
				Model:    e.Fact.Model,
			}
			rows[key] = row
			order = append(order, key)
		}
		addUsageToRow(row, e.Fact)
	}
	for _, k := range order {
		report.Rows = append(report.Rows, *rows[k])
	}
	sortUsageRows(report.Rows)

	details := sortedUsageDetails(deduped, loc)
	if q.Limit > 0 && len(details) > q.Limit {
		details = details[:q.Limit]
	}
	report.Details = details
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
		Role:         v.Get("role"),
		Agent:        v.Get("agent"),
		Device:       v.Get("device"),
		CLI:          v.Get("cli"),
		Provider:     v.Get("provider"),
		Model:        v.Get("model"),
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
