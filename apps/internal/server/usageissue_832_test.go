package server

// #832 per-issue usage reads: the issue list hands each project issue its
// already-fetched journal events once, and the helpers return deduplicated
// entries, deduplicated launch summaries and bounded gaps without scanning
// the archive. Same-issue cross-project isolation, retransmission and
// re-claim dedup, report/summary assembly and the /api/usage session filter
// are covered here.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// teamUsageIssueEnv archives one launch's usage record for the given
// session under the issue, plus its journal summary events. It returns the
// archived events (as LogsQuery serves them) so the caller can filter and
// hand them to the per-issue reader like the issue list will.
func teamUsageIssueEnv(t *testing.T, session string, events []p.Event) (*Server, []p.Event) {
	t.Helper()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	body, err := json.Marshal(p.JournalUsage{
		Facts:  []usage.Fact{factPtr()},
		Counts: p.JournalUsageCounts{Requests: 2, Reported: 1, Missing: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	adir := s.artifactDir("demo", j.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum, _ := json.Marshal(p.JournalSummary{
		Version: 1, Session: session, Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
		Outcome: "ok",
		Files:   []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
	})
	all := append([]p.Event{}, events...)
	for i := range all {
		if all[i].Kind == "" {
			all[i].Kind = p.JournalKind
		}
		all[i].Text = string(sum)
		if err := s.Log(t.Context(), j.Claim, all[i]); err != nil {
			t.Fatal(err)
		}
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: j.Issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	return s, es
}

func journalEvent(id string) p.Event {
	return p.Event{ID: id, Agent: "w", Role: "worker"}
}

// One launch archived twice (retransmission): the per-issue read returns
// the deduplicated entries once — one reported request, one missing — and
// exactly one launch summary for the member-time accumulator.
func TestTeamUsageFromEventsDedupesResendAndReturnsLaunches(t *testing.T) {
	t.Parallel()
	s, es := teamUsageIssueEnv(t, "team-sess-a", []p.Event{
		journalEvent("journal-a-1"), journalEvent("journal-a-2"),
	})
	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "demo", es[0].Issue)
	if len(gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", gaps)
	}
	if len(launches) != 1 {
		t.Fatalf("want 1 deduplicated launch, got %d", len(launches))
	}
	if launches[0].sum.Session != "team-sess-a" || launches[0].project != "demo" {
		t.Fatalf("launch summary lost its identity: %+v", launches[0])
	}
	entries2, launches2, gaps2 := s.teamUsageFromEvents(t.Context(), es, "demo", es[0].Issue)
	if len(entries2) != len(entries) || len(launches2) != 1 || len(gaps2) != 0 {
		t.Fatalf("read must be stable: %d entries, %d launches, %d gaps", len(entries2), len(launches2), len(gaps2))
	}
	// One reported request; the bounded missing count stays one missing
	// fact with no identity, never a zero and never doubled by the resend.
	reported, missing := 0, 0
	for _, e := range entries {
		switch e.Fact.State() {
		case usage.StateReported:
			reported++
		case usage.StateMissing:
			missing++
		default:
			t.Fatalf("unexpected state %q", e.Fact.State())
		}
		if e.RecordEventID == "" || e.RecordDigest == "" || e.RecordRel != p.JournalUsageName {
			t.Fatalf("lost provenance: %+v", e.UsageDetail)
		}
	}
	if reported != 1 || missing != 1 {
		t.Fatalf("after resend: reported=%d missing=%d, want 1/1", reported, missing)
	}

	// The same entries build the issue report and a member-subset summary
	// without touching the archive again.
	rep := buildUsageReport(entries, gaps, p.UsageQuery{TimeZone: "Asia/Shanghai"}, "gen")
	if rep.Generated != "gen" || rep.TimeZone != "Asia/Shanghai" {
		t.Fatalf("report header: %+v", rep)
	}
	requests := 0
	for i := range rep.Rows {
		if rep.Rows[i].Date != "2026-03-01" {
			t.Fatalf("unexpected day bucket %+v", rep.Rows[i])
		}
		requests += rep.Rows[i].Requests
	}
	if requests != 2 {
		t.Fatalf("report requests=%d, want 2", requests)
	}

	sum := usageSummaryFor(entries, gaps, func(d p.UsageDetail) bool { return d.Agent == "w1" })
	if sum.Requests != 2 || sum.Reported != 1 || sum.Missing != 1 || sum.TrueZero != 0 {
		t.Fatalf("member summary counts: %+v", sum.UsageRow)
	}
	if sum.InputTokens == nil || *sum.InputTokens != 100 {
		t.Fatalf("member summary tokens: %+v", sum.InputTokens)
	}
	empty := usageSummaryFor(entries, gaps, func(d p.UsageDetail) bool { return d.Agent == "nobody" })
	if empty.Requests != 0 || empty.Reported != 0 || empty.Missing != 0 {
		t.Fatalf("non-member subset must stay empty, not zero-filled: %+v", empty.UsageRow)
	}
}

// Events from another project with the same issue number, and events from
// another issue, never leak into one issue's per-issue read.
func TestTeamUsageFromEventsIsolatesProjectAndIssue(t *testing.T) {
	t.Parallel()
	s, es := teamUsageIssueEnv(t, "team-sess-iso", []p.Event{journalEvent("journal-iso")})
	issue := es[0].Issue

	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "other", issue)
	if len(entries) != 0 || len(launches) != 0 || len(gaps) != 0 {
		t.Fatalf("another project must not match: %d/%d/%d", len(entries), len(launches), len(gaps))
	}
	entries, launches, gaps = s.teamUsageFromEvents(t.Context(), es, "demo", "9")
	if len(entries) != 0 || len(launches) != 0 || len(gaps) != 0 {
		t.Fatalf("another issue must not match: %d/%d/%d", len(entries), len(launches), len(gaps))
	}
	if entries, launches, _ = s.teamUsageFromEvents(t.Context(), es, "demo", issue); len(entries) != 2 || len(launches) != 1 {
		t.Fatalf("own issue read broken: %d entries, %d launches", len(entries), len(launches))
	}
}

// A journal summary whose original cannot be read is a bounded gap in the
// per-issue read; its launch summary is still returned for the member-time
// accumulator, and the gap carries the launch's proven window.
func TestTeamUsageFromEventsUnreadableOriginalIsBoundedGap(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	sum, _ := json.Marshal(p.JournalSummary{
		Version: 1, Session: "team-sess-gap2", Member: "w1", Role: "worker",
		Launch: 2, Attempt: 1, Instance: "inst-1", CLI: "codex",
		StartedAt: "2026-03-02T03:00:00Z", EndedAt: "2026-03-02T03:05:00Z",
		Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: "beef", Size: 4}},
	})
	e := p.Event{ID: "journal-gap2", Agent: "w", Role: "worker", Kind: p.JournalKind, Text: string(sum)}
	if err := s.Log(t.Context(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: j.Issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "demo", j.Issue.ID)
	if len(entries) != 0 || len(launches) != 1 {
		t.Fatalf("want no entries and one launch summary, got %d/%d", len(entries), len(launches))
	}
	if len(gaps) != 1 || !startsWith(gaps[0].Scope, "journal:") {
		t.Fatalf("want one bounded gap, got %+v", gaps)
	}
	if gaps[0].From != "2026-03-02T03:00:00Z" || gaps[0].To != "2026-03-02T03:05:00Z" {
		t.Fatalf("gap lost the launch's proven window: %+v", gaps[0])
	}
	// The gap passes through into the built report and summary: a partial
	// read never poses as a complete zero.
	if rep := buildUsageReport(entries, gaps, p.UsageQuery{}, "g"); len(rep.Gaps) != 1 {
		t.Fatalf("report must carry the gaps: %+v", rep.Gaps)
	}
	if sum := usageSummaryFor(entries, gaps, nil); len(sum.Gaps) != 1 {
		t.Fatalf("summary must carry the gaps: %+v", sum.Gaps)
	}
}

func startsWith(s, prefix string) bool {
	return len(s) >= len(prefix) && s[:len(prefix)] == prefix
}

// Two workers of the same run and a re-claim (new attempt) stay separate
// launch identities in the per-issue read, so member-time accumulation can
// tell them apart.
func TestTeamUsageFromEventsSeparatesWorkersAndAttempts(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	summary := func(session, member string, launch, attempt int) string {
		b, _ := json.Marshal(p.JournalSummary{
			Version: 1, Session: session, Member: member, Role: "worker",
			Launch: launch, Attempt: attempt, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
			StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
			Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: "beef", Size: 4}},
		})
		return string(b)
	}
	for i, ev := range []struct {
		id              string
		session, member string
		launch, attempt int
	}{
		{"journal-w1", "team-sess-multi", "w1", 1, 1},
		{"journal-w2", "team-sess-multi", "w2", 1, 1},
		{"journal-w1-retry", "team-sess-multi", "w1", 1, 2},
	} {
		e := p.Event{ID: ev.id, Agent: ev.member, Role: "worker", Kind: p.JournalKind, Text: summary(ev.session, ev.member, ev.launch, ev.attempt)}
		_ = i
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: j.Issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	// The unreadable originals each become their own bounded gap; the
	// three distinct launch identities stay separate.
	_, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "demo", j.Issue.ID)
	if len(launches) != 3 || len(gaps) != 3 {
		t.Fatalf("want 3 launches / 3 gaps, got %d/%d", len(launches), len(gaps))
	}
	seen := map[string]bool{}
	for _, l := range launches {
		seen[l.sum.Member+"\x1f"+fmt.Sprint(l.sum.Attempt)] = true
	}
	if !seen["w1\x1f1"] || !seen["w2\x1f1"] || !seen["w1\x1f2"] {
		t.Fatalf("launch identities lost: %+v", seen)
	}
}

