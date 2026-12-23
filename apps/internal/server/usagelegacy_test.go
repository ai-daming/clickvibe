package server

// #645 legacy Team usage recovery tests: a launch archived before the
// usage pass cites only its evidence.json original. Its provable request
// count must contribute — reported usage stays verbatim and attributed,
// requests without usage evidence stay missing, a retransmission never
// doubles, and a launch that cites nothing provable becomes a bounded
// gap. The evidence bodies follow the exact field names the Team writer
// emits (internal/team/native_evidence.go), so the recovery reads the
// real archive shape.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// legacyEvidenceBody builds an evidence.json body in the Team writer's
// shape: one reported request, one measured zero and one request without
// any usage record.
func legacyEvidenceBody(t *testing.T) []byte {
	t.Helper()
	isErr := false
	ev := map[string]any{
		"cli":               "codex",
		"native_session_id": "legacy-sess-1",
		"model":             "gpt-x",
		"provider":          "openai",
		"requests": []map[string]any{
			{
				"index": 1, "timestamp": "2026-03-01T02:00:10Z",
				"request_id": "lreq-1", "model": "gpt-x", "provider": "openai",
				"api": "responses", "stop_reason": "stop", "is_error": &isErr,
				"usage":  map[string]any{"input_tokens": 70, "output_tokens": 11, "cache_read_input_tokens": 4, "cost": map[string]any{"total": 0.02}},
				"source": "native",
				"file":   "native/session.jsonl",
			},
			{
				"index": 2, "timestamp": "2026-03-01T02:00:30Z",
				"request_id": "lreq-2", "model": "gpt-x", "provider": "openai",
				"usage":  map[string]any{"input_tokens": 0, "output_tokens": 0},
				"source": "stdout", "file": "stdout.log",
			},
			{
				"index": 3, "timestamp": "2026-03-01T02:00:50Z",
				"request_id": "lreq-3", "model": "gpt-x", "provider": "openai",
				"source": "native", "file": "native/session.jsonl",
			},
		},
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// archiveLegacyLaunch journals one launch summary citing the given files.
func archiveLegacyLaunch(t *testing.T, s *Server, issueID, eventID string, sum p.JournalSummary) {
	t.Helper()
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{
		ID: eventID, Agent: "w1", Role: "worker",
		Kind: p.JournalKind, Text: string(body),
	}
	if err := s.Log(t.Context(), issueID, e); err != nil {
		t.Fatal(err)
	}
}

func TestUsageQueryLegacyTeamLaunchRecovery(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	body := legacyEvidenceBody(t)
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	adir := s.artifactDir("demo", j.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := p.JournalSummary{
		Version: 1, Session: "legacy-sess-1", Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:01:00Z",
		Outcome: "ok",
		Files:   []p.JournalEntry{{Rel: "evidence.json", Digest: digest, Size: int64(len(body))}},
	}
	// A retransmission of the same legacy launch: one launch, one record.
	for i := 0; i < 2; i++ {
		archiveLegacyLaunch(t, s, j.Claim, fmt.Sprintf("journal-legacy-%d", i), sum)
	}

	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", rep.Gaps)
	}
	requests, reported, trueZero, missing := 0, 0, 0, 0
	var input, output *int64
	for i := range rep.Rows {
		r := rep.Rows[i]
		if r.Date != "2026-03-01" {
			t.Fatalf("legacy facts must bucket by their own moment: %+v", r)
		}
		requests += r.Requests
		reported += r.Reported
		trueZero += r.TrueZero
		missing += r.Missing
		if r.InputTokens != nil {
			input = r.InputTokens
		}
		if r.OutputTokens != nil {
			output = r.OutputTokens
		}
		if r.Role != "worker" || r.Agent != "w1" || r.CLI != "codex" {
			t.Fatalf("legacy launch dims: %+v", r)
		}
		// Still no reliable device source behind a runner identity.
		if r.Device != "" {
			t.Fatalf("device dimension must stay empty: %+v", r)
		}
	}
	if requests != 3 || reported != 1 || trueZero != 1 || missing != 1 {
		t.Fatalf("legacy counts: requests=%d reported=%d zero=%d missing=%d", requests, reported, trueZero, missing)
	}
	if input == nil || *input != 70 || output == nil || *output != 11 {
		t.Fatalf("legacy tokens: %+v / %+v", input, output)
	}

	// Drill-down: the reported fact cites the original evidence anchor, and
	// its money fact keeps the CLI-estimate basis.
	found := 0
	for _, d := range rep.Details {
		if d.RecordKey != "legacy-sess-1" || d.Channel != "team" {
			continue
		}
		if d.Fact.RequestID == "lreq-1" {
			found++
			if d.Fact.File != "native/session.jsonl" || d.Fact.Origin != usage.OriginNative {
				t.Fatalf("legacy drill-down lost the anchor: %+v", d.Fact)
			}
			if d.Fact.Cost == nil || d.Fact.Cost.Basis != usage.CostEstimated ||
				d.Fact.Cost.Amount == nil || *d.Fact.Cost.Amount != 0.02 {
				t.Fatalf("legacy cost: %+v", d.Fact.Cost)
			}
			if d.Fact.CacheReadTokens == nil || *d.Fact.CacheReadTokens != 4 {
				t.Fatalf("legacy cache read: %+v", d.Fact)
			}
		}
		if d.Fact.RequestID == "lreq-2" {
			found++
			if d.Fact.State() != usage.StateTrueZero {
				t.Fatalf("explicit zero must stay a true zero: %+v", d.Fact)
			}
		}
		if d.Fact.RequestID == "lreq-3" {
			found++
			if d.Fact.State() != usage.StateMissing || len(d.Fact.RawUsage) != 0 {
				t.Fatalf("request without usage must stay missing: %+v", d.Fact)
			}
		}
	}
	if found != 3 {
		t.Fatalf("legacy details: found %d of 3 requests", found)
	}
}

func TestUsageQueryLegacyLaunchUpgradedRetransmissionNoDouble(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	// Same launch identity: first archived as a legacy evidence-only launch,
	// later retransmitted after the upgrade with a usage.json. The newest
	// summary wins; the legacy recovery must not stack on top of it.
	legacy := legacyEvidenceBody(t)
	legacyDigest := fmt.Sprintf("%x", sha256.Sum256(legacy))
	adir := s.artifactDir("demo", j.Issue.ID)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, legacyDigest), legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	u := factPtr()
	u.CLI = "codex"
	u.NativeSessionID = "legacy-sess-1"
	u.RequestID = "lreq-1"
	ub, err := json.Marshal(p.JournalUsage{Facts: []usage.Fact{u}, Counts: p.JournalUsageCounts{Requests: 1}})
	if err != nil {
		t.Fatal(err)
	}
	usageDigest := fmt.Sprintf("%x", sha256.Sum256(ub))
	if err := os.WriteFile(filepath.Join(adir, usageDigest), ub, 0o600); err != nil {
		t.Fatal(err)
	}
	files := func() []p.JournalEntry {
		return []p.JournalEntry{
			{Rel: "evidence.json", Digest: legacyDigest, Size: int64(len(legacy))},
			{Rel: p.JournalUsageName, Digest: usageDigest, Size: int64(len(ub))},
		}
	}
	legacySum := p.JournalSummary{
		Version: 1, Session: "legacy-sess-1", Member: "w1", Role: "worker",
		Launch: 2, Attempt: 1, Instance: "inst-1", CLI: "codex",
		StartedAt: "2026-03-01T03:00:00Z", EndedAt: "2026-03-01T03:01:00Z", Outcome: "ok",
		Files: []p.JournalEntry{{Rel: "evidence.json", Digest: legacyDigest, Size: int64(len(legacy))}},
	}
	upgradedSum := legacySum
	upgradedSum.Files = files()
	archiveLegacyLaunch(t, s, j.Claim, "journal-up-legacy", legacySum)
	archiveLegacyLaunch(t, s, j.Claim, "journal-up-current", upgradedSum)

	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", rep.Gaps)
	}
	requests, reported, missing := 0, 0, 0
	for i := range rep.Rows {
		requests += rep.Rows[i].Requests
		reported += rep.Rows[i].Reported
		missing += rep.Rows[i].Missing
	}
	if requests != 1 || reported != 1 || missing != 0 {
		t.Fatalf("upgraded retransmission must not stack legacy on usage.json: requests=%d reported=%d missing=%d", requests, reported, missing)
	}
}

