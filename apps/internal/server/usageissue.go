package server

// Per-issue usage reads (#832) --------------------------------------------
//
// The issue list must serve per-card usage without rescanning the whole
// archive for every row. These helpers let a caller batch-fetch journal
// events once, hand each issue its already-filtered []p.Event slice, and
// get back deduplicated entries, deduplicated launch summaries and bounded
// gaps — the same facts and provenance collectTeamUsage serves, without
// scanning the logs (the helpers do read the cited originals). From the
// same entries, buildUsageReport
// assembles the drillable issue UsageReport and usageSummaryFor folds any
// subset into one compact UsageSummary.

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// teamUsageFromEvents reads one project issue's usage from the journal
// summary events the caller already fetched — it does not scan the logs,
// though it reads the originals the summaries cite. Events belonging to
// another project, issue or with no summary body are skipped, so
// cross-project issues with the same number stay separate. It returns the
// issue's deduplicated usage entries (one request never counts twice; a
// retransmitted launch collapses to one record), the deduplicated launch
// summaries (newest per launch identity) for callers that accumulate
// member time, and the bounded gaps of originals that could not be read —
// a partial read never poses as a complete zero.
func (s *Server) teamUsageFromEvents(ctx context.Context, events []p.Event, project, issue string) ([]usageEntry, []launchRef, []p.LogGap) {
	entries, launches, gaps := s.readTeamLaunches(ctx, events, project, issue, false)
	return dedupeUsage(entries), launches, gaps
}

// readTeamLaunches is the shared underlying read behind teamUsageFromEvents
// and collectTeamUsage: same isolation, launch dedup (newest summary per
// launch identity wins, so a retransmission never doubles a missing count)
// and bounded gaps — but the entries stay undeduplicated, so the aggregate
// query can filter first and dedupe once across both sources. withSel
// selects the admin-private collection of the launch credential-selection
// sidecars (#1194): only an admin usage query passes true. An ordinary
// caller (the issue UI, the per-issue projections) never opens a selection
// original, never attaches a selection and never emits a selection-shaped
// gap, so the mere existence of a private record stays undisclosed — the
// public request counts are unchanged.
func (s *Server) readTeamLaunches(ctx context.Context, events []p.Event, project, issue string, withSel bool) ([]usageEntry, []launchRef, []p.LogGap) {
	var out []usageEntry
	var kept []launchRef
	var gaps []p.LogGap
	at := map[string]int{}
	for i := range events {
		e := events[i]
		// Isolation: only this exact project issue's journal summaries
		// contribute; other kinds are other records' business.
		if e.Project != project || e.Issue != issue || e.Kind != p.JournalKind || e.Text == "" {
			continue
		}
		var sum p.JournalSummary
		if json.Unmarshal([]byte(e.Text), &sum) != nil {
			gaps = append(gaps, p.LogGap{Scope: "journal:" + e.ID, Reason: "unparseable journal summary"})
			continue
		}
		// Producer spools (lifecycle, message, tool, check, scene) are not
		// CLI launches: they never carry a usage or evidence original and
		// must not pollute the member-time accumulator.
		if sum.Kind != "" {
			continue
		}
		digest, evidence, selDigest := "", "", ""
		for _, f := range sum.Files {
			if f.Rel == p.JournalUsageName && f.Digest != "" {
				digest = f.Digest
			}
			if f.Rel == legacyEvidenceName && f.Digest != "" {
				evidence = f.Digest
			}
			if (f.Rel == p.CredentialSelectionName || f.Rel == p.CredentialSelectionSpoolName) && f.Digest != "" {
				selDigest = f.Digest
			}
		}
		ref := launchRef{digest: digest, evidence: evidence, selectionDigest: selDigest, eventID: e.ID, sum: sum, project: project, issue: issue}
		if !withSel {
			// Admin-private evidence stays sealed on ordinary paths: the
			// sidecar is not read, not attached and not cited.
			ref.selectionDigest = ""
		}
		id := launchIdentity(sum)
		if at, seen := at[id]; seen {
			kept[at] = ref
			continue
		}
		at[id] = len(kept)
		kept = append(kept, ref)
	}
	for i := range kept {
		l := &kept[i]
		if err := ctx.Err(); err != nil {
			return out, kept, gaps
		}
		// The launch's credential-selection sidecar (#1194) is read back
		// through the same original store by digest — admin queries only
		// (withSel, see above); an unreadable or invalid record is a
		// bounded gap, never a guessed selection.
		if withSel {
			l.sel = s.readLaunchSelection(ctx, *l, &gaps)
		}
		if l.digest == "" {
			// A launch archived before the usage pass cites only its
			// evidence.json: recover its facts from that original instead
			// of silently dropping the launch's missing reports.
			if l.evidence == "" {
				gaps = append(gaps, p.LogGap{Scope: "journal:" + launchIdentity(l.sum),
					Reason: "launch cites no usage record and no evidence; its request count is unprovable",
					From:   l.sum.StartedAt, To: l.sum.EndedAt})
				continue
			}
			s.readLaunchUsage(ctx, *l, &out, &gaps, l.evidence, legacyJournalUsage, legacyEvidenceName)
			continue
		}
		s.readLaunchUsage(ctx, *l, &out, &gaps, l.digest, decodeJournalUsage, p.JournalUsageName)
	}
	return out, kept, gaps
}

// launchIdentity is a launch's stable identity: the same launch observed or
// retransmitted twice shares it, whatever its event ID.
func launchIdentity(sum p.JournalSummary) string {
	return strings.Join([]string{sum.Session, sum.Member, sum.Role,
		strconv.Itoa(sum.Delegation), strconv.Itoa(sum.Launch),
		strconv.Itoa(sum.Attempt), sum.Instance}, "\x1f")
}

// buildUsageReport assembles the aggregate-and-drill report over entries
// the caller already read, filtered and deduplicated — no archive access,
// no log scan. The query supplies only its presentation: the timezone for
// day bucketing, the optional date filter (a fact without a usable
// timestamp never matches a day) and the drill-down limit. An invalid
// timezone falls back to UTC; gaps pass through, so a report built from a
// partial read still says it is partial.
func buildUsageReport(entries []usageEntry, gaps []p.LogGap, q p.UsageQuery, generated string) p.UsageReport {
	loc, err := q.Location()
	if err != nil {
		loc = time.UTC
	}
	report := p.UsageReport{
		Generated: generated,
		TimeZone:  q.TimeZone,
		Rows:      []p.UsageRow{},
		Gaps:      gaps,
	}
	if report.TimeZone == "" {
		report.TimeZone = "UTC"
	}
	rows := map[string]*p.UsageRow{}
	order := []string{}
	for _, e := range entries {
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

	details := sortedUsageDetails(entries, loc)
	if q.Limit > 0 && len(details) > q.Limit {
		details = details[:q.Limit]
	}
	report.Details = details
	return report
}

// usageSummaryFor folds the subset of already deduplicated entries kept by
// keep into one compact UsageSummary — the issue card / member row shape —
// without re-reading the archive. Dimension fields stay empty because the
// enclosing object names the scope; reported, true-zero and missing counts
// stay separate, absent token sums stay nil (unknown, never zero) and the
// caller's gaps pass through so a partial read never poses as a total.
func usageSummaryFor(entries []usageEntry, gaps []p.LogGap, keep func(p.UsageDetail) bool) p.UsageSummary {
	sum := p.UsageSummary{}
	for _, e := range entries {
		if keep != nil && !keep(e.UsageDetail) {
			continue
		}
		addUsageToRow(&sum.UsageRow, e.Fact)
	}
	sum.Gaps = gaps
	return sum
}