// The /api/usage session filter narrows team entries by their exact
// RecordKey; a session that owns nothing answers empty rows, not another
// session's requests.
func TestUsageQuerySessionFilter(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	summary := func(session string) string {
		u := factPtr()
		u.NativeSessionID = session
		u.RequestID = "treq-" + session
		body, err := json.Marshal(p.JournalUsage{Facts: []usage.Fact{u}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}})
		if err != nil {
			t.Fatal(err)
		}
		digest := fmt.Sprintf("%x", sha256.Sum256(body))
		adir := s.artifactDir("demo", j.Issue.ID)
		if err := os.MkdirAll(adir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(p.JournalSummary{
			Version: 1, Session: session, Member: "w1", Role: "worker",
			Launch: 1, Attempt: 1, Instance: "inst-" + session, CLI: "codex", Model: "gpt-x",
			StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
			Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
		})
		return string(b)
	}
	for i, sess := range []string{"team-sess-1", "team-sess-2"} {
		e := p.Event{ID: fmt.Sprintf("journal-sess-%d", i), Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: summary(sess)}
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	all, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", all.Gaps)
	}
	details := len(all.Details)
	if details != 2 {
		t.Fatalf("want both sessions' requests unfiltered, got %d details", details)
	}
	one, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Channel: "team", Session: "team-sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Details) != 1 || one.Details[0].RecordKey != "team-sess-1" {
		t.Fatalf("session filter narrowed wrongly: %+v", one.Details)
	}
	requests := 0
	for i := range one.Rows {
		requests += one.Rows[i].Requests
	}
	if requests != 1 {
		t.Fatalf("filtered rows carry the other session: %d requests", requests)
	}
	none, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Session: "team-sess-none"})
	if err != nil {
		t.Fatal(err)
	}
	if len(none.Details) != 0 || len(none.Rows) != 0 {
		t.Fatalf("unknown session must answer empty, got %+v", none)
	}
}