func TestUsageQueryLegacyLaunchWithoutEvidenceIsGap(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, _ := finishIssue(t, s, f)

	// A CLI launch that cites neither usage.json nor evidence.json: its
	// request count is unprovable, so the scope is named as a gap — never
	// served as zero.
	sum := p.JournalSummary{
		Version: 1, Session: "lost-sess", Member: "w1", Role: "worker",
		Launch: 4, Attempt: 1, Instance: "inst-1", CLI: "codex",
		StartedAt: "2026-03-01T04:00:00Z", EndedAt: "2026-03-01T04:01:00Z", Outcome: "ok",
	}
	archiveLegacyLaunch(t, s, j.Claim, "journal-lost", sum)

	// A producer spool is not a CLI launch: no files, and no gap either.
	producer := sum
	producer.Kind = "lifecycle"
	producer.Session = "life-1"
	archiveLegacyLaunch(t, s, j.Claim, "journal-life", producer)

	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Gaps) != 1 || rep.Gaps[0].Scope != "journal:lost-sess\x1fw1\x1fworker\x1f0\x1f4\x1f1\x1finst-1" {
		t.Fatalf("want exactly the unprovable launch as a gap, got %+v", rep.Gaps)
	}
	if len(rep.Rows) != 0 {
		t.Fatalf("an unprovable launch must contribute no rows, got %+v", rep.Rows)
	}
}

