package server

// #832 list and dependency-graph Item wiring: the real Items entry serves
// provable first start, wait-aware run clock and reported usage from one
// request-scoped batch read of visible issues, keeping cross-project same
// number issues, partial read failures and missing-vs-zero usage distinct.

import (
	"compress/gzip"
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

func itemsByProjectAndID(t *testing.T, s *Server, name string) map[string]p.Item {
	t.Helper()
	items, err := s.Items(t.Context(), name)
	if err != nil {
		t.Fatalf("items(%q): %v", name, err)
	}
	out := map[string]p.Item{}
	for _, it := range items {
		out[it.Project+"#"+it.Issue.ID] = it
	}
	return out
}

func itemTeamStart(t *testing.T, s *Server, key, issue string, at time.Time) {
	t.Helper()
	e := p.Event{
		ID: "team-start", Time: at.UTC().Format(time.RFC3339Nano),
		Agent: "team", Role: "system", Kind: "start",
		Session: p.RunSession(key), Text: "branch base",
	}
	if err := s.Log(t.Context(), key, e); err != nil {
		t.Fatalf("log team start on %s: %v", issue, err)
	}
}

func itemUsageOriginal(t *testing.T, s *Server, project, issue string, ju p.JournalUsage) (string, int64) {
	t.Helper()
	body, err := json.Marshal(ju)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	adir := s.artifactDir(project, issue)
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return digest, int64(len(body))
}

func itemJournalSummary(t *testing.T, s *Server, key, eventID, session, member string, launch, attempt int, digest string, size int64, started time.Time) {
	t.Helper()
	sum, err := json.Marshal(p.JournalSummary{
		Version: 1, Session: session, Member: member, Role: "worker",
		Launch: launch, Attempt: attempt, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
		StartedAt: started.UTC().Format(time.RFC3339Nano), EndedAt: started.UTC().Add(time.Minute).Format(time.RFC3339Nano), Outcome: "ok",
		Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: size}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{ID: eventID, Agent: member, Role: "worker", Kind: p.JournalKind, Text: string(sum)}
	if err := s.Log(t.Context(), key, e); err != nil {
		t.Fatalf("log journal %s: %v", eventID, err)
	}
}

func corruptIssueArchive(t *testing.T, s *Server, project, issue string) {
	t.Helper()
	dir := s.iaDir(project, issue)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, issueArchiveFile), []byte("not a gzip archive"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func itemWriteOnline(t *testing.T, s *Server, project, issue, name string, e p.Event) {
	t.Helper()
	e.Project, e.Issue = project, issue
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	dir := s.logdir(project, issue)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The real list entry carries the issue's first real Team start (never the
// claim or the resume instant) and keeps the existing wait-aware run clock:
// 14:00 start, 14:08 question, 14:20 answer, settled 10 minutes at 14:22.
func TestItemsRuntimeFirstStartAndWaitResume(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	ctx := t.Context()

	j, _ := ready(t, s)
	itemTeamStart(t, s, j.Claim, j.Issue.ID, base)
	renewTo(t, s, j.Claim, base.Add(8*time.Minute))
	if err := s.leadComment(ctx, j.Claim, p.Comment{RequestID: "ask", Text: "choose one", NeedsInput: true}); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(15*time.Minute))

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart == nil || !it.FirstStart.StartedAt.Equal(base) ||
		it.FirstStart.Kind != p.StartTeam || it.FirstStart.Session != p.RunSession(j.Claim) {
		t.Fatalf("first start is not the 14:00 Team start: %+v", it.FirstStart)
	}
	if it.StartMissing != "" {
		t.Fatalf("proven start marked missing: %q", it.StartMissing)
	}
	if it.RunStartedAt != nil || it.RunSeconds != 480 {
		t.Fatalf("question wait must stop the clock: %+v", it)
	}

	renewTo(t, s, j.Claim, base.Add(20*time.Minute))
	if err := s.Log(ctx, j.Claim, p.Event{
		ID: "answer-ask", Time: base.Add(20 * time.Minute).Format(time.RFC3339Nano),
		Agent: "lead", Role: "lead", Kind: "answered", To: "ask",
	}); err != nil {
		t.Fatal(err)
	}
	renewTo(t, s, j.Claim, base.Add(22*time.Minute))
	it = itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart == nil || !it.FirstStart.StartedAt.Equal(base) {
		t.Fatalf("resume replaced the first start: %+v", it.FirstStart)
	}
	if it.RunStartedAt == nil || !it.RunStartedAt.Equal(base.Add(20*time.Minute)) ||
		it.RunSeconds != 480 {
		t.Fatalf("resumed round did not reopen from 14:20: %+v", it)
	}
	if err := s.Act(ctx, p.Action{Project: "demo", Issue: "opaque", Action: "pause"}); err != nil {
		t.Fatal(err)
	}
	it = itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart == nil || !it.FirstStart.StartedAt.Equal(base) || it.StartMissing != "" {
		t.Fatalf("settled list lost the first start: %+v", it.FirstStart)
	}
	if it.RunSeconds != 600 || it.RunStartedAt != nil {
		t.Fatalf("settled run clock: seconds=%d started=%v, want 600/nil", it.RunSeconds, it.RunStartedAt)
	}
	w := collaborationGet(t, s, "admin", "pass", "demo", "opaque")
	report := decodeCollaboration(t, w.Body.Bytes())
	if report.Runtime == nil || len(report.Runtime.Runs) != 1 {
		t.Fatalf("missing settled round: %+v", report.Runtime)
	}
	run := report.Runtime.Runs[0]
	if run.Session != p.RunSession(j.Claim) || run.Seconds == nil || *run.Seconds != 600 {
		t.Fatalf("settled round must exclude question wait: %+v", run)
	}
	if strings.Contains(w.Body.String(), j.Claim) {
		t.Fatal("collaboration response exposed a claim credential")
	}
}

// Two projects with the same issue number stay separate in one all-project
// list: each item reads only its own issue record and carries its own start
// and usage; a corrupt archive in the unrequested project is never touched.
func TestItemsRuntimeCrossProjectSameIssueNumber(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, logIndexDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, logIndexDirName, logIndexDBName), seed.indexInit, 0o600); err != nil {
		t.Fatal(err)
	}
	pa := p.Project{Name: "alpha", Kind: "local", Path: testRepo(t), Base: "main"}
	pb := p.Project{Name: "beta", Kind: "local", Path: testRepo(t), Base: "main"}
	fa := &fixture{issues: []p.Issue{{ID: "42", Title: "alpha work", Body: "goal"}}, base: seed.base}
	fb := &fixture{base: seed.base}
	s, err := New(root, []p.Project{pa, pb}, map[string]p.Host{"alpha": fa, "beta": fb}, true)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	ctx := t.Context()

	jA, err := s.Claim(ctx)
	if err != nil || jA.Project.Name != "alpha" || jA.Issue.ID != "42" {
		t.Fatalf("alpha claim: %+v %v", jA, err)
	}
	itemTeamStart(t, s, jA.Claim, "42", base)
	factA := factPtr()
	factA.NativeSessionID, factA.RequestID = "cli-alpha", "req-alpha"
	dA, nA := itemUsageOriginal(t, s, "alpha", "42", p.JournalUsage{
		Facts:  []usage.Fact{factA},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	itemJournalSummary(t, s, jA.Claim, "journal-alpha", "team-alpha", "w1", 1, 1, dA, nA, base)
	if err := s.Act(ctx, p.Action{Project: "alpha", Issue: "42", Action: "pause"}); err != nil {
		t.Fatal(err)
	}

	// Only now does beta expose the same-numbered issue, so its claim is
	// unambiguous; its clock and usage deliberately differ from alpha.
	fb.issues = []p.Issue{{ID: "42", Title: "beta work", Body: "goal"}}
	s.now = runClock(base.Add(5 * time.Minute))
	jB, err := s.Claim(ctx)
	if err != nil || jB.Project.Name != "beta" || jB.Issue.ID != "42" {
		t.Fatalf("beta claim: %+v %v", jB, err)
	}
	itemTeamStart(t, s, jB.Claim, "42", base.Add(5*time.Minute))
	zero := int64(0)
	zeroFact := usage.Fact{
		CLI: "codex", NativeSessionID: "cli-beta", RequestID: "req-beta",
		Model: "gpt-x", InputTokens: &zero, OutputTokens: &zero,
	}
	dB, nB := itemUsageOriginal(t, s, "beta", "42", p.JournalUsage{
		Facts:  []usage.Fact{zeroFact},
		Counts: p.JournalUsageCounts{Requests: 1, TrueZero: 1},
	})
	itemJournalSummary(t, s, jB.Claim, "journal-beta", "team-beta", "w2", 1, 1, dB, nB, base.Add(5*time.Minute))
	if err := s.Act(ctx, p.Action{Project: "beta", Issue: "42", Action: "pause"}); err != nil {
		t.Fatal(err)
	}

	reads := map[string]int{}
	s.itemEventReadHook = func(project, issue string) { reads[project+"#"+issue]++ }
	items := itemsByProjectAndID(t, s, "")
	if len(items) != 2 {
		t.Fatalf("want both projects' items, got %d", len(items))
	}
	a, b := items["alpha#42"], items["beta#42"]
	if a.FirstStart == nil || !a.FirstStart.StartedAt.Equal(base) || a.FirstStart.Session != p.RunSession(jA.Claim) {
		t.Fatalf("alpha first start: %+v", a.FirstStart)
	}
	if b.FirstStart == nil || !b.FirstStart.StartedAt.Equal(base.Add(5*time.Minute)) || b.FirstStart.Session != p.RunSession(jB.Claim) {
		t.Fatalf("beta first start: %+v", b.FirstStart)
	}
	if a.Usage == nil || a.Usage.Requests != 1 || a.Usage.Reported != 1 || a.Usage.TrueZero != 0 || len(a.Usage.Gaps) != 0 {
		t.Fatalf("alpha usage: %+v", a.Usage)
	}
	if b.Usage == nil || b.Usage.Requests != 1 || b.Usage.TrueZero != 1 || b.Usage.Reported != 0 || len(b.Usage.Gaps) != 0 {
		t.Fatalf("beta usage: %+v", b.Usage)
	}
	if b.Usage.InputTokens == nil || *b.Usage.InputTokens != 0 {
		t.Fatalf("beta true zero tokens: %+v", b.Usage)
	}
	if reads["alpha#42"] != 1 || reads["beta#42"] != 1 || len(reads) != 2 {
		t.Fatalf("all-project list read scope/count: %+v", reads)
	}

	// A scoped read of alpha must not touch beta at all — even when beta's
	// archive is unreadable.
	corruptIssueArchive(t, s, "beta", "42")
	reads = map[string]int{}
	alpha := itemsByProjectAndID(t, s, "alpha")
	if len(alpha) != 1 {
		t.Fatalf("scoped list leaked another project: %+v", alpha)
	}
	if a := alpha["alpha#42"]; a.FirstStart == nil || a.Usage == nil || a.Usage.Reported != 1 {
		t.Fatalf("scoped alpha item lost facts: %+v", a)
	}
	if reads["alpha#42"] != 1 || len(reads) != 1 {
		t.Fatalf("scoped list read beta or reread alpha: %+v", reads)
	}
}

// One unreadable visible issue archive fails only that issue: the other
// listed issues keep their verified start and usage, hidden issues are not
// read at all, and the failed issue states both its start gap and its usage
// gap rather than posing as a complete zero.
func TestItemsRuntimePartialArchiveFailureKeepsOtherItems(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	f.issues = []p.Issue{{ID: "good", Title: "good work", Body: "goal"}}
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)

	j, _ := ready(t, s)
	itemTeamStart(t, s, j.Claim, "good", base)
	fact := factPtr()
	fact.NativeSessionID, fact.RequestID = "cli-good", "req-good"
	d, n := itemUsageOriginal(t, s, "demo", "good", p.JournalUsage{
		Facts:  []usage.Fact{fact},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	itemJournalSummary(t, s, j.Claim, "journal-good", "team-good", "w1", 1, 1, d, n, base)

	f.issues = []p.Issue{
		{ID: "good", Title: "good work", Body: "goal"},
		{ID: "bad", Title: "bad work", Body: "goal"},
		{ID: "idle", Title: "idle work", Body: "goal"},
		{ID: "broken-time", Title: "broken time work", Body: "goal"},
	}
	corruptIssueArchive(t, s, "demo", "bad")
	itemWriteOnline(t, s, "demo", "broken-time", "000", p.Event{
		ID: "broken-start", Time: "not-a-time", Agent: "team", Role: "system",
		Kind: "start", Session: "broken-sess", Text: "branch base",
	})
	// Hidden issues are outside the host's visible list and must never be
	// read, even with a corrupt archive that would fail a log scan.
	corruptIssueArchive(t, s, "demo", "hidden")

	reads := map[string]int{}
	s.itemEventReadHook = func(project, issue string) { reads[project+"#"+issue]++ }
	items := itemsByProjectAndID(t, s, "demo")
	if len(items) != 4 {
		t.Fatalf("partial failure lost list items: %+v", items)
	}
	if it := items["demo#good"]; it.FirstStart == nil || !it.FirstStart.StartedAt.Equal(base) ||
		it.StartMissing != "" || it.Usage == nil || it.Usage.Requests != 1 || it.Usage.Reported != 1 || len(it.Usage.Gaps) != 0 {
		t.Fatalf("good item lost verified facts: %+v %+v", it.FirstStart, it.Usage)
	}
	bad := items["demo#bad"]
	if bad.FirstStart != nil || bad.StartMissing != p.StartMissingArchive {
		t.Fatalf("bad item start reason: %+v %q", bad.FirstStart, bad.StartMissing)
	}
	if bad.Usage == nil || len(bad.Usage.Gaps) != 1 ||
		!startsWith(bad.Usage.Gaps[0].Scope, "events:demo#bad") {
		t.Fatalf("bad item usage did not carry the archive gap: %+v", bad.Usage)
	}
	idle := items["demo#idle"]
	if idle.FirstStart != nil || idle.StartMissing != p.StartMissingUnstarted {
		t.Fatalf("idle item start reason: %+v %q", idle.FirstStart, idle.StartMissing)
	}
	if idle.Usage == nil || idle.Usage.Requests != 0 || len(idle.Usage.Gaps) != 0 {
		t.Fatalf("idle item usage: %+v", idle.Usage)
	}
	broken := items["demo#broken-time"]
	if broken.FirstStart != nil || broken.StartMissing != p.StartMissingUnproven {
		t.Fatalf("corrupt start time reason: %+v %q", broken.FirstStart, broken.StartMissing)
	}
	for _, key := range []string{"demo#good", "demo#bad", "demo#idle", "demo#broken-time"} {
		if reads[key] != 1 {
			t.Fatalf("visible issue %s read %d times: %+v", key, reads[key], reads)
		}
	}
	if reads["demo#hidden"] != 0 || len(reads) != 4 {
		t.Fatalf("list read a hidden issue: %+v", reads)
	}
}

// Reported usage, a true zero and a bounded missing report stay separate on
// the list. One unreadable launch original keeps the readable launch's
// entries and appears as one bounded gap even when its summary was
// retransmitted, so the same original is not read twice.
func TestItemsRuntimeUsageStaysPartialAndDistinct(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	j, _ := ready(t, s)
	itemTeamStart(t, s, j.Claim, "opaque", base)

	reported := factPtr()
	reported.NativeSessionID, reported.RequestID = "cli-list", "req-reported"
	zero := int64(0)
	trueZero := usage.Fact{
		CLI: "codex", NativeSessionID: "cli-list", RequestID: "req-zero",
		Model: "gpt-x", InputTokens: &zero, OutputTokens: &zero,
	}
	d, n := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Facts:  []usage.Fact{reported, trueZero},
		Counts: p.JournalUsageCounts{Requests: 3, Reported: 1, TrueZero: 1, Missing: 1},
	})
	itemJournalSummary(t, s, j.Claim, "journal-ok", "team-list", "w1", 1, 1, d, n, base)
	// The same missing-original launch is reported twice with different
	// event IDs; launch dedup makes it one gap, not two reads.
	itemJournalSummary(t, s, j.Claim, "journal-gap-1", "team-gap", "w2", 1, 1, "beef", 4, base)
	itemJournalSummary(t, s, j.Claim, "journal-gap-2", "team-gap", "w2", 1, 1, "beef", 4, base)

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	u := it.Usage
	if u == nil {
		t.Fatal("list item has no usage summary")
	}
	if u.Requests != 3 || u.Reported != 1 || u.TrueZero != 1 || u.Missing != 1 {
		t.Fatalf("usage counts lost states: %+v", u.UsageRow)
	}
	if u.InputTokens == nil || *u.InputTokens != 100 || u.OutputTokens == nil || *u.OutputTokens != 20 {
		t.Fatalf("token sums: %+v", u.UsageRow)
	}
	if len(u.Gaps) != 1 || !startsWith(u.Gaps[0].Scope, "journal:") {
		t.Fatalf("partial original gap: %+v", u.Gaps)
	}
}

// When every request ran without a usage report, the list keeps the missing
// count and leaves token sums unknown (nil), never a fabricated zero.
func TestItemsRuntimeMissingUsageIsNotZero(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	j, _ := ready(t, s)
	d, n := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Counts: p.JournalUsageCounts{Requests: 2, Missing: 2},
	})
	itemJournalSummary(t, s, j.Claim, "journal-missing", "team-missing", "w1", 1, 1, d, n, base)

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	u := it.Usage
	if u == nil {
		t.Fatal("list item has no usage summary")
	}
	if u.Requests != 2 || u.Missing != 2 || u.Reported != 0 || u.TrueZero != 0 {
		t.Fatalf("missing report counted as zero: %+v", u.UsageRow)
	}
	if u.InputTokens != nil || u.OutputTokens != nil || u.CacheReadTokens != nil || u.CacheWriteTokens != nil {
		t.Fatalf("unknown token sums materialized: %+v", u.UsageRow)
	}
}

