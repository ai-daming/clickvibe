package server

// Team-detail runtime projection tests (#832): through the real
// collaboration entry point, the response folds the shared runtime skeleton
// into the actual member projection — provable first start, per-member
// archived launch time, deduplicated reported usage with provenance, newest
// provable model (snapshot-current only, otherwise last-reported) — and a
// partial archive failure stays a bounded gap that never wipes the facts
// that did verify, never counts unreported as zero, and never invents a
// current model from a snapshot that does not prove one.

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

// runtimeFact builds one reported usage fact the Team's CLI would archive.
func runtimeFact(id, at, model, provider string, in, out int64) usage.Fact {
	return usage.Fact{
		CLI: "codex", NativeSessionID: "native-" + id, RequestID: id,
		Origin: usage.OriginNative, File: "native/session.jsonl", Line: 1,
		OccurredAt: at, Model: model, Provider: provider,
		InputTokens: int64p(in), OutputTokens: int64p(out),
	}
}

// runtimeLaunch archives one member launch: its usage.json original (or a
// dangling digest when broken, for the partial-failure path) plus its
// journal summary event, the way a Team does.
func runtimeLaunch(t *testing.T, s *Server, claim, project, issue, session, member, role, instance string, launch int, started, ended string, body []byte) {
	t.Helper()
	sum := p.JournalSummary{
		Version: 1, Session: session, Member: member, Role: role,
		Launch: launch, Attempt: 1, Instance: instance, CLI: "codex",
		StartedAt: started, EndedAt: ended, Outcome: "ok",
	}
	if body != nil {
		digest := fmt.Sprintf("%x", sha256.Sum256(body))
		adir := s.artifactDir(project, issue)
		if err := os.MkdirAll(adir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(adir, digest), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sum.Files = []p.JournalEntry{{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(body))}}
	} else {
		// The summary cites an original the archive cannot serve: the
		// partial-failure path.
		sum.Files = []p.JournalEntry{{Rel: p.JournalUsageName, Digest: strings.Repeat("0", 64), Size: 10}}
	}
	text, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), claim,
		p.Event{ID: "journal-" + member + "-" + fmt.Sprint(launch), Agent: member, Role: role,
			Kind: p.JournalKind, Text: string(text)}); err != nil {
		t.Fatal(err)
	}
}