// A legacy archive's failed claude result line keeps the same shape
// semantics as a current launch (#645 blocker): an empty usage object is
// a missing report never a real zero, a failure result with no usage
// object still proves the request ran, and explicit zeros or real usage
// on a failure keep their reported values.
func TestUsageLegacyFailureTerminalShapes(t *testing.T) {
	t.Parallel()
	one := func(t *testing.T, body string) usage.Fact {
		t.Helper()
		ju, err := legacyJournalUsage([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		if len(ju.Facts) != 1 {
			t.Fatalf("facts = %+v", ju.Facts)
		}
		return ju.Facts[0]
	}
	mk := func(usageField, subtype string, withIsError bool) string {
		parts := []string{`"type":"result"`}
		if subtype != "" {
			parts = append(parts, `"subtype":"`+subtype+`"`)
		}
		if withIsError {
			parts = append(parts, `"is_error":true`)
		}
		if usageField != "" {
			parts = append(parts, `"usage":`+usageField)
		}
		parts = append(parts, `"session_id":"ls"`, `"file":"stdout.log"`)
		return `{"cli":"claude","native_session_id":"ls","terminal":{` + strings.Join(parts, ",") + `}}`
	}
	t.Run("empty usage object is missing", func(t *testing.T) {
		f := one(t, mk("{}", "error_during_execution", false))
		if f.State() != usage.StateMissing || string(f.RawUsage) != "{}" {
			t.Fatalf("empty usage object must stay missing with its raw report kept: %+v state=%s raw=%s", f, f.State(), f.RawUsage)
		}
		if f.IsError == nil || !*f.IsError || f.ErrorKind != "error_during_execution" {
			t.Fatalf("failure facts lost: %+v", f)
		}
	})
	t.Run("no usage object is a missing report", func(t *testing.T) {
		f := one(t, mk("", "error_during_execution", true))
		if f.State() != usage.StateMissing || len(f.RawUsage) != 0 {
			t.Fatalf("no-usage failure must stay missing: %+v", f)
		}
		if f.IsError == nil || !*f.IsError || f.ErrorKind != "error_during_execution" {
			t.Fatalf("failure facts lost: %+v", f)
		}
	})
	t.Run("explicit zero stays true zero", func(t *testing.T) {
		f := one(t, mk(`{"input_tokens":0,"output_tokens":0}`, "error_during_execution", true))
		if f.State() != usage.StateTrueZero || f.InputTokens == nil || *f.InputTokens != 0 {
			t.Fatalf("explicit zero must stay true-zero: %+v", f)
		}
	})
	t.Run("real usage on a failure stays reported", func(t *testing.T) {
		f := one(t, mk(`{"input_tokens":55,"output_tokens":6}`, "error_max_output_tokens", true))
		if f.State() != usage.StateReported || f.InputTokens == nil || *f.InputTokens != 55 {
			t.Fatalf("failure usage must stay reported: %+v", f)
		}
	})
}