// An ended, archived issue still serves its start and usage from the single
// verified archive read when the list runs.
func TestItemsRuntimeReadsArchivedIssue(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	j, r := ready(t, s)
	itemTeamStart(t, s, j.Claim, "opaque", base)
	fact := factPtr()
	fact.NativeSessionID, fact.RequestID = "cli-archived", "req-archived"
	d, n := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Facts:  []usage.Fact{fact},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	itemJournalSummary(t, s, j.Claim, "journal-archived", "team-archived", "w1", 1, 1, d, n, base)
	if err := s.Finish(t.Context(), j.Claim, r); err != nil {
		t.Fatal(err)
	}
	later := base.Add(31 * 24 * time.Hour)
	s.now = runClock(later)
	s.sweepIssueArchives(t.Context())
	if st := s.IssueArchiveStatus("demo", "opaque"); st.Phase != "compressed" {
		t.Fatalf("issue did not archive: %+v", st)
	}
	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart == nil || !it.FirstStart.StartedAt.Equal(base) || it.StartMissing != "" {
		t.Fatalf("archived first start lost: %+v %q", it.FirstStart, it.StartMissing)
	}
	if it.Usage == nil || it.Usage.Requests != 1 || it.Usage.Reported != 1 || len(it.Usage.Gaps) != 0 {
		t.Fatalf("archived usage lost: %+v", it.Usage)
	}
}

