package server

// #645 usage query tests: the Server aggregates the per-request facts Team
// and Intake already archive — dedup by request key, day bucketing in a
// checkable timezone, provider-semantic token sums, cost buckets with their
// source and pricing version, missing reports counted never zeroed, and a
// drill-down from every aggregate row to the archived record and the
// original bytes its fact cites. An unreadable scope becomes a bounded
// gap, never a silent zero.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func int64p(v int64) *int64 { return &v }

func factPtr() usage.Fact {
	err := false
	return usage.Fact{
		CLI:              "codex",
		NativeSessionID:  "sess-1",
		RequestID:        "req-1",
		Origin:           usage.OriginNative,
		File:             "native/session.jsonl",
		Line:             7,
		OccurredAt:       "2026-03-01T10:00:00+08:00",
		Model:            "gpt-x",
		Provider:         "openai",
		StopReason:       "stop",
		IsError:          &err,
		RawUsage:         json.RawMessage(`{"input_tokens":100,"output_tokens":20}`),
		InputTokens:      int64p(100),
		OutputTokens:     int64p(20),
		CacheReadTokens:  int64p(5),
		CacheWriteTokens: int64p(3),
		Cost: &usage.Cost{
			Amount:         floatPtr(0.5),
			Currency:       "USD",
			Basis:          usage.CostActual,
			PricingVersion: "2026-03",
			Source:         "provider-usage",
		},
	}
}

func floatPtr(v float64) *float64 { return &v }

func zeroFact() usage.Fact {
	f := factPtr()
	f.RequestID = "req-2"
	f.RawUsage = json.RawMessage(`{"input_tokens":0,"output_tokens":0}`)
	f.InputTokens = int64p(0)
	f.OutputTokens = int64p(0)
	f.CacheReadTokens = nil
	f.CacheWriteTokens = nil
	f.Cost = nil
	f.OccurredAt = "2026-03-01T11:00:00+08:00"
	return f
}

func intakeCallRecord(scope p.IntakeScope, key, callKind string, facts []usage.Fact, requests int, at string) p.IntakeRecord {
	return p.IntakeRecord{
		Scope: scope, Key: key, Kind: p.IntakeKindCall, Time: at, Seq: 1,
		Call: &p.IntakeCall{
			Kind: callKind, CLI: "codex", Model: "gpt-x", Outcome: "ok",
			Input: "prompt", Usage: p.IntakeUsage{Requests: requests},
			Facts: facts,
		},
	}
}

