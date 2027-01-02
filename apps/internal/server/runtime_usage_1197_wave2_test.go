package server

// Issue #1197 wave 2 acceptance on the real HTTP router: two Runners using
// the same-named model stay two facts (exact runner/scope, never a
// cross-runner fallback); the live refresh serves runners/teams/defaults
// without touching the archive and states the executions source stale;
// history=1 independently refreshes the executions with one execution per
// launch lineage — rate-limited switch, cooldown skip and all-failed stay
// three distinguishable outcomes, retries stay attempts, request anchors
// stay per-record — and joins each live member with its last archived
// credential fact. Sources fail independently: a broken defaults read and
// an unreadable plan store degrade only their own scope. An ordinary
// caller gets 401 and nothing else.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

const (
	rt1197RunnerA = "0123456789abcdef"
	rt1197RunnerB = "fedcba9876543210"
	rt1197Session = "sess-1197"
	rt1197InstA   = "inst-a"
	rt1197Plan    = "Pro 计划"
)

// rt1197Cred builds a derived credential ID in the exact wire shape
// (versioned prefix + 64 lowercase hex).
func rt1197Cred(n string) string {
	return p.CredentialIDPrefix + "-" + strings.Repeat("ab"+n, 32)[:64]
}

func rt1197Fact(sess, req string) usage.Fact {
	f := selTestFact(sess, req)
	f.OccurredAt = "2026-03-01T10:05:00+08:00"
	return f
}

// rt1197Report is one runner's credential report: the same-named model on
// both runners, a different credential per runner.
func rt1197Report(node, credID string) string {
	return fmt.Sprintf(`{"node":%q,"usages":[{"scope":"device","role":"worker","candidates":[`+
		`{"position":0,"model":"same-model","cli":"codex","provider":"openai",`+
		`"credential":{"state":"identified","subject":"api-key","id":%q}}]}]}`, node, credID)
}

func rt1197Selection(launch, attempt int, member, inst, kind, outcome, credID string, occurred string) p.CredentialSelection {
	s := p.CredentialSelection{
		Source: p.CredentialSourceTeam,
		ID:     fmt.Sprintf("sel-1197-%d-%d", launch, attempt),
		Launch: p.JournalUsageLaunch{
			Session: rt1197Session, Member: member, Delegation: 0,
			Launch: launch, Attempt: attempt, Instance: inst,
		},
		Kind:              kind,
		CandidatePosition: attempt - 1,
		Credential: p.CredentialRef{
			State: p.CredentialStateIdentified, Subject: p.CredentialSubjectAPIKey, ID: credID,
		},
		CLI: "codex", Provider: "openai", Model: "same-model",
		Outcome:      outcome,
		Project:      "demo",
		Device:       rt1197RunnerA,
		RecordChannel: p.CredentialSourceTeam,
		RecordKey:    rt1197Session,
		OccurredAt:   occurred,
	}
	return s
}

func rt1197Summary(launch, attempt int, member, inst string) p.JournalSummary {
	return p.JournalSummary{
		Version: 1, Session: rt1197Session, Member: member, Role: "worker",
		Delegation: 0, Launch: launch, Attempt: attempt, Instance: inst,
		CLI: "codex", Model: "same-model",
		StartedAt: "2026-03-01T02:00:00Z", EndedAt: "2026-03-01T02:06:00Z",
		Outcome: "ok",
	}
}