// A corrupt issue archive fails its own read but does not erase verified
// online records of the same visible issue: the usage fact remains and the
// bounded archive gap stays visible beside it, and a missing start states
// the archive reason.
func TestItemsRuntimePartialArchiveKeepsVerifiedOnlineFacts(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	corruptIssueArchive(t, s, "demo", "opaque")

	fact := factPtr()
	fact.NativeSessionID, fact.RequestID = "cli-mixed", "req-mixed"
	d, n := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Facts:  []usage.Fact{fact},
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	sum, err := json.Marshal(p.JournalSummary{
		Version: 1, Session: "team-mixed", Member: "w1", Role: "worker",
		Launch: 1, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: "gpt-x",
		StartedAt: "2026-07-14T14:00:00Z", EndedAt: "2026-07-14T14:01:00Z", Outcome: "ok",
		Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: d, Size: n}},
	})
	if err != nil {
		t.Fatal(err)
	}
	itemWriteOnline(t, s, "demo", "opaque", "000", p.Event{
		ID: "online-journal-mixed", Time: base.Format(time.RFC3339Nano),
		Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: string(sum),
	})

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart != nil || it.StartMissing != p.StartMissingArchive {
		t.Fatalf("corrupt archive start reason: %+v %q", it.FirstStart, it.StartMissing)
	}
	u := it.Usage
	if u == nil || u.Requests != 1 || u.Reported != 1 || len(u.Gaps) != 1 ||
		!startsWith(u.Gaps[0].Scope, "events:demo#opaque") {
		t.Fatalf("verified online usage lost beside archive gap: %+v", u)
	}
}