// runtimeUsageBody marshals one launch's usage record.
func runtimeUsageBody(t *testing.T, facts []usage.Fact, requests, missing int) []byte {
	t.Helper()
	body, err := json.Marshal(p.JournalUsage{Facts: facts, Counts: p.JournalUsageCounts{Requests: requests, Reported: len(facts), Missing: missing}})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// TestCollaborationRuntimeProjectsActualMembers covers the real detail
// entry point: two workers with their own launches, a model switch across
// launches, a snapshot that proves only one member's current model, a
// true-zero report, an unreported launch and a partially unreadable launch.
// The runtime facts join the collaboration members by (session, member id),
// never merge by name, and the issue usage equals the list-side read over
// the same deduplicated entries.
func TestCollaborationRuntimeProjectsActualMembers(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	session := p.RunSession(j.Claim)
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "start", Agent: "team", Role: "system", Kind: "start", Text: "started", Session: session}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"dev", "api", "lost"} {
		if err := s.Log(t.Context(), j.Claim, p.Event{ID: "profile-" + id, Agent: id, Role: "worker", Kind: "profile", Session: session,
			Member: &p.MemberInstance{Specialist: "builtin", Name: id, Version: "v1"}}); err != nil {
			t.Fatal(err)
		}
	}
	// dev: two launches, model switched between them (60s + 90s = 150s).
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "dev", "worker", "inst-a", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:01:00Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-d1", "2026-03-01T02:00:30Z", "zai/glm-5.1", "zai", 100, 20)}, 1, 0))
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "dev", "worker", "inst-a", 2,
		"2026-03-01T02:02:00Z", "2026-03-01T02:03:30Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-d2", "2026-03-01T02:03:00Z", "zai/glm-5.3", "zai", 200, 40)}, 1, 0))
	// api: one true-zero reported request and one launch whose two requests
	// went unreported (missing count only, never a zero).
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "api", "worker", "inst-b", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:00:40Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-a1", "2026-03-01T02:00:20Z", "zai/glm-5.3", "zai", 0, 0)}, 1, 0))
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "api", "worker", "inst-b", 2,
		"2026-03-01T02:05:00Z", "2026-03-01T02:05:30Z",
		runtimeUsageBody(t, nil, 2, 2))
	// lost: a launch whose original cannot be served — a bounded gap, not
	// zero facts, and never a wipe of the facts above.
	runtimeLaunch(t, s, j.Claim, pr.Name, j.Issue.ID, session, "lost", "worker", "inst-c", 1,
		"2026-03-01T02:06:00Z", "2026-03-01T02:06:20Z", nil)

	// The live snapshot proves only dev's current model; api's snapshot
	// member carries no model, so api stays last-reported.
	snap := p.TeamSnapshot{
		Session: session, Instance: "0123456789abcdef",
		Members: []p.MemberSnapshot{
			{ID: "dev", Role: "worker", State: "running", Model: "zai/glm-5.3", Provider: "zai"},
			{ID: "api", Role: "worker", State: "running"},
		},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(j.Claim, strings.NewReader(string(raw)), "runner-token", "console-password")

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the detail serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	rt := rep.Runtime
	if rt == nil || rt.FirstStart == nil || rt.FirstStart.Kind != p.StartTeam || rt.FirstStart.Session != session {
		t.Fatalf("first start proven by the Team start event: %+v", rt)
	}
	if rt.StartMissing != "" || len(rt.Runs) != 1 || rt.Runs[0].Session != session {
		t.Fatalf("one run round from the start event: %+v", rt)
	}

	byMember := map[string]p.MemberFacts{}
	if len(rt.Members) != 3 {
		t.Fatalf("three actual members: %+v", rt.Members)
	}
	for _, m := range rt.Members {
		byMember[m.ID] = m
	}
	dev := byMember["dev"]
	if dev.Session != session || dev.Role != "worker" || dev.Seconds == nil || *dev.Seconds != 150 {
		t.Fatalf("dev's cumulative archived launch time: %+v", dev)
	}
	if dev.Usage == nil || dev.Usage.Requests != 2 || dev.Usage.Reported != 2 || dev.Usage.Missing != 0 ||
		dev.Usage.InputTokens == nil || *dev.Usage.InputTokens != 300 || dev.Usage.OutputTokens == nil || *dev.Usage.OutputTokens != 60 {
		t.Fatalf("dev's deduplicated usage: %+v", dev.Usage)
	}
	// Snapshot proves the current model only here.
	if dev.LatestModel == nil || dev.LatestModel.Source != p.ModelSourceSnapshot ||
		dev.LatestModel.Model != "zai/glm-5.3" || dev.LatestModel.Session != session || dev.LatestModel.Instance != "0123456789abcdef" {
		t.Fatalf("dev's snapshot-current model: %+v", dev.LatestModel)
	}
	api := byMember["api"]
	if api.Seconds == nil || *api.Seconds != 70 {
		t.Fatalf("api's cumulative launch time: %+v", api)
	}
	// The zero-token report stays a true zero (its measured zero token sum
	// is served as a zero, not nil); the two unreported stay missing, never
	// zero and never folded into the true zero.
	if api.Usage == nil || api.Usage.Requests != 3 || api.Usage.Reported != 0 || api.Usage.TrueZero != 1 || api.Usage.Missing != 2 {
		t.Fatalf("api's reported/true-zero/missing split: %+v", api.Usage)
	}
	if api.Usage.InputTokens == nil || *api.Usage.InputTokens != 0 || api.Usage.OutputTokens == nil || *api.Usage.OutputTokens != 0 {
		t.Fatalf("the true zero keeps its measured zero sum: %+v", api.Usage)
	}
	// No snapshot model for api: the newest reported model stands as
	// last-reported, never as current.
	if api.LatestModel == nil || api.LatestModel.Source != p.ModelSourceReported ||
		api.LatestModel.Model != "zai/glm-5.3" || api.LatestModel.OccurredAt != "2026-03-01T02:00:20Z" {
		t.Fatalf("api's last-reported model: %+v", api.LatestModel)
	}
	lost := byMember["lost"]
	if lost.Seconds == nil || *lost.Seconds != 20 {
		t.Fatalf("lost's launch span stays provable from the summary: %+v", lost)
	}
	if lost.Usage != nil {
		t.Fatalf("an unreadable original proves no archived requests — absence, not a zero row: %+v", lost.Usage)
	}
	// The partial failure stays visible as a gap scoped to the launch, and
	// the verified facts above are untouched by it.
	if len(rt.Usage.Gaps) != 1 || !strings.Contains(rt.Usage.Gaps[0].Scope, "journal:") {
		t.Fatalf("the unreadable launch is a bounded gap: %+v", rt.Usage.Gaps)
	}

	// Consistency with the list-side read: the issue usage aggregates the
	// same deduplicated entries, so the whole-issue summary equals the rows
	// in the detail report and the sum of the member summaries — every
	// entry belongs to exactly one actual member and nothing is averaged
	// or split.
	es, err := s.Logs(t.Context(), pr.Name, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	entries, launches, gaps := s.teamUsageFromEvents(t.Context(), es, pr.Name, j.Issue.ID)
	whole := usageSummaryFor(entries, gaps, nil)
	if len(launches) != 5 {
		t.Fatalf("five deduplicated launches: %d", len(launches))
	}
	rowRequests := 0
	for _, row := range rt.Usage.Rows {
		rowRequests += row.Requests
	}
	if rowRequests != int(whole.Requests) {
		t.Fatalf("issue report rows disagree with the deduplicated read: %+v vs %+v", rt.Usage.Rows, whole)
	}
	total := 0
	for _, m := range rt.Members {
		if m.Usage != nil {
			total += int(m.Usage.Requests)
		}
	}
	if total != int(whole.Requests) {
		t.Fatalf("member summaries must cover the issue's requests without splitting: %d vs %d", total, whole.Requests)
	}
	if rt.Usage.Gaps == nil && len(gaps) != 0 || len(rt.Usage.Gaps) != len(gaps) {
		t.Fatalf("gaps pass through to the issue read: %+v vs %+v", rt.Usage.Gaps, gaps)
	}
	// Every served detail keeps its archived provenance.
	for _, d := range rt.Usage.Details {
		if d.RecordEventID == "" || d.RecordDigest == "" || d.RecordRel != p.JournalUsageName {
			t.Fatalf("detail lost its call provenance: %+v", d)
		}
	}
}

// TestCollaborationRuntimeReclaimSeparatesRunsAndModels: a re-claim mints a
// new session; both runs' same-named workers stay separate members with
// their own time, usage and model facts. A snapshot bound to the current
// run marks only that run's member current — the earlier run's member keeps
// last-reported — and once the lease is released the snapshot proves no
// model at all: every member falls back to last-reported.
func TestCollaborationRuntimeReclaimSeparatesRunsAndModels(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j1, _ := ready(t, s)
	session1 := p.RunSession(j1.Claim)
	if err := s.Log(t.Context(), j1.Claim, p.Event{ID: "start1", Agent: "team", Role: "system", Kind: "start", Session: session1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j1.Claim, p.Event{ID: "profile1", Agent: "dev", Role: "worker", Kind: "profile", Session: session1,
		Member: &p.MemberInstance{Specialist: "designer", Name: "dev", Version: "v1"}}); err != nil {
		t.Fatal(err)
	}
	runtimeLaunch(t, s, j1.Claim, pr.Name, j1.Issue.ID, session1, "dev", "worker", "inst-1", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:00:30Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-1", "2026-03-01T02:00:10Z", "zai/glm-5.1", "zai", 10, 1)}, 1, 0))
	// The first run's lease expires unclaimed (a run may also simply die):
	// no settlement, the issue stays open for the re-claim.
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	j2, err := s.Claim(t.Context())
	if err != nil || j2.Claim == "" || j2.Issue.ID != j1.Issue.ID {
		t.Fatalf("the issue re-claims: %+v %v", j2, err)
	}
	session2 := p.RunSession(j2.Claim)
	if err := s.Log(t.Context(), j2.Claim, p.Event{ID: "start2", Agent: "team", Role: "system", Kind: "start", Session: session2}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j2.Claim, p.Event{ID: "profile2", Agent: "dev", Role: "worker", Kind: "profile", Session: session2,
		Member: &p.MemberInstance{Specialist: "designer", Name: "dev", Version: "v1"}}); err != nil {
		t.Fatal(err)
	}
	runtimeLaunch(t, s, j2.Claim, pr.Name, j2.Issue.ID, session2, "dev", "worker", "inst-2", 1,
		"2026-03-01T03:00:00Z", "2026-03-01T03:01:00Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-2", "2026-03-01T03:00:30Z", "zai/glm-5.3", "zai", 20, 2)}, 1, 0))
	// The current run's snapshot proves dev's current model — bound to
	// session2, so the same-named member of session1 is not marked.
	snap := p.TeamSnapshot{Session: session2, Members: []p.MemberSnapshot{
		{ID: "dev", Role: "worker", State: "running", Model: "zai/glm-5.3", Provider: "zai"},
	}}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(j2.Claim, strings.NewReader(string(raw)), "runner-token", "console-password")

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j2.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the detail serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	rt := rep.Runtime
	if rt == nil || rt.FirstStart == nil || rt.FirstStart.StartedAt.IsZero() || rt.FirstStart.Session != session1 {
		t.Fatalf("the issue's first start is the earliest Team start, not the re-claim: %+v", rt.FirstStart)
	}
	if len(rt.Runs) != 2 {
		t.Fatalf("both run rounds show: %+v", rt.Runs)
	}
	if len(rt.Members) != 2 {
		t.Fatalf("same-named members of the two runs stay separate: %+v", rt.Members)
	}
	for _, m := range rt.Members {
		switch m.Session {
		case session1:
			if m.Seconds == nil || *m.Seconds != 30 {
				t.Fatalf("the old run's member keeps its own time: %+v", m)
			}
			if m.LatestModel == nil || m.LatestModel.Source != p.ModelSourceReported || m.LatestModel.Model != "zai/glm-5.1" {
				t.Fatalf("the old run's member stays last-reported, never the live snapshot's current: %+v", m.LatestModel)
			}
		case session2:
			if m.Seconds == nil || *m.Seconds != 60 {
				t.Fatalf("the current run's member keeps its own time: %+v", m)
			}
			if m.LatestModel == nil || m.LatestModel.Source != p.ModelSourceSnapshot || m.LatestModel.Model != "zai/glm-5.3" {
				t.Fatalf("only the snapshot's own run reads as current: %+v", m.LatestModel)
			}
		default:
			t.Fatalf("unknown run in the member projection: %+v", m)
		}
	}

	// Release: the snapshot is gone with the lease, so no model reads as
	// current anymore — every member falls back to last-reported.
	if err := s.Finish(t.Context(), j2.Claim, p.Result{Status: "no_changes", Summary: "done"}); err != nil {
		t.Fatal(err)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j2.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the finished run still serves: %d %s", w.Code, w.Body.String())
	}
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.Snapshot != nil {
		t.Fatalf("no lease, no snapshot: %+v", rep.Snapshot)
	}
	for _, m := range rep.Runtime.Members {
		if m.LatestModel == nil || m.LatestModel.Source != p.ModelSourceReported {
			t.Fatalf("without a live snapshot nothing is current: %+v", m.LatestModel)
		}
	}
}