// rt1197Fixture builds the shared environment: two runners reporting the
// same-named model, one confirmed plan over runner A's credential, one
// live team with three members and the archived executions.
func rt1197Fixture(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	s, h := credentialEnvToken(t, credentialRunnerToken, "")

	// The live team is claimed first: no model requirement exists at claim
	// time, so the plain fixture claims cleanly; the current-config
	// defaults are read-time facts and are configured afterwards.
	// Two runners, same-named model, different credentials.
	addCapableRunner(t, s, rt1197RunnerA, map[string][]string{
		p.IdentityCLICodex: {"same-model", "proj-x", "ident-x", "local-x"}})
	addCapableRunner(t, s, rt1197RunnerB, map[string][]string{
		p.IdentityCLICodex: {"same-model", "proj-x", "ident-x", "local-x"}})

	job, _ := ready(t, s)

	// Current-config defaults: a project default, plus a local identity
	// with its own model (worker) and one without (worker-3).
	if _, err := s.SetProjectDefaultModel("demo", &p.IdentityModel{CLI: p.CLIToolCodex, Model: "proj-x"}); err != nil {
		t.Fatal(err)
	}
	// The canonical "worker" identity exists globally; a custom global
	// identity carries its own model for the identity-tier case.
	if _, err := s.CreateGlobalIdentity(p.TeamIdentity{
		ID: "ident-worker", Name: "Ident Worker", Role: p.IdentityRoleWorker, Prompt: "iw",
		Model: &p.IdentityModel{CLI: p.IdentityCLICodex, Model: "ident-x"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateProjectLocalIdentity("demo", p.TeamIdentity{
		ID: "worker-3", Name: "Worker 3", Role: p.IdentityRoleWorker, Prompt: "w3",
	}); err != nil {
		t.Fatal(err)
	}
	// A project-exclusive identity IS the project's concrete identity: its
	// own model is the most specific tier (identity) per the shipped fold.
	if _, err := s.CreateProjectLocalIdentity("demo", p.TeamIdentity{
		ID: "worker-4", Name: "Worker 4", Role: p.IdentityRoleWorker, Prompt: "w4",
		Model: &p.IdentityModel{CLI: p.IdentityCLICodex, Model: "local-x"},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ node, cred string }{
		{rt1197RunnerA, rt1197Cred("a")}, {rt1197RunnerB, rt1197Cred("b")},
	} {
		w := credentialReq(t, h, "POST", p.CredentialReportPath, rt1197Report(tc.node, tc.cred),
			credentialRunnerToken, map[string]string{"X-ClickVibe-Runner-ID": tc.node})
		if w.Code != http.StatusOK {
			t.Fatalf("credential report %s: %d %s", tc.node, w.Code, w.Body.String())
		}
	}

	// One confirmed plan over runner A's credential only.
	w := planPut(t, h, ModelQuotaPlanCommand{Revision: 0, Action: ModelQuotaPlanActionConfirm,
		CredentialIDs: []string{rt1197Cred("a")}, Name: rt1197Plan})
	if w.Code != http.StatusOK {
		t.Fatalf("confirm plan: %d %s", w.Code, w.Body.String())
	}

	// The live team: one lease with a three-member snapshot on runner A.
	s.leases.Lock()
	if l := s.active[job.Claim]; l != nil {
		l.RunnerID, l.RunnerName, l.Started = rt1197RunnerA, "runner-a", true
	}
	s.leases.Unlock()
	snap := p.TeamSnapshot{
		Session: rt1197Session, Instance: rt1197RunnerA,
		Members: []p.MemberSnapshot{
			{ID: "worker", Role: "worker", State: "running", Model: "actual-x", Provider: "actual-p"},
			{ID: "ident-worker", Role: "worker", State: "running"},
			{ID: "worker-4", Role: "worker", State: "idle"},
			{ID: "worker-2", Role: "worker", State: "running"},
			{ID: "worker-3", Role: "worker", State: "idle"},
			{ID: "ghost", Role: "worker", State: "idle"},
		},
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	s.setSnapshot(job.Claim, strings.NewReader(string(raw)), "", "")

	// Archived executions, all on one issue of demo:
	//  - launch 7 (worker): primary failed with a recorded 429, backup
	//    succeeded — one execution, two attempts, plan-cited credential.
	//  - launch 8 (worker-2): primary in cooldown, backup skipped in —
	//    cooldown-skip evidence, never a failure-switch.
	//  - launch 9 (worker-3, other instance): every candidate failed, the
	//    cause never classified — generic error, outcome failed.
	//  - launch 10: a summary citing a selection original whose bytes never
	//    landed — a bounded gap, and no execution.
	anchor := rt1197Fact(rt1197Session, "req-7b")
	rt1197Archive(t, s, job, rt1197Summary(7, 1, "worker", rt1197InstA),
		rt1197Selection(7, 1, "worker", rt1197InstA, p.CredentialSelectionInitial,
			p.CredentialOutcomeFailed, rt1197Cred("a"), "2026-03-01T02:00:00Z"),
		`{"version":1,"requests":1,"reported":0,"missing":1}`, nil)
	rt1197Archive(t, s, job, rt1197Summary(7, 2, "worker", rt1197InstA),
		func() p.CredentialSelection {
			sel := rt1197Selection(7, 2, "worker", rt1197InstA, p.CredentialSelectionFailureSwitch,
				p.CredentialOutcomeConfirmed, rt1197Cred("a"), "2026-03-01T02:05:00Z")
			sel.CandidatePosition = 1
			sel.PreviousProvider, sel.PreviousModel = "openai", "same-model"
			sel.SwitchReason = "rate_limit: upstream 429"
			reqs := 1
			sel.Requests, sel.Reported = &reqs, 1
			sel.RequestKeys = []string{anchor.Key()}
			return sel
		}(),
		string(runtimeUsageBody(t, []usage.Fact{anchor}, 1, 0)), []usage.Fact{anchor})
	rt1197Archive(t, s, job, rt1197Summary(8, 1, "worker-2", rt1197InstA),
		func() p.CredentialSelection {
			sel := rt1197Selection(8, 1, "worker-2", rt1197InstA, p.CredentialSelectionCooldownSkip,
				p.CredentialOutcomeUnreported, rt1197Cred("b"), "2026-03-01T02:02:00Z")
			sel.CandidatePosition = 1
			sel.Credential = p.CredentialRef{State: p.CredentialStateIdentified, Subject: p.CredentialSubjectAPIKey, ID: rt1197Cred("b")}
			sel.Skipped = []p.CredentialSkip{{Position: 0, Reason: "cooling down until 02:05 after 429"}}
			sel.Device = rt1197RunnerB
			return sel
		}(),
		`{"version":1,"requests":1,"reported":0}`, nil)
	rt1197Archive(t, s, job, rt1197Summary(9, 1, "worker-3", "inst-b"),
		rt1197Selection(9, 1, "worker-3", "inst-b", p.CredentialSelectionInitial,
			p.CredentialOutcomeFailed, rt1197Cred("b"), "2026-03-01T02:03:00Z"),
		`{"version":1,"requests":1,"reported":0}`, nil)
	rt1197Archive(t, s, job, rt1197Summary(9, 2, "worker-3", "inst-b"),
		func() p.CredentialSelection {
			sel := rt1197Selection(9, 2, "worker-3", "inst-b", p.CredentialSelectionFailureSwitch,
				p.CredentialOutcomeFailed, rt1197Cred("b"), "2026-03-01T02:04:00Z")
			sel.CandidatePosition = 1
			sel.PreviousProvider, sel.PreviousModel = "openai", "same-model"
			return sel
		}(),
		`{"version":1,"requests":1,"reported":0}`, nil)
	// The gap launch: a summary citing a selection original whose bytes
	// never landed — bounded gap, no execution.
	rt1197ArchiveMissing(t, s, job, rt1197Summary(10, 1, "ghost", rt1197InstA))

	// Rotation conflict: two records of one lineage citing the SAME request
	// key — the request's attribution stays unknown for both, so neither
	// attempt's plan may reach the row.
	rot := rt1197Fact(rt1197Session, "req-rot")
	for i, launch := range []int{11, 12} {
		cred := []string{rt1197Cred("a"), rt1197Cred("b")}[i]
		rt1197Archive(t, s, job, rt1197Summary(launch, 1, "rot", rt1197InstA),
			func() p.CredentialSelection {
				sel := rt1197Selection(launch, 1, "rot", rt1197InstA, p.CredentialSelectionInitial,
					p.CredentialOutcomeUnreported, cred, "2026-03-01T02:07:00Z")
				reqs := 1
				sel.Requests, sel.Reported = &reqs, 1
				sel.RequestKeys = []string{rot.Key()}
				return sel
			}(),
			string(runtimeUsageBody(t, []usage.Fact{rot}, 1, 0)), []usage.Fact{rot})
	}

	// Intake: its own source, its own record namespace, never a runner's.
	scope := p.IntakeScope{Project: "demo", Channel: "web", Conversation: "conv-1197"}
	isel := rt1197Selection(1, 1, "", "", p.CredentialSelectionInitial,
		p.CredentialOutcomeConfirmed, rt1197Cred("b"), "2026-03-01T03:00:00Z")
	isel.Source = p.CredentialSourceIntake
	isel.RecordChannel, isel.RecordConversation, isel.RecordKey = scope.Channel, scope.Conversation, "key-1197"
	isel.Device = ""
	ifact := rt1197Fact(rt1197Session, "req-intake")
	reqs := 1
	isel.Requests, isel.Reported = &reqs, 1
	isel.RequestKeys = []string{ifact.Key()}
	if err := s.ArchiveIntake(context.Background(), p.IntakeRecord{
		Scope: scope, Key: "key-1197", Kind: "call", Time: "2026-03-01T03:00:00Z",
		Call: &p.IntakeCall{Kind: "discussion", CLI: "codex", CredentialSelection: &isel,
			Facts: []usage.Fact{ifact}},
	}); err != nil {
		t.Fatal(err)
	}
	return s, h, job.Claim
}

// rt1197Archive stages one attempt's selection sidecar (behind the private
// admin ingress marker) and its usage record, then logs the citing journal
// summary — exactly the Team handoff's archival path.
func rt1197Archive(t *testing.T, s *Server, job p.Job, sum p.JournalSummary, sel p.CredentialSelection, usageBody string, facts []usage.Fact) {
	t.Helper()
	_ = facts
	adir := s.artifactDir("demo", job.Issue.ID)
	var cited []p.JournalEntry
	stage := func(rel, body string, private bool) {
		digest, m := stageOriginal(t, adir, body)
		if private {
			if err := persistOriginalVisibility(adir, digest, m); err != nil {
				t.Fatal(err)
			}
		}
		cited = append(cited, p.JournalEntry{Rel: rel, Digest: digest, Size: int64(len(body))})
		ev := p.Event{ID: fmt.Sprintf("rt1197-%s-%d-%d-%s", sum.Session, sum.Launch, sum.Attempt, rel),
			Agent: sum.Member, Role: sum.Role, Kind: p.OriginalKind, To: digest, Text: p.OriginalRel(digest)}
		if err := s.Log(t.Context(), job.Claim, ev); err != nil {
			t.Fatal(err)
		}
	}
	if sel.Source != "" {
		body, err := json.Marshal(sel)
		if err != nil {
			t.Fatal(err)
		}
		stage(p.CredentialSelectionName, string(body), true)
	}
	stage(p.JournalUsageName, usageBody, false)
	sum.Files = cited
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{ID: fmt.Sprintf("rt1197-jrnl-%s-%d-%d-%s", sum.Session, sum.Launch, sum.Attempt, sum.Instance),
		Agent: sum.Member, Role: sum.Role, Kind: p.JournalKind, Text: string(body)}
	if err := s.Log(t.Context(), job.Claim, e); err != nil {
		t.Fatal(err)
	}
}

// rt1197ArchiveMissing logs a summary whose selection citation points at a
// digest whose original never landed: a bounded gap, never an execution.
func rt1197ArchiveMissing(t *testing.T, s *Server, job p.Job, sum p.JournalSummary) {
	t.Helper()
	adir := s.artifactDir("demo", job.Issue.ID)
	usageBody := `{"version":1,"requests":1,"reported":0}`
	digest, _ := stageOriginal(t, adir, usageBody)
	sum.Files = []p.JournalEntry{
		{Rel: p.JournalUsageName, Digest: digest, Size: int64(len(usageBody))},
		{Rel: p.CredentialSelectionName, Digest: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef"},
	}
	body, err := json.Marshal(sum)
	if err != nil {
		t.Fatal(err)
	}
	e := p.Event{ID: fmt.Sprintf("rt1197-jrnl-%s-%d-%d-%s", sum.Session, sum.Launch, sum.Attempt, sum.Instance),
		Agent: sum.Member, Role: sum.Role, Kind: p.JournalKind, Text: string(body)}
	if err := s.Log(t.Context(), job.Claim, e); err != nil {
		t.Fatal(err)
	}
}

func rt1197Get(t *testing.T, h http.Handler, query string, basic bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, p.UsageRuntimePath+query, nil)
	if basic {
		r.SetBasicAuth("admin", "pass")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func rt1197Decode(t *testing.T, w *httptest.ResponseRecorder) p.UsageRuntimeReport {
	t.Helper()
	var report p.UsageRuntimeReport
	if err := json.Unmarshal(w.Body.Bytes(), &report); err != nil {
		t.Fatalf("decode: %v body %s", err, w.Body.String())
	}
	return report
}

func rt1197Source(t *testing.T, report p.UsageRuntimeReport, name string) p.UsageRuntimeSource {
	t.Helper()
	for _, src := range report.Sources {
		if src.Name == name {
			return src
		}
	}
	t.Fatalf("source %s missing: %+v", name, report.Sources)
	return p.UsageRuntimeSource{}
}

func rt1197FindMember(t *testing.T, report p.UsageRuntimeReport, id string) p.UsageRuntimeMember {
	t.Helper()
	for _, team := range report.Teams {
		for _, m := range team.Members {
			if m.ID == id {
				return m
			}
		}
	}
	t.Fatalf("member %s missing: %+v", id, report.Teams)
	return p.UsageRuntimeMember{}
}

func TestUsageRuntimeLive1197(t *testing.T) {
	t.Parallel()
	s, h, _ := rt1197Fixture(t)
	_ = s

	// An ordinary caller is refused outright, also with history=1.
	if w := rt1197Get(t, h, "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary live read: %d", w.Code)
	}
	if w := rt1197Get(t, h, "?history=1", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary history read: %d", w.Code)
	}

	// Live refresh: live/default sources only, executions stated stale.
	w := rt1197Get(t, h, "", true)
	if w.Code != http.StatusOK {
		t.Fatalf("live read: %d %s", w.Code, w.Body.String())
	}
	report := rt1197Decode(t, w)
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameRunners); src.State != p.UsageRuntimeSourceOK || src.UpdatedAt == "" {
		t.Fatalf("runners source: %+v", src)
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameDefaults); src.State != p.UsageRuntimeSourceOK {
		t.Fatalf("defaults source: %+v", src)
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); src.State != p.UsageRuntimeSourceStale || src.Detail == "" {
		t.Fatalf("executions source: %+v", src)
	}
	if len(report.Executions) != 0 {
		t.Fatalf("live read must not serve executions: %+v", report.Executions)
	}

	// Two runners, same-named model: each keeps its own exact report and
	// only runner A's credential carries the confirmed plan citation.
	if len(report.Runners) != 2 {
		t.Fatalf("runners: %+v", report.Runners)
	}
	credByRunner := map[string]string{}
	for _, rn := range report.Runners {
		if len(rn.Defaults) != 1 {
			t.Fatalf("runner %s defaults: %+v", rn.ID, rn.Defaults)
		}
		d := rn.Defaults[0]
		if d.Scope != p.CredentialScopeDevice || d.Role != p.CredentialRoleWorker {
			t.Fatalf("default scope/role: %+v", d)
		}
		if d.ReportedAt == "" {
			t.Fatalf("defaults reported_at missing: %+v", d)
		}
		if _, err := time.Parse(time.RFC3339, d.ReportedAt); err != nil {
			t.Fatalf("defaults reported_at: %q", d.ReportedAt)
		}
		if len(d.Candidates) != 1 || d.Candidates[0].Model != "same-model" {
			t.Fatalf("runner %s candidates: %+v", rn.ID, d.Candidates)
		}
		credByRunner[rn.ID] = d.Candidates[0].Credential.ID
		if rn.ID == rt1197RunnerA && d.Candidates[0].PlanName != rt1197Plan {
			t.Fatalf("runner A plan citation: %+v", d.Candidates[0])
		}
		if rn.ID == rt1197RunnerB && d.Candidates[0].PlanID != "" {
			t.Fatalf("runner B must stay unplanned: %+v", d.Candidates[0])
		}
	}
	if credByRunner[rt1197RunnerA] == credByRunner[rt1197RunnerB] {
		t.Fatalf("same-named model merged across runners: %+v", credByRunner)
	}

	// Members: current-default fold and live facts only — the live read
	// never carries an archived credential join.
	m := rt1197FindMember(t, report, "worker")
	if m.Default != "proj-x" || m.DefaultTier != p.UsageRuntimeTierProject {
		t.Fatalf("worker default: %+v", m)
	}
	if m.Model != "actual-x" || m.Provider != "actual-p" {
		t.Fatalf("worker live fact: %+v", m.MemberSnapshot)
	}
	if m.CredentialState != "" || m.CredentialID != "" || m.PlanID != "" {
		t.Fatalf("live read must not join archived credentials: %+v", m)
	}
	// A global identity's own model ranks under the project default in the
	// shipped fold (the same fold the claim gate freezes with): proj-x.
	if im := rt1197FindMember(t, report, "ident-worker"); im.Default != "proj-x" || im.DefaultTier != p.UsageRuntimeTierProject {
		t.Fatalf("ident-worker default: %+v", im)
	}
	if l4 := rt1197FindMember(t, report, "worker-4"); l4.Default != "local-x" || l4.DefaultTier != p.UsageRuntimeTierIdentity {
		t.Fatalf("worker-4 default: %+v", l4)
	}
	if m3 := rt1197FindMember(t, report, "worker-3"); m3.Default != "proj-x" || m3.DefaultTier != p.UsageRuntimeTierProject {
		t.Fatalf("worker-3 default: %+v", m3)
	}
	if m2 := rt1197FindMember(t, report, "worker-2"); m2.Default != "" || m2.DefaultTier != "" {
		t.Fatalf("worker-2 unknown default must stay empty: %+v", m2)
	}
}

func TestUsageRuntimeHistory1197(t *testing.T) {
	t.Parallel()
	s, h, _ := rt1197Fixture(t)
	_ = s
	w := rt1197Get(t, h, "?history=1", true)
	if w.Code != http.StatusOK {
		t.Fatalf("history read: %d %s", w.Code, w.Body.String())
	}
	report := rt1197Decode(t, w)
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); src.State != p.UsageRuntimeSourceOK {
		t.Fatalf("executions source: %+v", src)
	}

	// One execution per launch lineage. Launch 7: two attempts, the
	// switch-induced retry stays inside it, the final selection is the
	// succeeded backup, and the recorded 429 stays a rate limit.
	var exec7, exec8, exec9, execIntake *p.UsageRuntimeExecution
	for i := range report.Executions {
		e := &report.Executions[i]
		switch e.Selection.Launch.Launch {
		case 7:
			exec7 = e
		case 8:
			exec8 = e
		case 9:
			exec9 = e
		}
		if e.Selection.Source == p.CredentialSourceIntake {
			execIntake = e
		}
	}
	if exec7 == nil || exec8 == nil || exec9 == nil || execIntake == nil {
		t.Fatalf("executions: %+v", report.Executions)
	}
	if len(exec7.Attempts) != 2 {
		t.Fatalf("launch 7 attempts: %+v", exec7.Attempts)
	}
	if exec7.Attempts[0].Outcome != p.CredentialOutcomeFailed ||
		exec7.Selection.Outcome != p.CredentialOutcomeConfirmed {
		t.Fatalf("launch 7 outcomes: %+v", exec7.Attempts)
	}
	if exec7.Selection.Kind != p.CredentialSelectionFailureSwitch ||
		exec7.Selection.SwitchReason == "" {
		t.Fatalf("launch 7 switch evidence: %+v", exec7.Selection)
	}
	if exec7.FailureClass != p.UsageRuntimeFailureRateLimited {
		t.Fatalf("launch 7 class: %q", exec7.FailureClass)
	}
	// The retry never became a second switch record: the first attempt
	// stays a plain initial selection.
	if exec7.Attempts[0].Kind != p.CredentialSelectionInitial || exec7.Attempts[0].SwitchReason != "" {
		t.Fatalf("launch 7 first attempt: %+v", exec7.Attempts[0])
	}
	// Request anchors: per-record, union derivable, never rewritten.
	anchor := rt1197Fact(rt1197Session, "req-7b").Key()
	if len(exec7.Selection.RequestKeys) != 1 || exec7.Selection.RequestKeys[0] != anchor {
		t.Fatalf("launch 7 final anchors: %+v", exec7.Selection.RequestKeys)
	}
	if len(exec7.Attempts[0].RequestKeys) != 0 {
		t.Fatalf("launch 7 first attempt must keep its own (empty) anchors: %+v", exec7.Attempts[0].RequestKeys)
	}
	if exec7.PlanID == "" || exec7.PlanName != rt1197Plan {
		t.Fatalf("launch 7 plan citation: %q %q", exec7.PlanID, exec7.PlanName)
	}

	// Launch 8: cooldown skip is its own class with its own evidence.
	if exec8.Selection.Kind != p.CredentialSelectionCooldownSkip ||
		exec8.FailureClass != p.UsageRuntimeFailureCooldownSkipped ||
		len(exec8.Selection.Skipped) != 1 {
		t.Fatalf("launch 8: %+v class %q", exec8.Selection, exec8.FailureClass)
	}

	// Launch 9: all candidates failed, cause unclassified — generic error,
	// never upgraded to success, never re-labelled with an invented cause.
	if exec9.FailureClass != p.UsageRuntimeFailureError ||
		exec9.Selection.Outcome != p.CredentialOutcomeFailed {
		t.Fatalf("launch 9: class %q outcome %q", exec9.FailureClass, exec9.Selection.Outcome)
	}

	// Intake is its own source: same grouping, own record namespace, never
	// attached to a runner device.
	if execIntake.Selection.RecordChannel != "web" || execIntake.Selection.Device != "" {
		t.Fatalf("intake execution: %+v", execIntake.Selection)
	}
	for _, rn := range report.Runners {
		for _, d := range rn.Defaults {
			if d.Role == p.CredentialRoleIntake {
				t.Fatalf("intake must not hang on a runner: %+v", d)
			}
		}
	}

	// Member historical association: same proven project/issue/member,
	// last archived fact, distinct from the live snapshot.
	m := rt1197FindMember(t, report, "worker")
	if m.CredentialState != p.CredentialStateIdentified || m.CredentialID != rt1197Cred("a") || m.PlanID == "" {
		t.Fatalf("worker credential join: %+v", m)
	}
	if m.Model != "actual-x" {
		t.Fatalf("worker live fact must stay its own: %+v", m.MemberSnapshot)
	}
	if m2 := rt1197FindMember(t, report, "worker-2"); m2.CredentialID != rt1197Cred("b") {
		t.Fatalf("worker-2 credential join: %+v", m2)
	}
	if g := rt1197FindMember(t, report, "ghost"); g.CredentialState != "" || g.CredentialID != "" || g.CredentialReason != "" {
		t.Fatalf("ghost must stay unproven: %+v", g)
	}

	// The missing-selection launch is a bounded gap, never an execution and
	// never a silent skip.
	found := false
	for _, gap := range report.Gaps {
		if strings.Contains(gap.Scope, rt1197Session) {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing selection must surface as a gap: %+v", report.Gaps)
	}

	// The usage details still locate through the anchors: the exact deduped
	// request evidence the execution cites is the one /api/usage returns.
	// NOTE: an ordinary caller read (no admin context) — it keeps the
	// legacy payload: no credential attribution, no plan citation.
	rep, err := s.UsageQuery(t.Context(), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, d := range rep.Details {
		keys[d.Fact.Key()] = true
		if d.PlanID != "" || d.PlanName != "" || d.CredentialSelection != "" {
			t.Fatalf("ordinary details must stay unadorned: %+v", d)
		}
	}
	if !keys[anchor] {
		t.Fatalf("anchor key missing from usage details: %q in %+v", anchor, rep.Details)
	}

	// The admin read joins the confirmed plan per request through that
	// request's OWN attributed credential — the succeeded backup request
	// carries the plan; a request attributed to the unconfirmed credential
	// carries none; an unattributed request never inherits one.
	adminRep, err := s.UsageQuery(p.WithAdmin(t.Context(), "admin"), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	planByName := map[string]string{}
	for _, d := range adminRep.Details {
		k := d.Fact.Key()
		if k == anchor {
			if d.CredentialAttribution != p.CredentialAttributionKnown || d.PlanName != rt1197Plan || d.PlanID == "" {
				t.Fatalf("anchor detail plan: %+v", d)
			}
			planByName[k] = d.PlanName
		}
		if d.Fact.RequestID == "req-intake" && (d.PlanID != "" || d.PlanName != "") {
			t.Fatalf("unconfirmed credential must stay uncited: %+v", d)
		}
	}
	if planByName[anchor] != rt1197Plan {
		t.Fatalf("anchor plan citation missing: %+v", adminRep.Details)
	}

	// The rotation-conflicted request stays unknown and uncited — neither
	// attempt's plan may reach the row.
	for _, d := range adminRep.Details {
		if d.Fact.RequestID == "req-rot" {
			if d.CredentialAttribution != p.CredentialAttributionUnknown || d.PlanID != "" || d.PlanName != "" {
				t.Fatalf("rotation conflict must stay unknown and uncited: %+v", d)
			}
		}
	}

	// A failed plan read degrades to a bounded gap and uncited rows: the
	// requests, tokens and sources still return in full.
	if err := os.MkdirAll(filepath.Join(s.root, "model-quota-plans"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "model-quota-plans", "state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	brokenRep, err := s.UsageQuery(p.WithAdmin(t.Context(), "admin"), p.UsageQuery{Project: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if len(brokenRep.Details) != len(adminRep.Details) {
		t.Fatalf("plan failure must not drop rows: %d vs %d", len(brokenRep.Details), len(adminRep.Details))
	}
	gapped := false
	for _, gap := range brokenRep.Gaps {
		if gap.Scope == "model_quota_plans" {
			gapped = true
		}
	}
	if !gapped {
		t.Fatalf("plan failure must surface a bounded gap: %+v", brokenRep.Gaps)
	}
	for _, d := range brokenRep.Details {
		if d.PlanID != "" || d.PlanName != "" {
			t.Fatalf("plan failure must uncite every row: %+v", d)
		}
	}
}

func TestUsageRuntimeSourceFailure1197(t *testing.T) {
	t.Parallel()
	s, h, _ := rt1197Fixture(t)
	// The defaults source fails alone: the reports fact store is unreadable,
	// while the runners, teams and executions sources stay queryable.
	if err := os.RemoveAll(filepath.Join(s.root, "model-credentials")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.root, "model-credentials"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := rt1197Get(t, h, "?history=1", true)
	if w.Code != http.StatusOK {
		t.Fatalf("degraded read: %d %s", w.Code, w.Body.String())
	}
	report := rt1197Decode(t, w)
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameDefaults); src.State != p.UsageRuntimeSourceError || src.Detail == "" {
		t.Fatalf("defaults source: %+v", src)
	}
	for _, rn := range report.Runners {
		if len(rn.Defaults) != 0 {
			t.Fatalf("runner defaults must degrade with their source: %+v", rn)
		}
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameRunners); src.State != p.UsageRuntimeSourceOK {
		t.Fatalf("runners source: %+v", src)
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameTeams); src.State != p.UsageRuntimeSourceOK {
		t.Fatalf("teams source: %+v", src)
	}
	if src := rt1197Source(t, report, p.UsageRuntimeSourceNameExecutions); src.State != p.UsageRuntimeSourceOK || len(report.Executions) == 0 {
		t.Fatalf("executions source must survive: %+v n=%d", src, len(report.Executions))
	}

	// An unprovable member credential joins nothing: the archived facts
	// stayed readable, but the plan store is broken, so the plan citation
	// degrades to a bounded gap without losing the credential fact.
	if err := os.WriteFile(filepath.Join(s.root, "model-quota-plans", "state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	w = rt1197Get(t, h, "?history=1", true)
	if w.Code != http.StatusOK {
		t.Fatalf("plan-degraded read: %d %s", w.Code, w.Body.String())
	}
	report = rt1197Decode(t, w)
	m := rt1197FindMember(t, report, "worker")
	if m.CredentialID == "" || m.PlanID != "" {
		t.Fatalf("plan gap must not lose the credential fact: %+v", m)
	}
	plans := false
	for _, gap := range report.Gaps {
		if gap.Scope == "model_quota_plans" {
			plans = true
		}
	}
	if !plans {
		t.Fatalf("plan store failure must surface as a gap: %+v", report.Gaps)
	}
}

func TestRuntimeTierLabel1197(t *testing.T) {
	t.Parallel()
	if runtimeTierLabel(p.CredentialScopeIdentity, false) != p.UsageRuntimeTierIdentity ||
		runtimeTierLabel(p.CredentialScopeProject, false) != p.UsageRuntimeTierProject {
		t.Fatal("identity/project tier mapping")
	}
	if runtimeTierLabel(p.CredentialScopeDevice, true) != p.UsageRuntimeTierRunner {
		t.Fatal("configured runner tier must label runner")
	}
	if runtimeTierLabel(p.CredentialScopeDevice, false) != p.UsageRuntimeTierGlobal {
		t.Fatal("global fallback must label global")
	}
	if runtimeTierLabel(p.CredentialScopeUnknown, false) != "" {
		t.Fatal("unknown scope must label nothing")
	}
	if runtimeCauseClass("rate_limit: upstream 429") != p.UsageRuntimeFailureRateLimited ||
		runtimeCauseClass("quota_window: billing exhausted") != p.UsageRuntimeFailureQuotaExhausted ||
		runtimeCauseClass("permanent: 401 unauthorized") != p.UsageRuntimeFailureAuth ||
		runtimeCauseClass("context deadline exceeded") != p.UsageRuntimeFailureTimeout ||
		runtimeCauseClass("something else") != "" {
		t.Fatal("cause classification")
	}
}