// Through the real list entry, an issue with only a valid CLI launch archive
// (and no Team start or timing) reads unproven rather than unstarted, keeping
// its reported usage; a settled round recorded as zero seconds does the same.
func TestItemsRuntimeExecutedWithoutStartIsUnproven(t *testing.T) {
	t.Parallel()
	t.Run("cli launch archive only", func(t *testing.T) {
		t.Parallel()
		s, _, _, _ := setup(t, false)
		base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
		j, _ := ready(t, s)
		fact := factPtr()
		fact.NativeSessionID, fact.RequestID = "cli-no-start", "req-no-start"
		d, n := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
			Facts:  []usage.Fact{fact},
			Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
		})
		itemJournalSummary(t, s, j.Claim, "journal-no-start", "team-no-start", "w1", 1, 1, d, n, base)

		it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
		if it.FirstStart != nil || it.StartMissing != p.StartMissingUnproven {
			t.Fatalf("CLI launch only: %+v %q", it.FirstStart, it.StartMissing)
		}
		if it.Usage == nil || it.Usage.Requests != 1 || it.Usage.Reported != 1 || len(it.Usage.Gaps) != 0 {
			t.Fatalf("verified usage lost beside unproven start: %+v", it.Usage)
		}
	})
	t.Run("settled under one second", func(t *testing.T) {
		t.Parallel()
		s, _, pr, _ := setup(t, false)
		d := decision{RunSettled: "claim-zero-round"}
		if err := d.save(t.Context(), pr, "opaque"); err != nil {
			t.Fatal(err)
		}
		it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
		if it.FirstStart != nil || it.StartMissing != p.StartMissingUnproven {
			t.Fatalf("settled zero-second round: %+v %q", it.FirstStart, it.StartMissing)
		}
		if it.RunSeconds != 0 || it.RunStartedAt != nil {
			t.Fatalf("settled marker fabricated run clock: %+v", it)
		}
	})
}