// A request re-reported by another launch after a resume (same usage.Key in
// two launches) must survive the /api/usage filter: the query filters
// first and deduplicates once, so filtering by the second launch's session
// still serves the request under that launch's context — per-issue dedup
// before the filter would collapse it into the first launch and the
// filtered read would lose it.
func TestUsageQueryFiltersBeforeDedupe(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	fact := factPtr()
	fact.NativeSessionID = "cli-sess-resume"
	fact.RequestID = "req-resume-1"
	body, err := json.Marshal(p.JournalUsage{Facts: []usage.Fact{fact}, Counts: p.JournalUsageCounts{Requests: 1, Reported: 1}})
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	adir := s.artifactDir("demo", j.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	summary := func(session string, launch int) string {
		b, _ := json.Marshal(p.JournalSummary{
			Version: 1, Session: session, Member: "w1", Role: "worker",
			Launch: launch, Attempt: launch, Instance: "inst-" + session, CLI: "codex", Model: "gpt-x",
			StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
			Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
		})
		return string(b)
	}
	for i, sess := range []string{"team-sess-resume-1", "team-sess-resume-2"} {
		e := p.Event{ID: fmt.Sprintf("journal-resume-%d", i), Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: summary(sess, i+1)}
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	all, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Details) != 1 {
		t.Fatalf("unfiltered query must dedupe the re-report to one request, got %d", len(all.Details))
	}
	second, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Session: "team-sess-resume-2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Details) != 1 || second.Details[0].RecordKey != "team-sess-resume-2" {
		t.Fatalf("second launch's session must still serve the re-reported request: %+v", second.Details)
	}
	first, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Session: "team-sess-resume-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Details) != 1 || first.Details[0].RecordKey != "team-sess-resume-1" {
		t.Fatalf("first launch's session must still serve its record: %+v", first.Details)
	}
}