func TestUsageQueryIntakeAggregatesWithoutDoubleCounting(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")

	// One reported request, one measured true zero, and one older call with
	// only a provable request count (two missing reports).
	good := factPtr()
	zero := zeroFact()
	recs := []p.IntakeRecord{
		intakeCallRecord(scope, "c1", "discussion", []usage.Fact{good}, 0, "2026-03-01T10:00:00+08:00"),
		intakeCallRecord(scope, "c2", "draft confirm", []usage.Fact{zero}, 0, "2026-03-01T11:00:00+08:00"),
		// Replay: the same request observed again through the weaker stream
		// origin, carrying fewer fields — one request, not two.
		intakeCallRecord(scope, "c3", "discussion", []usage.Fact{func() usage.Fact {
			f := good
			f.Origin = usage.OriginStream
			f.InputTokens = nil
			f.Cost = nil
			return f
		}()}, 0, "2026-03-01T10:00:05+08:00"),
		intakeCallRecord(scope, "c4", "ready verify", nil, 2, "2026-03-02T09:00:00+08:00"),
	}
	for _, rec := range recs {
		if err := s.ArchiveIntake(ctx, rec); err != nil {
			t.Fatalf("archive %s: %v", rec.Key, err)
		}
	}

	rep, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", rep.Gaps)
	}
	if len(rep.Rows) != 2 {
		t.Fatalf("want 2 day rows (+08:00 bucketing), got %+v", rep.Rows)
	}
	day1, day2 := rep.Rows[0], rep.Rows[1]
	if day1.Date != "2026-03-01" || day2.Date != "2026-03-02" {
		t.Fatalf("dates: %s / %s", day1.Date, day2.Date)
	}
	if day1.Requests != 2 || day1.Reported != 1 || day1.TrueZero != 1 || day1.Missing != 0 {
		t.Fatalf("day1 counts: %+v", day1)
	}
	if day1.InputTokens == nil || *day1.InputTokens != 100 || *day1.OutputTokens != 20 {
		t.Fatalf("day1 tokens: %+v", day1)
	}
	if *day1.CacheReadTokens != 5 || *day1.CacheWriteTokens != 3 {
		t.Fatalf("day1 cache tokens: %+v", day1)
	}
	if len(day1.Costs) != 1 || day1.Costs[0].Currency != "USD" ||
		day1.Costs[0].Basis != usage.CostActual || day1.Costs[0].PricingVersion != "2026-03" ||
		day1.Costs[0].Amount == nil || *day1.Costs[0].Amount != 0.5 || day1.Costs[0].Requests != 1 {
		t.Fatalf("day1 costs: %+v", day1.Costs)
	}
	if day1.CostUnknown != 1 { // the true zero carries no money fact
		t.Fatalf("day1 cost unknown: %d", day1.CostUnknown)
	}
	if day2.Requests != 2 || day2.Missing != 2 || day2.Reported != 0 || day2.InputTokens != nil {
		t.Fatalf("day2 (missing stays unknown, never zero): %+v", day2)
	}

	// Filters: state missing keeps only the old record's requests; drill
	// down cites the original bytes.
	rep, err = s.UsageQuery(ctx, p.UsageQuery{Project: "demo", State: string(p.UsageStateMissing)})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Requests != 2 {
		t.Fatalf("missing filter: %+v", rep.Rows)
	}
	rep, err = s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Details) != 4 {
		t.Fatalf("want 4 details (3 deduped + 2 missing), got %d", len(rep.Details))
	}
	found := false
	for _, d := range rep.Details {
		if d.Fact.RequestID == "req-1" {
			found = true
			if d.Fact.File != "native/session.jsonl" || d.Fact.Line != 7 || d.RecordKey != "c1" {
				t.Fatalf("drill-down lost the original anchor: %+v", d)
			}
			if d.Fact.InputTokens == nil || *d.Fact.InputTokens != 100 {
				t.Fatalf("merged fact lost the winner's input: %+v", d.Fact)
			}
		}
	}
	if !found {
		t.Fatal("req-1 detail missing")
	}

	// Unknown-time facts never match a day; the day filter keeps the day
	// bucket exact.
	rep, err = s.UsageQuery(ctx, p.UsageQuery{Project: "demo", Date: "2026-03-02", TimeZone: "Asia/Shanghai"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Requests != 2 || rep.Rows[0].Missing != 2 {
		t.Fatalf("day filter: %+v", rep.Rows)
	}
}

func TestUsageQueryTimezoneDayBucketing(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("tz")
	// 2026-03-01T23:30:00Z is March 1 in UTC and March 2 in +08:00.
	f := factPtr()
	f.OccurredAt = "2026-03-01T23:30:00Z"
	if err := s.ArchiveIntake(ctx, intakeCallRecord(scope, "c1", "discussion", []usage.Fact{f}, 0, "2026-03-01T23:30:00Z")); err != nil {
		t.Fatal(err)
	}
	utc, err := s.UsageQuery(ctx, p.UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(utc.Rows) != 1 || utc.Rows[0].Date != "2026-03-01" {
		t.Fatalf("utc bucket: %+v", utc.Rows)
	}
	cst, err := s.UsageQuery(ctx, p.UsageQuery{TimeZone: "+08:00"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cst.Rows) != 1 || cst.Rows[0].Date != "2026-03-02" {
		t.Fatalf("+08:00 bucket: %+v", cst.Rows)
	}
	// The drill-down details must bucket in the SAME query timezone as the
	// aggregate rows: a request sitting across midnight shifts day together
	// with its row, so detail and aggregate can never disagree (#645).
	if len(utc.Details) != 1 || utc.Details[0].Date != utc.Rows[0].Date {
		t.Fatalf("utc detail/aggregate day mismatch: %+v vs %+v", utc.Details, utc.Rows)
	}
	if len(cst.Details) != 1 || cst.Details[0].Date != cst.Rows[0].Date {
		t.Fatalf("+08:00 detail/aggregate day mismatch: %+v vs %+v", cst.Details, cst.Rows)
	}
}

func TestUsageQueryUnknownTimestampStaysUnknown(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("undated")
	f := factPtr()
	f.OccurredAt = ""
	if err := s.ArchiveIntake(ctx, intakeCallRecord(scope, "c1", "discussion", []usage.Fact{f}, 0, "")); err != nil {
		t.Fatal(err)
	}
	rep, err := s.UsageQuery(ctx, p.UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Date != "unknown" {
		t.Fatalf("undated fact must bucket as unknown, got %+v", rep.Rows)
	}
	if rep.Rows[0].Reported != 1 {
		t.Fatalf("undated reported fact lost: %+v", rep.Rows)
	}
	rep, err = s.UsageQuery(ctx, p.UsageQuery{Date: "2026-03-01"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 0 {
		t.Fatalf("unknown timestamp must never match a day: %+v", rep.Rows)
	}
}

func TestUsageQueryTeamLaunchesAndResendNoDoubleCount(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	u1 := factPtr()
	u1.NativeSessionID = "team-sess-1"
	u1.RequestID = "treq-1"
	u1.CLI = "codex"
	u2 := zeroFact()
	u2.NativeSessionID = "team-sess-1"
	u2.RequestID = "treq-2"
	u2.CLI = "codex"
	body, err := json.Marshal(p.JournalUsage{Version: 1, Facts: []usage.Fact{u1, u2}, Counts: p.JournalUsageCounts{Requests: 3, Missing: 1}})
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
	summary := func(digest string) string {
		b, _ := json.Marshal(p.JournalSummary{
			Version: 1, Session: "team-sess-1", Member: "w1", Role: "worker",
			Launch: 3, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
			StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
			Outcome: "ok",
			Files:   []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
		})
		return string(b)
	}
	// The same launch archived twice (a retransmission): one launch, one
	// record — the resend must not double the counts.
	for i := 0; i < 2; i++ {
		e := p.Event{
			ID: fmt.Sprintf("journal-%d", i), Agent: "w", Role: "worker",
			Kind: p.JournalKind, Text: summary(digest),
		}
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", rep.Gaps)
	}
	// The launch's bounded missing count carries no provider or model, so
	// it buckets into its own dimension row; sum the day across rows.
	requests, reported, trueZero, missing := 0, 0, 0, 0
	costUnknown := 0
	var input *int64
	for i := range rep.Rows {
		if rep.Rows[i].Date != "2026-03-01" {
			continue
		}
		r := rep.Rows[i]
		requests += r.Requests
		reported += r.Reported
		trueZero += r.TrueZero
		missing += r.Missing
		costUnknown += r.CostUnknown
		if r.InputTokens != nil {
			if input == nil {
				input = new(int64)
			}
			*input += *r.InputTokens
		}
		if r.Role != "worker" || r.Agent != "w1" || r.CLI != "codex" {
			t.Fatalf("team dims: %+v", r)
		}
		// The launch archive carries no stable device identity, so the
		// device dimension stays empty — never guessed.
		if r.Device != "" {
			t.Fatalf("device dimension must stay empty without a stable source: %+v", r)
		}
	}
	if requests != 3 || reported != 1 || trueZero != 1 || missing != 1 {
		t.Fatalf("team counts after resend: requests=%d reported=%d zero=%d missing=%d", requests, reported, trueZero, missing)
	}
	if input == nil || *input != 100 {
		t.Fatalf("team tokens: %+v", input)
	}
	if costUnknown != 2 {
		t.Fatalf("team cost unknown: %d", costUnknown)
	}
	// Drill-down carries the launch context.
	ok := 0
	for _, d := range rep.Details {
		if d.Channel == "team" && d.Role == "worker" && d.RecordKey == "team-sess-1" {
			ok++
		}
	}
	if ok != 3 {
		t.Fatalf("team details: %d of 3 carry the launch context", ok)
	}
}

func TestUsageQueryUnreadableScopeBecomesGap(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("conv1")
	if err := s.ArchiveIntake(ctx, intakeCallRecord(scope, "c1", "discussion", []usage.Fact{factPtr()}, 0, "2026-03-01T10:00:00+08:00")); err != nil {
		t.Fatal(err)
	}
	// A second conversation whose archive is damaged: its scope is
	// reported as a gap, the healthy archive stays queryable — the
	// damaged period is never served as zero.
	broken := filepath.Join(s.root, intakeArchiveRoot, "conversations", "broken")
	if err := os.MkdirAll(broken, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "x.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := s.UsageQuery(ctx, p.UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 1 || !strings.HasPrefix(rep.Gaps[0].Scope, "intake:") {
		t.Fatalf("want one bounded gap, got %+v", rep.Gaps)
	}
	if len(rep.Rows) != 1 || rep.Rows[0].Requests != 1 {
		t.Fatalf("healthy archive must stay queryable: %+v", rep.Rows)
	}
}

// A launch whose usage original cannot be read is a gap, and the gap
// carries the launch's own proven time range; a launch whose archive
// proves no timing reports an unknown window, never a scan time.
func TestUsageQueryGapCarriesProvenWindow(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)
	body, err := json.Marshal(p.JournalUsage{Version: 1, Facts: []usage.Fact{factPtr()}, Counts: p.JournalUsageCounts{Requests: 1}})
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	summary := func(digest string, launch int, withTime bool) string {
		su := p.JournalSummary{
			Version: 1, Session: "team-sess-gap", Member: "w1", Role: "worker",
			Launch: launch, Attempt: 1, Instance: "inst-1", CLI: "codex",
			Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}},
		}
		if withTime {
			su.StartedAt, su.EndedAt = "2026-03-02T03:00:00Z", "2026-03-02T03:05:00Z"
		}
		b, _ := json.Marshal(su)
		return string(b)
	}
	for i, dc := range []string{digest, fmt.Sprintf("%x", sha256.Sum256(append([]byte(nil), append(body, 'x')...)))} {
		e := p.Event{
			ID: fmt.Sprintf("journal-gap-%d", i), Agent: "w", Role: "worker",
			Kind: p.JournalKind, Text: summary(dc, 7+i, i == 0),
		}
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 2 {
		t.Fatalf("want two bounded gaps, got %+v", rep.Gaps)
	}
	if rep.Gaps[0].From != "2026-03-02T03:00:00Z" || rep.Gaps[0].To != "2026-03-02T03:05:00Z" {
		t.Fatalf("gap must carry the launch's own proven window: %+v", rep.Gaps[0])
	}
	if rep.Gaps[1].From != "" || rep.Gaps[1].To != "" {
		t.Fatalf("unknown boundaries must stay empty, got %+v", rep.Gaps[1])
	}
	if len(rep.Rows) != 0 {
		t.Fatalf("unprovable launches must not contribute rows: %+v", rep.Rows)
	}
}

func TestUsageQueryValidation(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	for _, q := range []p.UsageQuery{
		{Date: "01/03/2026"},
		{TimeZone: "Mars/Olympus"},
		{State: "huge"},
		{Limit: -1},
	} {
		if _, err := s.UsageQuery(ctx, q); err == nil {
			t.Fatalf("query %+v must fail", q)
		}
	}
	if _, err := s.UsageQuery(ctx, p.UsageQuery{TimeZone: "+08:00"}); err != nil {
		t.Fatalf("fixed offset timezone must be accepted: %v", err)
	}
}

func TestUsageQueryEmptyArchiveIsEmpty(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Rows) != 0 || len(rep.Details) != 0 || len(rep.Gaps) != 0 {
		t.Fatalf("empty archive must be an empty report: %+v", rep)
	}
}

func TestUsageQueryTrueZeroDistinctFromMissing(t *testing.T) {
	t.Parallel()
	s := intakeEnvFor(t)
	ctx := t.Context()
	scope := intakeScope("zeros")
	recs := []p.IntakeRecord{
		intakeCallRecord(scope, "z1", "discussion", []usage.Fact{zeroFact()}, 0, "2026-03-01T11:00:00+08:00"),
		intakeCallRecord(scope, "z2", "ready verify", nil, 1, "2026-03-01T12:00:00+08:00"),
	}
	for _, rec := range recs {
		if err := s.ArchiveIntake(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s.UsageQuery(ctx, p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	// The missing request carries no provider or model, so it lands in its
	// own dimension row — visible, countable, never folded into the zero.
	if len(rep.Rows) != 2 {
		t.Fatalf("rows: %+v", rep.Rows)
	}
	zeroRow, missingRow := rep.Rows[0], rep.Rows[1]
	if rep.Rows[0].TrueZero == 0 {
		zeroRow, missingRow = rep.Rows[1], rep.Rows[0]
	}
	if zeroRow.TrueZero != 1 || zeroRow.Requests != 1 {
		t.Fatalf("true zero row: %+v", zeroRow)
	}
	if missingRow.Missing != 1 || missingRow.Requests != 1 {
		t.Fatalf("missing row: %+v", missingRow)
	}
	if missingRow.InputTokens != nil || missingRow.OutputTokens != nil {
		t.Fatalf("missing must not contribute tokens: %+v", missingRow)
	}
	if _, err := time.Parse(time.RFC3339, "2026-03-01T11:00:00+08:00"); err != nil {
		t.Fatal(err)
	}
}