// A retransmitted launch summary written out of write-order (the stale copy
// lands in the online directory after the fresh one) must not split list and
// detail: both read the newest summary per launch identity, because the list
// applies the same stable event-time sort Logs does. Without it, last-wins
// dedup would keep the stale copy on the list and the fresh one on detail.
func TestItemsRuntimeListMatchesDetailOnOutOfOrderRetransmission(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)
	_, _ = ready(t, s)

	sum := func(model string, at time.Time, digest string, size int64, id string) p.Event {
		text, err := json.Marshal(p.JournalSummary{
			Version: 1, Session: "team-reorder", Member: "w1", Role: "worker",
			Launch: 1, Attempt: 1, Instance: "inst-1", CLI: "codex", Model: model,
			StartedAt: at.UTC().Format(time.RFC3339Nano), EndedAt: at.UTC().Add(time.Minute).Format(time.RFC3339Nano), Outcome: "ok",
			Files: []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: size}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p.Event{ID: id, Time: at.UTC().Format(time.RFC3339Nano),
			Agent: "w1", Role: "worker", Kind: p.JournalKind, Text: string(text)}
	}
	// Write order is file order: the stale summary lands second even though
	// its event time is earlier. The usage originals both exist.
	staleDigest, staleSize := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Facts: func() []usage.Fact {
			f := factPtr()
			f.NativeSessionID, f.RequestID, f.Model = "cli-reorder", "req-gpt-old", "gpt-old"
			f.InputTokens = int64p(1)
			return []usage.Fact{f}
		}(),
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	freshDigest, freshSize := itemUsageOriginal(t, s, "demo", "opaque", p.JournalUsage{
		Facts: func() []usage.Fact {
			f := factPtr()
			f.NativeSessionID, f.RequestID, f.Model = "cli-reorder", "req-gpt-new", "gpt-new"
			f.InputTokens = int64p(200)
			return []usage.Fact{f}
		}(),
		Counts: p.JournalUsageCounts{Requests: 1, Reported: 1},
	})
	itemWriteOnline(t, s, "demo", "opaque", "000", sum("gpt-new", base.Add(time.Minute), freshDigest, freshSize, "journal-reorder-new"))
	itemWriteOnline(t, s, "demo", "opaque", "001", sum("gpt-old", base, staleDigest, staleSize, "journal-reorder-old"))

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	u := it.Usage
	if u == nil || u.Requests != 1 || u.Reported != 1 || u.InputTokens == nil || *u.InputTokens != 200 {
		t.Fatalf("list kept the stale retransmission: %+v", u)
	}
	// The detail read — Logs' time-sorted record through the same
	// readTeamLaunches dedup — must agree with the list exactly.
	es, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"})
	if err != nil {
		t.Fatalf("detail log read: %v", err)
	}
	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, "demo", "opaque")
	if len(launches) != 1 || launches[0].digest != freshDigest {
		t.Fatalf("detail did not keep the newest launch summary: %+v", launches)
	}
	detail := usageSummaryFor(entries, gaps, nil)
	if detail.Requests != u.Requests || detail.Reported != u.Reported ||
		(detail.InputTokens == nil) != (u.InputTokens == nil) ||
		(u.InputTokens != nil && *detail.InputTokens != *u.InputTokens) ||
		len(detail.Gaps) != len(u.Gaps) {
		t.Fatalf("list and detail disagree: list %+v detail %+v", u, detail)
	}
	if len(u.Gaps) != 0 {
		t.Fatalf("retransmission invented gaps: %+v", u.Gaps)
	}
}