// TestCollaborationRuntimeStaleSnapshotLaunchGapsAndJournalOnlyMembers:
// a re-lease receives the previous run's session snapshot through the real
// tick entry (setSnapshot cleans fields but never re-verifies the session)
// — it must mark no member current; inside the active run's own snapshot a
// member explicitly idle proves no live model; a launch whose end is
// unprovable contributes no time but stays a stated Runtime gap beside the
// proven spans; sub-second spans accumulate before converting to seconds;
// and a CLI launch whose member has no profile events is still a runtime
// member with its own facts.
func TestCollaborationRuntimeStaleSnapshotLaunchGapsAndJournalOnlyMembers(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j1, _ := ready(t, s)
	session1 := p.RunSession(j1.Claim)
	if err := s.Log(t.Context(), j1.Claim, p.Event{ID: "start1", Agent: "team", Role: "system", Kind: "start", Session: session1}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j1.Claim, p.Event{ID: "profile1", Agent: "dev", Role: "worker", Kind: "profile", Session: session1,
		Member: &p.MemberInstance{Specialist: "designer", Name: "dev", Version: "v1"}}); err != nil {
		t.Fatal(err)
	}
	runtimeLaunch(t, s, j1.Claim, pr.Name, j1.Issue.ID, session1, "dev", "worker", "inst-1", 1,
		"2026-03-01T02:00:00Z", "2026-03-01T02:00:30Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-1", "2026-03-01T02:00:10Z", "zai/glm-5.1", "zai", 10, 1)}, 1, 0))
	// The first run's lease expires; the issue re-claims into a new session.
	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	j2, err := s.Claim(t.Context())
	if err != nil || j2.Claim == "" || j2.Issue.ID != j1.Issue.ID {
		t.Fatalf("the issue re-claims: %+v %v", j2, err)
	}
	session2 := p.RunSession(j2.Claim)
	if err := s.Log(t.Context(), j2.Claim, p.Event{ID: "start2", Agent: "team", Role: "system", Kind: "start", Session: session2}); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(t.Context(), j2.Claim, p.Event{ID: "profile2", Agent: "dev", Role: "worker", Kind: "profile", Session: session2,
		Member: &p.MemberInstance{Specialist: "designer", Name: "dev", Version: "v1"}}); err != nil {
		t.Fatal(err)
	}
	// dev (current run): one complete 30s launch and one whose end is
	// unprovable — the proven span keeps its time, the broken one stays a
	// stated gap and contributes none.
	runtimeLaunch(t, s, j2.Claim, pr.Name, j2.Issue.ID, session2, "dev", "worker", "inst-2", 1,
		"2026-03-01T03:00:00Z", "2026-03-01T03:00:30Z",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-2", "2026-03-01T03:00:20Z", "zai/glm-5.3", "zai", 20, 2)}, 1, 0))
	runtimeLaunch(t, s, j2.Claim, pr.Name, j2.Issue.ID, session2, "dev", "worker", "inst-2", 2,
		"2026-03-01T03:01:00Z", "",
		runtimeUsageBody(t, []usage.Fact{runtimeFact("req-3", "2026-03-01T03:01:10Z", "zai/glm-5.2", "zai", 30, 3)}, 1, 0))
	// cli (current run): a CLI archive that proves Session+Member but never
	// registered a profile event — still a runtime member with its own
	// facts; its two sub-second spans accumulate to one whole second where
	// per-span truncation would have lost both.
	for i, span := range [][2]string{
		{"2026-03-01T03:02:00.400Z", "2026-03-01T03:02:01Z"},
		{"2026-03-01T03:02:02.400Z", "2026-03-01T03:02:03Z"},
	} {
		runtimeLaunch(t, s, j2.Claim, pr.Name, j2.Issue.ID, session2, "cli", "worker", "inst-3", i+1,
			span[0], span[1],
			runtimeUsageBody(t, []usage.Fact{runtimeFact(fmt.Sprintf("req-c%d", i), "2026-03-01T03:02:00.500Z", "zai/glm-5.1", "zai", 5, 1)}, 1, 0))
	}

	// The old run's session snapshot arrives through the real tick entry
	// after the re-lease: accepted as the lease's observation, but bound to
	// a session that is no longer active, so it must mark no one current.
	stale, err := json.Marshal(p.TeamSnapshot{Session: session1, Members: []p.MemberSnapshot{
		{ID: "dev", Role: "worker", State: "running", Model: "zai/glm-5.1", Provider: "zai"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(j2.Claim, strings.NewReader(string(stale)), "runner-token", "console-password")
	// The active run's own snapshot: dev is explicitly idle (no live model
	// from it), cli is running.
	live, err := json.Marshal(p.TeamSnapshot{Session: session2, Members: []p.MemberSnapshot{
		{ID: "dev", Role: "worker", State: "idle", Model: "zai/glm-5.9", Provider: "zai"},
		{ID: "cli", Role: "worker", State: "running", Model: "zai/glm-5.8", Provider: "zai"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(j2.Claim, strings.NewReader(string(live)), "runner-token", "console-password")

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j2.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the detail serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	rt := rep.Runtime
	if rt == nil || rep.Snapshot == nil || rep.Snapshot.Session != session2 {
		t.Fatalf("the active run's snapshot is the served observation: %+v", rep.Snapshot)
	}
	byMember := map[string]p.MemberFacts{}
	for _, m := range rt.Members {
		byMember[m.Session+"/"+m.ID] = m
	}
	dev := byMember[session2+"/dev"]
	if dev.ID == "" {
		t.Fatalf("the current run's dev projects: %+v", rt.Members)
	}
	if dev.Seconds == nil || *dev.Seconds != 30 {
		t.Fatalf("only the provable span counts; the broken one contributes no time: %+v", dev)
	}
	// The stale old-session snapshot and the idle snapshot member both fail
	// to prove a live model: dev stays last-reported at its newest report.
	if dev.LatestModel == nil || dev.LatestModel.Source != p.ModelSourceReported ||
		dev.LatestModel.Model != "zai/glm-5.2" || dev.LatestModel.OccurredAt != "2026-03-01T03:01:10Z" ||
		dev.LatestModel.Instance != "inst-2" {
		t.Fatalf("a stale old-session or idle-state snapshot proves no current model: %+v", dev.LatestModel)
	}
	// The journal-only member exists in the runtime projection with its own
	// accumulated time (0.6s + 0.6s → 1s, one conversion) and usage.
	cli := byMember[session2+"/cli"]
	if cli.ID == "" || cli.Session != session2 || cli.Role != "worker" {
		t.Fatalf("a launch-proven member without profile events still projects: %+v", rt.Members)
	}
	if cli.Seconds == nil || *cli.Seconds != 1 {
		t.Fatalf("sub-second spans accumulate before converting to seconds: %+v", cli)
	}
	if cli.Usage == nil || cli.Usage.Requests != 2 {
		t.Fatalf("the journal-only member keeps its usage: %+v", cli.Usage)
	}
	// The active run's snapshot still proves the running member's current
	// model, tied to its own run.
	if cli.LatestModel == nil || cli.LatestModel.Source != p.ModelSourceSnapshot ||
		cli.LatestModel.Model != "zai/glm-5.8" || cli.LatestModel.Session != session2 {
		t.Fatalf("the running snapshot member reads as current: %+v", cli.LatestModel)
	}
	// The unprovable launch span stays a stated Runtime gap beside the
	// proven time, never silently dropped.
	if len(rt.Gaps) != 1 || !strings.HasPrefix(rt.Gaps[0].Scope, "journal:") || rt.Gaps[0].From == "" || rt.Gaps[0].To != "" {
		t.Fatalf("the missing-time launch is a bounded Runtime gap: %+v", rt.Gaps)
	}
	// The old run's member keeps its own facts, untouched by the new run.
	old := byMember[session1+"/dev"]
	if old.ID == "" || old.Seconds == nil || *old.Seconds != 30 {
		t.Fatalf("the old run's member keeps its own time: %+v", old)
	}
}

// TestCollaborationRuntimeUnstartedAndNoUsage: a claimed issue whose team
// never started and never archived a launch states the missing reason —
// never a fabricated start, a zero or a member — and an empty issue usage
// read with no gaps stays explicit rather than absent.
func TestCollaborationRuntimeUnstartedAndNoUsage(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	_ = j
	w := collaborationGet(t, s, "admin", "pass", pr.Name, "opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("the detail serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	rt := rep.Runtime
	if rt == nil {
		t.Fatal("the runtime read is part of the response")
	}
	if rt.FirstStart != nil || rt.StartMissing != p.StartMissingUnstarted {
		t.Fatalf("never started is stated, not fabricated: %+v", rt.FirstStart)
	}
	if len(rt.Runs) != 0 || len(rt.Members) != 0 {
		t.Fatalf("no run round or member is provable: %+v", rt)
	}
	if rt.Usage == nil || len(rt.Usage.Rows) != 0 || len(rt.Usage.Gaps) != 0 {
		t.Fatalf("the empty usage read stays explicit: %+v", rt.Usage)
	}
}