// The session filter names a Team launch: an Intake record whose key
// happens to equal the session must not match it.
func TestUsageQuerySessionDoesNotMatchIntakeKey(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	f := factPtr()
	f.NativeSessionID = "intake-cli-sess"
	f.RequestID = "req-intake-1"
	if err := s.ArchiveIntake(ctx, intakeCallRecord(intakeScope("conv-sess"), "team-sess-collision", "discussion", []usage.Fact{f}, 0, "2026-03-01T10:00:00Z")); err != nil {
		t.Fatal(err)
	}
	rep, err := s.UsageQuery(ctx, p.UsageQuery{Session: "team-sess-collision"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Details) != 0 || len(rep.Rows) != 0 {
		t.Fatalf("session must not match an Intake record key: %+v", rep)
	}
	if _, err := s.UsageQuery(ctx, p.UsageQuery{Conversation: "conv-sess"}); err != nil {
		t.Fatal(err)
	}
}

// A producer spool summary (Kind set: lifecycle, message, tool, …) is not
// a CLI launch: it never enters the launch summaries the member-time
// accumulator reads, and never produces a gap.
func TestTeamUsageFromEventsSkipsProducerSpools(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	b, _ := json.Marshal(p.JournalSummary{
		Version: 1, Session: "team-sess-spool", Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst-1", Kind: "tool",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
	})
	e := p.Event{ID: "journal-spool", Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: string(b)}
	if err := s.Log(t.Context(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: j.Issue.ID})
	if err != nil {
		t.Fatal(err)
	}
	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "demo", j.Issue.ID)
	if len(entries) != 0 || len(launches) != 0 || len(gaps) != 0 {
		t.Fatalf("producer spool must stay out entirely: %d/%d/%d", len(entries), len(launches), len(gaps))
	}
}