// An archive whose header names another scope serves nothing from its
// foreign content — and says so: the issue keeps a bounded gap and its
// start reason stays archive-unreadable, never a masquerading "unstarted".
func TestItemsRuntimeForeignArchiveHeaderIsABoundedGap(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	base := time.Date(2026, 7, 14, 14, 0, 0, 0, time.UTC)
	s.now = runClock(base)

	foreignEvent := p.Event{
		ID: "foreign-start", Project: "other", Issue: "elsewhere",
		Time: base.Format(time.RFC3339Nano), Agent: "team", Role: "system",
		Kind: "start", Text: "foreign start",
	}
	foreign := issueArchive{
		Project: "other", Issue: "elsewhere", Phase: "compressed",
		Events: []p.Event{foreignEvent},
		Prints: map[string]string{"foreign-start": eventFingerprint(foreignEvent)},
	}
	dir := s.iaDir("demo", "opaque")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, issueArchiveFile)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	if err := json.NewEncoder(gz).Encode(foreign); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	it := itemsByProjectAndID(t, s, "demo")["demo#opaque"]
	if it.FirstStart != nil || it.StartMissing != p.StartMissingArchive {
		t.Fatalf("foreign archive header start reason: %+v %q", it.FirstStart, it.StartMissing)
	}
	if it.Usage == nil || len(it.Usage.Gaps) == 0 || it.Usage.Requests != 0 {
		t.Fatalf("foreign archive header read as a clean nothing: %+v", it.Usage)
	}
	if !startsWith(it.Usage.Gaps[0].Scope, "events:demo#opaque") {
		t.Fatalf("foreign archive gap scope: %+v", it.Usage.Gaps)
	}
	// Logs keeps its strict failure contract for the same scoped record.
	if _, err := s.LogsQuery(t.Context(), p.LogQuery{Project: "demo", Issue: "opaque"}); err == nil {
		t.Fatal("scoped Logs accepted a foreign archive header")
	}
}
