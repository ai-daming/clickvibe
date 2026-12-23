package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// collaborationGet queries the collaboration display the way the console
// does. No authentication is attached when user is empty.
func collaborationGet(t *testing.T, s *Server, user, pass, project, issue string) *httptest.ResponseRecorder {
	t.Helper()
	h := s.Handler("private", "admin", "pass", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	r := httptest.NewRequest("GET", "/api/logs/collaboration?project="+project+"&issue="+issue, nil)
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// decodeCollaboration parses one response body strictly: any field outside
// the display DTO is a test failure, so the response stays a whitelist.
func decodeCollaboration(t *testing.T, body []byte) collaborationReport {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	var rep collaborationReport
	if err := dec.Decode(&rep); err != nil {
		t.Fatalf("collaboration response must decode into the display DTO exactly: %v\n%s", err, body)
	}
	if dec.Decode(new(any)) != io.EOF {
		t.Fatalf("collaboration response carries trailing data: %s", body)
	}
	return rep
}

// projectDelivery projects pending as the Server's owed step verbatim —
// internal waits (gate, checks, lane) included — and keeps an inherited
// approval bound to its recorded head/base rather than the current PR head.
func TestProjectDeliveryKeepsPendingStepAndApprovalBinding(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"publish", "review", "merge", "close", "gate", "checks", "lane"} {
		d := decision{Delivery: &delivery{Pending: step}}
		got := projectDelivery(d)
		if got == nil || got.Pending != step {
			t.Fatalf("pending %q must be projected as the owed step: %+v", step, got)
		}
	}
	oldHead := strings.Repeat("a", 40)
	prHead := strings.Repeat("b", 40)
	base := strings.Repeat("d", 40)
	d := decision{
		Hold: "queue",
		Delivery: &delivery{
			Pending:  "lane",
			PR:       p.PR{ID: "pr-1", Branch: "b", Head: prHead, Base: base, Merged: true},
			Approval: &approvalTrace{Head: oldHead, Base: base, Source: "web", Actor: "web:basic:alice", RequestID: "req-old"},
		},
		HumanApprovals: []humanApproval{{
			Project: "demo",
			Trace:   approvalTrace{Head: strings.Repeat("c", 40), Base: base, Source: "web", Actor: "web:basic:alice", RequestID: "req-hist"},
		}},
	}
	got := projectDelivery(d)
	if got == nil || got.Pending != "lane" || got.PR == nil || got.PR.Head != prHead || !got.PR.Merged {
		t.Fatalf("delivery facts must stay as recorded: %+v", got)
	}
	if got.Approval == nil || got.Approval.Head != oldHead || got.Approval.Base != base {
		t.Fatalf("inherited approval must stay bound to its recorded candidate: %+v", got.Approval)
	}
	if len(got.Approvals) != 1 || got.Approvals[0].Head != strings.Repeat("c", 40) {
		t.Fatalf("retained historical approvals are projected separately: %+v", got.Approvals)
	}
}

func TestCollaborationWithdrawsBothDelegationsWhenStoppingContinuation(t *testing.T) {
	t.Parallel()
	oldSession, current := p.RunSession("old"), p.RunSession("current")
	source := p.WorkerSource{Session: oldSession, Member: "dev", Delegation: 1}
	events := []p.Event{
		{Kind: "assign", Session: oldSession, To: "dev", Delegation: 1},
		{Kind: "assign", Session: current, To: "dev", Delegation: 1},
		{Kind: "assign", Session: current, To: "dev", Delegation: 2, WorkerSource: &source},
		{Kind: "stop", Session: current, To: "dev", Delegation: 2, WorkerSource: &source},
	}
	members, unattributed := projectMembers(events, current, nil)
	if len(members) != 2 || unattributed != 0 {
		t.Fatalf("expected two attributed member instances, got %+v and %d unattributed events", members, unattributed)
	}
	for _, m := range members {
		for _, round := range m.Rounds {
			wantStopped := m.Session == oldSession || round.Round == 2
			if !round.Assigned || round.Stopped != wantStopped {
				t.Errorf("session %s: want assigned round %d with stopped=%t, got %+v", m.Session, round.Round, wantStopped, round)
			}
		}
	}
}

// sha returns a syntactically full commit SHA for fixtures.
func sha(b byte) string { return strings.Repeat(string(b), 40) }

// runEvents logs one realistic run's team events the way a Team would:
// every event carries the run's claim-derived session marker. The
// delegation's own task and summary texts are recorded (a credential pasted
// into them must surface only redacted); the claim credential, command
// output and message bodies never leave the archive, and one message targets
// a reviewer whose queue has not started — no instance may be invented for
// it.
func runEvents(t *testing.T, s *Server, j p.Job, session string, done map[string][]string) {
	t.Helper()
	profile := func(agent, role, spec, name, version string) p.Event {
		return p.Event{ID: "p-" + agent, Agent: agent, Role: role, Kind: "profile",
			Member: &p.MemberInstance{Specialist: spec, Name: name, Version: version}}
	}
	log := func(e p.Event) {
		e.Session = session
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	log(profile("lead", "lead", "builtin", "", "aa110001"))
	log(profile("dev", "worker", "designer", "设计师", "dv100001"))
	log(profile("review", "reviewer", "builtin", "", "aa110001"))
	log(p.Event{ID: "a1", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 1,
		Text: "add the export button; deploy uses ghp_tasksecret11"})
	log(p.Event{ID: "c1", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1})
	log(p.Event{ID: "c2", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1})
	log(p.Event{ID: "d1", Agent: "dev", Role: "worker", Kind: "done", Delegation: 1,
		Text: "export ready; CI uses ghp_sumsecret22", Commits: done["dev"]})
	log(p.Event{ID: "m1", Agent: "dev", Role: "worker", Kind: "message", To: "review",
		Text: "psst — the staging box password is hunter2"})
	log(p.Event{ID: "m2", Agent: "review", Role: "reviewer", Kind: "message", To: "dev"})
	log(p.Event{ID: "m3", Agent: "dev", Role: "worker", Kind: "message", To: "adv"}) // adv: queued, never started
	log(p.Event{ID: "dec1", Agent: "review", Role: "reviewer", Kind: "decision",
		Text: "approve: ready for delivery", ReviewRound: 1})
	log(p.Event{ID: "ld1", Agent: "lead", Role: "lead", Kind: "decision", Text: "spec recorded"})
	log(p.Event{ID: "ad1", Agent: "team", Role: "system", Kind: "adopt", To: "dev", Delegation: 1,
		Commits: done["dev"], Candidate: sha('c')})
	log(p.Event{ID: "ar1", Agent: "dev", Role: "worker", Kind: "artifact", To: strings.Repeat("e", 64), Text: "shared/report.md", Delegation: 1})
	log(p.Event{ID: "a2", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 2,
		Text: "fix the export regression"})
	log(p.Event{ID: "f2", Agent: "dev", Role: "worker", Kind: "failure", Delegation: 2})
	log(p.Event{ID: "d2", Agent: "dev", Role: "worker", Kind: "done", Delegation: 2,
		Text: "regression fixed, reran the suite", Commits: done["dev2"]})
	log(p.Event{ID: "s2", Agent: "lead", Role: "lead", Kind: "stop", To: "dev", Delegation: 2})
}

// TestCollaborationProjectsTeamRun: one run's archived events project into
// member instances with their frozen identity and delegation-round facts —
// each round's own task and summary display-redacted, the adoption binds
// the exact commits and candidate, the reviewer's conclusion links its
// formal round, and the active lease names the current session. The claim
// credential, the raw private message and any pasted secret never leave the
// Server, and a queued reviewer is never invented as a member. After the
// claim is released the run is history: no active session is reported.
func TestCollaborationProjectsTeamRun(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	done := map[string][]string{"dev": {sha('a'), sha('b')}, "dev2": {sha('d')}}
	runEvents(t, s, j, p.RunSession(j.Claim), done)

	if w := collaborationGet(t, s, "", "", pr.Name, j.Issue.ID); w.Code != http.StatusUnauthorized {
		t.Fatalf("without console credentials the display is closed: %d", w.Code)
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the console reader sees the collaboration display: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if rep.Project != pr.Name || rep.Issue != j.Issue.ID {
		t.Fatalf("the display names its issue: %+v", rep)
	}
	if rep.ActiveSession != p.RunSession(j.Claim) {
		t.Fatalf("the active lease names the current session: %q", rep.ActiveSession)
	}
	if len(rep.Members) != 3 {
		t.Fatalf("three member instances: %+v", rep.Members)
	}
	byID := map[string]collabMember{}
	for _, m := range rep.Members {
		byID[m.ID] = m
		if !m.Active || m.Session != p.RunSession(j.Claim) {
			t.Fatalf("every member belongs to the current run: %+v", m)
		}
	}
	lead := byID["lead"]
	if lead.Role != "lead" || lead.Specialist != "builtin" || lead.Version != "aa110001" {
		t.Fatalf("the lead identity: %+v", lead)
	}
	dev := byID["dev"]
	if dev.Role != "worker" || dev.Specialist != "designer" || dev.Name != "设计师" || dev.Version != "dv100001" {
		t.Fatalf("the worker identity: %+v", dev)
	}
	if len(dev.Rounds) != 2 || dev.Rounds[0].Round != 1 || dev.Rounds[1].Round != 2 {
		t.Fatalf("dev's delegation rounds: %+v", dev.Rounds)
	}
	r1, r2 := dev.Rounds[0], dev.Rounds[1]
	if !r1.Assigned || !r1.Done || r1.Failures != 0 || r1.Commands != 2 || r1.Stopped {
		t.Fatalf("dev's first round: %+v", r1)
	}
	if !strings.Contains(r1.Task, "add the export button") || strings.Contains(r1.Task, "ghp_") {
		t.Fatalf("the round names its task, credential redacted: %q", r1.Task)
	}
	if !strings.Contains(r1.Summary, "export ready") || strings.Contains(r1.Summary, "ghp_") {
		t.Fatalf("the round names its result, credential redacted: %q", r1.Summary)
	}
	if len(r1.Commits) != 2 || r1.Commits[0] != sha('a') || r1.Commits[1] != sha('b') {
		t.Fatalf("dev's first result carries its delivered commits: %+v", r1)
	}
	if !r2.Assigned || !r2.Done || r2.Failures != 1 || !r2.Stopped || r2.Commands != 0 {
		t.Fatalf("dev's second round: %+v", r2)
	}
	if !strings.Contains(r2.Task, "fix the export regression") || !strings.Contains(r2.Summary, "regression fixed") {
		t.Fatalf("the rework round carries its own task and summary: %+v", r2)
	}
	if len(dev.Adoptions) != 1 || dev.Adoptions[0].Round != 1 || dev.Adoptions[0].Candidate != sha('c') ||
		len(dev.Adoptions[0].Commits) != 2 {
		t.Fatalf("dev's adoption binds its round, commits and candidate: %+v", dev.Adoptions)
	}
	if len(dev.Artifacts) != 1 || dev.Artifacts[0].File != "shared/report.md" || dev.Artifacts[0].Round != 1 ||
		len(dev.Artifacts[0].Digest) != 64 {
		t.Fatalf("dev's shared artifact: %+v", dev.Artifacts)
	}
	if len(dev.Messages) != 2 {
		t.Fatalf("dev's message counterparties: %+v", dev.Messages)
	}
	links := map[string]collabLink{}
	for _, l := range dev.Messages {
		links[l.With] = l
	}
	if links["review"].Sent != 1 || links["review"].Received != 1 {
		t.Fatalf("the dev–reviewer link counts both directions: %+v", links["review"])
	}
	if links["adv"].Sent != 1 || links["adv"].Received != 0 {
		t.Fatalf("the sender keeps the direction of its own message: %+v", links["adv"])
	}
	for _, m := range rep.Members {
		if m.ID == "adv" {
			t.Fatalf("a message to a queued reviewer invents no member instance: %+v", m)
		}
	}
	review := byID["review"]
	if review.Role != "reviewer" || len(review.Rounds) != 0 {
		t.Fatalf("the reviewer instance carries identity only: %+v", review)
	}
	if len(review.Reviews) != 1 || review.Reviews[0] != 1 {
		t.Fatalf("the reviewer's conclusion links its formal round: %+v", review.Reviews)
	}
	if len(lead.Reviews) != 0 {
		t.Fatalf("a Lead decision is never a reviewer round: %+v", lead.Reviews)
	}
	// The unattributed count covers only team events without a marker; this
	// run has none, and human audit records are not team history.
	if rep.Unattributed != 0 {
		t.Fatalf("no event of this run is unattributed: %d", rep.Unattributed)
	}
	// Whitelist: the claim credential stays in the archive — the response
	// carries the session marker, not the secret. Private message bodies and
	// pasted credentials never leave either, in any field.
	for _, secret := range []string{j.Claim, "ghp_", "sk-", "password", "hunter2", "psst"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("the response leaks %q: %s", secret, w.Body.String())
		}
	}
	// After release the run is history: no lease, no active session, but
	// every member and its facts stay attributable.
	if err := s.Finish(t.Context(), j.Claim, p.Result{Status: "no_changes", Summary: "nothing to do"}); err != nil {
		t.Fatal(err)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the display still serves the finished run: %d %s", w.Code, w.Body.String())
	}
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.ActiveSession != "" {
		t.Fatalf("a released claim is not the current team: %q", rep.ActiveSession)
	}
	if len(rep.Members) != 3 {
		t.Fatalf("the finished run's members stay: %+v", rep.Members)
	}
}

// TestCollaborationSeparatesParallelSameNamedMembers: two runs of the same
// issue each record a member "dev" under the same specialist definition —
// the display keeps two instances, never merges by name; the active lease
// marks only the current run, and an old round arriving late still lands on
// its own run's instance. An expired lease disappears from the display
// without being cleaned up or announced: a read never writes.
func TestCollaborationSeparatesParallelSameNamedMembers(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j1, _ := ready(t, s)
	session1 := p.RunSession(j1.Claim)
	runEvents(t, s, j1, session1, map[string][]string{"dev": {sha('1')}})

	s.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	j2, err := s.Claim(t.Context())
	if err != nil || j2.Claim == "" || j2.Issue.ID != j1.Issue.ID {
		t.Fatalf("the issue re-claims: %+v %v", j2, err)
	}
	session2 := p.RunSession(j2.Claim)
	if session2 == session1 {
		t.Fatal("a re-claim derives its own session marker")
	}
	runEvents(t, s, j2, session2, map[string][]string{"dev": {sha('2')}})
	// A late round of the old run arrives after the new run's events.
	late := p.Event{ID: "f-late", Agent: "dev", Role: "worker", Kind: "failure",
		Session: session1, Delegation: 1}
	if err := s.Log(t.Context(), j1.Claim, late); err != nil {
		t.Fatal(err)
	}

	w := collaborationGet(t, s, "admin", "pass", pr.Name, j1.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the display serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if rep.ActiveSession != session2 {
		t.Fatalf("only the lease's run is current: %q", rep.ActiveSession)
	}
	var devs []collabMember
	for _, m := range rep.Members {
		if m.ID != "dev" {
			continue
		}
		devs = append(devs, m)
		switch m.Session {
		case session1:
			if m.Active {
				t.Fatalf("the old run's member is not current: %+v", m)
			}
			if len(m.Rounds) != 2 || m.Rounds[0].Failures != 1 || len(m.Rounds[0].Commits) != 1 {
				t.Fatalf("the late failure stays on its own run: %+v", m)
			}
			if !m.Rounds[1].Stopped || m.Rounds[1].Failures != 1 {
				t.Fatalf("the old run's withdrawal stays recorded: %+v", m)
			}
		case session2:
			if !m.Active {
				t.Fatalf("the current run's member is marked: %+v", m)
			}
			if len(m.Rounds) != 2 || m.Rounds[0].Failures != 0 || len(m.Rounds[0].Commits) != 1 {
				t.Fatalf("the current run's member holds only its own facts: %+v", m)
			}
			if m.Rounds[1].Failures != 1 {
				t.Fatalf("the current run's rework round: %+v", m)
			}
		default:
			t.Fatalf("an unexpected session: %+v", m)
		}
	}
	if len(devs) != 2 {
		t.Fatalf("same-named members of two runs stay two instances: %+v", rep.Members)
	}
	if rep.Unattributed != 0 {
		t.Fatalf("sessioned events are never unattributed: %d", rep.Unattributed)
	}

	// The lease expires: the display reports no current team, and the read
	// performs no cleanup, no announcement and no removal.
	s.now = func() time.Time { return time.Now().Add(4 * time.Hour) }
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j1.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the display still serves: %d %s", w.Code, w.Body.String())
	}
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.ActiveSession != "" {
		t.Fatalf("an expired lease is not the current team: %q", rep.ActiveSession)
	}
	if _, err := os.Stat(filepath.Join(root, "leases", j2.Claim+".json")); err != nil {
		t.Fatalf("the read never cleans a lease up: %v", err)
	}
	if f.merges != 0 || f.records != 0 || f.closes != 0 {
		t.Fatalf("the read performs no external write: %+v", f)
	}
	// Old events without a session marker are history the display cannot
	// attribute: counted as insufficient, never merged into a member — not
	// even one of the same name.
	old := p.Event{ID: "legacy", Agent: "dev", Role: "worker", Kind: "done"}
	if err := s.Log(t.Context(), j2.Claim, old); err != nil {
		t.Fatal(err)
	}
	ghost := p.Event{ID: "ghost", Agent: "ghost", Role: "worker", Kind: "assign", To: "ghost", Delegation: 1}
	if err := s.Log(t.Context(), j2.Claim, ghost); err != nil {
		t.Fatal(err)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j1.Issue.ID)
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.Unattributed != 2 {
		t.Fatalf("the pre-session events are reported as insufficient history: %+v", rep.Unattributed)
	}
	for _, m := range rep.Members {
		if m.ID == "ghost" {
			t.Fatalf("an unattributed event never creates a member instance: %+v", m)
		}
	}
}

// TestCollaborationReviewFacts: the display reads the formal review and
// reset facts from the decision with the shared rules — an unresolved
// blocker stays open in the tracker, a consult conclusion informs without
// gating, a same-unit conflict and a stale approval block readiness, a
// settled reset binds its candidate, and every reviewer-stated text is
// redacted. Reviewer replacements never erase the original record.
func TestCollaborationReviewFacts(t *testing.T) {
	t.Parallel()
	t.Run("unresolved blocker and consult stay apart", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		j, cand := ready(t, s)
		invite := p.Review{Decision: p.DecisionInvite, Round: 1, Message: "review the candidate",
			Head: cand.Head, Base: j.Base, Digest: j.Digest, Assignments: []p.ReviewAssignment{
				{Member: "rv", Reviewer: "builtin", Guidance: "gv1"},
				{Member: "adv", Reviewer: "builtin", Guidance: "gv2", Kind: p.KindConsult},
			}}
		if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
			t.Fatalf("the invitation records: %d %s", w.Code, w.Body.String())
		}
		consult := p.Review{Round: 2, Decision: "wait", Message: "token ghp_advisorysecret — the flow looks odd",
			Kind: p.KindConsult, Member: "adv", Invite: 1, Reviewer: "builtin", Guidance: "gv2",
			Head: cand.Head, Base: j.Base, Digest: j.Digest,
			Findings: []p.Finding{{ID: "F1", Severity: p.SeverityBlocker, Title: "advisory: the endpoint rejects valid input"}}}
		if w := execCall(t, s, "review", j.Claim, consult); w.Code != 200 {
			t.Fatalf("the consult informs: %d %s", w.Code, w.Body.String())
		}
		w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep := decodeCollaboration(t, w.Body.Bytes())
		if len(rep.Review.Findings) != 0 {
			t.Fatalf("a consult finding never enters the gating tracker: %+v", rep.Review.Findings)
		}
		if rep.Review.Ready || len(rep.Review.Rounds) != 2 {
			t.Fatalf("the unanswered invitation keeps the delivery blocked: %+v", rep.Review)
		}
		if !strings.Contains(strings.Join(rep.Review.Reasons, "\n"), "has not concluded") {
			t.Fatalf("the missing vote is named: %+v", rep.Review.Reasons)
		}
		if !strings.Contains(w.Body.String(), "has not concluded") {
			t.Fatal("the reasons are served")
		}
		if strings.Contains(w.Body.String(), "ghp_advisorysecret") {
			t.Fatalf("a credential pasted into a conclusion is redacted: %s", w.Body.String())
		}
		// The redaction works on copies: projecting the decision never edits
		// the recorded history it read — the authoritative record keeps the
		// original texts for the next claim and the audit trail.
		d, err := readDecision(t.Context(), pr, j.Issue.ID)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := json.Marshal(d.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		_ = projectReview(d)
		after, err := json.Marshal(d.Rounds)
		if err != nil {
			t.Fatal(err)
		}
		if string(snap) != string(after) {
			t.Fatalf("the display projection edited the recorded review history:\n%s\n%s", snap, after)
		}
		if !strings.Contains(w.Body.String(), p.DecisionInvite) || !strings.Contains(w.Body.String(), p.KindConsult) {
			t.Fatalf("the invitation record and the consult kind are served: %s", w.Body.String())
		}
		// The delivery reviewer's veto lands after the consult's approval —
		// the unit stands together: the veto is not offset, and the record
		// the consult made is not erased.
		rv := p.Review{Round: 3, Decision: "changes", Message: "the blocker is real",
			Member: "rv", Invite: 1, Reviewer: "builtin", Guidance: "gv1",
			Head: cand.Head, Base: j.Base, Digest: j.Digest,
			Findings: []p.Finding{{ID: "F2", Severity: p.SeverityBlocker, Title: "the endpoint rejects valid input"}}}
		if w := execCall(t, s, "review", j.Claim, rv); w.Code != 200 {
			t.Fatalf("the delivery reviewer records: %d %s", w.Code, w.Body.String())
		}
		w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep = decodeCollaboration(t, w.Body.Bytes())
		if len(rep.Review.Findings) != 1 || rep.Review.Findings[0].ID != "F2" || rep.Review.Findings[0].Status != p.StatusOpen {
			t.Fatalf("only the formal blocker is open in the tracker: %+v", rep.Review.Findings)
		}
		if rep.Review.Ready || rep.Review.Approval != 0 {
			t.Fatalf("a unit veto blocks the delivery: %+v", rep.Review)
		}
		if !strings.Contains(strings.Join(rep.Review.Reasons, "\n"), "is not offset") {
			t.Fatalf("the same-unit conflict is named: %+v", rep.Review.Reasons)
		}
	})
	t.Run("reset lifecycle, settlement and stale binding", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		j, cand := ready(t, s)
		if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
			t.Fatalf("the reviewer raises the reset: %d %s", w.Code, w.Body.String())
		}
		if w := execCall(t, s, "review", j.Claim, resetLeadRound(2, cand, j, "opened: one retry rule, three entry points")); w.Code != 200 {
			t.Fatalf("the Lead records progress: %d %s", w.Code, w.Body.String())
		}
		w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep := decodeCollaboration(t, w.Body.Bytes())
		if len(rep.Review.Findings) != 1 || rep.Review.Findings[0].ID != "F1" || rep.Review.Findings[0].Status != p.StatusOpen {
			t.Fatalf("the reset stands open in the tracker: %+v", rep.Review.Findings)
		}
		if rep.Review.Ready || len(rep.Review.StaleResets) != 0 {
			t.Fatalf("the open reset blocks and lists nowhere as stale: %+v", rep.Review)
		}
		if len(rep.Review.Rounds) != 2 || rep.Review.Rounds[1].Decision != p.DecisionReset || rep.Review.Rounds[0].Message != "same rule fails on every entry point" {
			t.Fatalf("the original reviewer's record survives the Lead's progress record: %+v", rep.Review.Rounds)
		}
		// An independent formal review settles the reset on this exact
		// candidate and approves: the settlement is a recorded round with
		// its basis, not an automatic approval.
		if w := execCall(t, s, "review", j.Claim, settleRound(3, cand, j, "approve", "re-ran every entry point on the unified rule")); w.Code != 200 {
			t.Fatalf("the re-review settles: %d %s", w.Code, w.Body.String())
		}
		w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep = decodeCollaboration(t, w.Body.Bytes())
		if rep.Review.Findings[0].Status != p.StatusResolved || rep.Review.Findings[0].Basis == "" {
			t.Fatalf("the settlement stands with its basis: %+v", rep.Review.Findings[0])
		}
		if !rep.Review.Ready || rep.Review.Approval != 3 || len(rep.Review.StaleResets) != 0 {
			t.Fatalf("the settled history supports the delivery on its own approval: %+v", rep.Review)
		}
		// The requirements move to another candidate: the settlement binds
		// the old one, so the reset returns under its original ID and the
		// delivery blocks again.
		next := p.Review{Round: 4, Decision: "wait", Message: "new candidate needs review",
			Head: sha('9'), Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
		if w := execCall(t, s, "review", j.Claim, next); w.Code != 200 {
			t.Fatalf("the new candidate's review opens: %d %s", w.Code, w.Body.String())
		}
		w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep = decodeCollaboration(t, w.Body.Bytes())
		if rep.Review.Ready || rep.Review.Approval != 0 {
			t.Fatalf("the moved candidate blocks the delivery: %+v", rep.Review)
		}
		if len(rep.Review.StaleResets) != 1 || rep.Review.StaleResets[0].ID != "F1" {
			t.Fatalf("the reset returns stale under its own ID: %+v", rep.Review.StaleResets)
		}
		if !strings.Contains(strings.Join(rep.Review.Reasons, "\n"), "superseded by round 4") {
			t.Fatalf("the stale approval is named: %+v", rep.Review.Reasons)
		}
	})
}

// TestCollaborationRunnerAndHumanRecordsAreNotTeamHistory: the Runner's own
// finish record (node.finish: role runner, kind decision, no session
// marker) and a human audit record are neither a member nor insufficient
// history — a node-executed issue with no team events reports an explicit
// empty display, not a bogus history gap on every issue. A decision event
// without a session marker still counts when a reviewer recorded it: that
// really is team history the display cannot attribute.
func TestCollaborationRunnerAndHumanRecordsAreNotTeamHistory(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, false)
	j, _ := ready(t, s)
	// Exactly the records node/node.go writes around one run: no marker.
	for _, e := range []p.Event{
		{ID: "node.start", Agent: "runner", Role: "runner", Kind: "start", Text: pr.Name + "/" + j.Issue.ID},
		{ID: "node.finish", Agent: "runner", Role: "runner", Kind: "decision", Text: `{"status":"ready"}`},
	} {
		if err := s.Log(t.Context(), j.Claim, e); err != nil {
			t.Fatal(err)
		}
	}
	// A human audit record: an operator action, never a member.
	if err := s.audit(p.Action{Project: pr.Name, Issue: j.Issue.ID, Action: "reply", RequestID: "r1", Text: "人工备注"}); err != nil {
		t.Fatal(err)
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the display serves: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if rep.Unattributed != 0 || len(rep.Members) != 0 {
		t.Fatalf("runner and human records are no team history and no members: %d %+v", rep.Unattributed, rep.Members)
	}
	// A decision recorded by a reviewer before the session marker existed is
	// real team history: counted as insufficient, never merged or dropped.
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "old-decision", Agent: "review", Role: "reviewer",
		Kind: "decision", Text: "approve", ReviewRound: 3}); err != nil {
		t.Fatal(err)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	rep = decodeCollaboration(t, w.Body.Bytes())
	if rep.Unattributed != 1 {
		t.Fatalf("a reviewer's pre-session decision is insufficient history: %d", rep.Unattributed)
	}
	if len(rep.Members) != 0 {
		t.Fatalf("an unattributed event invents no member: %+v", rep.Members)
	}
}

// TestCollaborationDisplayFollowsLatestFormalJudgment: the display
// recomputes the shared rules against the version the latest formal review
// or design reset binds — not the delivery rule's latest delivery
// conclusion. A specialist recheck that releases a reset on the reworked
// candidate shows released there, never stale, while nothing reads as
// supported delivery without a full approval; a version bound later without
// a fresh re-check puts the old release back to stale, an overturned
// judgment included. The recorded /api/logs/review basis and the formal
// #565/#566 judgments stay untouched by this display view.
func TestCollaborationDisplayFollowsLatestFormalJudgment(t *testing.T) {
	t.Parallel()
	t.Run("recheck on the reworked candidate releases, delivery stays unsupported", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		j, cand := ready(t, s)
		reworked := sha('y')
		// The reviewer's delivery-kind conclusion raises the reset on the
		// first candidate; it stays the latest delivery conclusion for now.
		if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
			t.Fatalf("the reviewer raises the reset: %d %s", w.Code, w.Body.String())
		}
		if w := execCall(t, s, "review", j.Claim, resetLeadRound(2, cand, j, "rework: one shared retry layer")); w.Code != 200 {
			t.Fatalf("the Lead records progress: %d %s", w.Code, w.Body.String())
		}
		// The Lead re-invites the specialist on the reworked candidate, and
		// the recheck releases F1 there with its own basis.
		invite := p.Review{Decision: p.DecisionInvite, Round: 3, Message: "recheck the reworked candidate",
			Head: reworked, Base: j.Base, Digest: j.Digest, Assignments: []p.ReviewAssignment{
				{Member: "sp", Reviewer: "spdef", Guidance: "gv1", Kind: p.KindSpecialist, Scope: "retry semantics"}}}
		if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
			t.Fatalf("the re-invitation records: %d %s", w.Code, w.Body.String())
		}
		recheck := p.Review{Round: 4, Decision: "approve", Message: "rechecked on the reworked candidate",
			Kind: p.KindSpecialist, Member: "sp", Invite: 3, Reviewer: "spdef", Guidance: "gv1",
			Head: reworked, Base: j.Base, Digest: j.Digest, Assigned: "retry semantics", Scope: "re-checked every entry point",
			Findings: []p.Finding{resetFinding(p.StatusResolved, "every entry point goes through the shared retry layer")}}
		if w := execCall(t, s, "review", j.Claim, recheck); w.Code != 200 {
			t.Fatalf("the recheck records: %d %s", w.Code, w.Body.String())
		}
		w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep := decodeCollaboration(t, w.Body.Bytes())
		fs := rep.Review.Findings
		if len(fs) != 1 || fs[0].ID != "F1" || fs[0].Status != p.StatusResolved {
			t.Fatalf("the recheck's release stands in the tracker: %+v", fs)
		}
		if len(rep.Review.StaleResets) != 0 {
			t.Fatalf("a release on the candidate the recheck judged is never stale: %+v", rep.Review.StaleResets)
		}
		if rep.Review.Ready || rep.Review.Approval != 0 || len(rep.Review.Reasons) == 0 {
			t.Fatalf("no full approval, no supported delivery: %+v", rep.Review)
		}
		// Reverse: a later formal round binds yet another version without a
		// fresh re-check — the release goes stale again under its own ID.
		next := p.Review{Round: 5, Decision: "wait", Message: "a newer version needs a fresh review",
			Head: sha('z'), Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
		if w := execCall(t, s, "review", j.Claim, next); w.Code != 200 {
			t.Fatalf("the newer version's review records: %d %s", w.Code, w.Body.String())
		}
		w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep = decodeCollaboration(t, w.Body.Bytes())
		if len(rep.Review.StaleResets) != 1 || rep.Review.StaleResets[0].ID != "F1" ||
			rep.Review.StaleResets[0].Status != p.StatusResolved {
			t.Fatalf("the unre-checked newer version puts the release back to stale: %+v", rep.Review.StaleResets)
		}
		if rep.Review.Ready || rep.Review.Approval != 0 {
			t.Fatalf("the newer version is not delivered either: %+v", rep.Review)
		}
	})
	t.Run("an overturned judgment goes stale on a newer version", func(t *testing.T) {
		s, _, pr, _ := setup(t, false)
		j, cand := ready(t, s)
		reworked := sha('y')
		if w := execCall(t, s, "review", j.Claim, resetOpenRound(1, cand, j)); w.Code != 200 {
			t.Fatalf("the reviewer raises the reset: %d %s", w.Code, w.Body.String())
		}
		invite := p.Review{Decision: p.DecisionInvite, Round: 2, Message: "recheck the reworked candidate",
			Head: reworked, Base: j.Base, Digest: j.Digest, Assignments: []p.ReviewAssignment{
				{Member: "sp", Reviewer: "spdef", Guidance: "gv1", Kind: p.KindSpecialist, Scope: "retry semantics"}}}
		if w := execCall(t, s, "review", j.Claim, invite); w.Code != 200 {
			t.Fatalf("the re-invitation records: %d %s", w.Code, w.Body.String())
		}
		overturn := p.Review{Round: 3, Decision: "wait", Message: "the original rule does not hold on the rework",
			Kind: p.KindSpecialist, Member: "sp", Invite: 2, Reviewer: "spdef", Guidance: "gv1",
			Head: reworked, Base: j.Base, Digest: j.Digest, Assigned: "retry semantics", Scope: "re-checked every entry point",
			Findings: []p.Finding{resetFinding(p.StatusOverturned, "the shared layer removed the contradiction")}}
		if w := execCall(t, s, "review", j.Claim, overturn); w.Code != 200 {
			t.Fatalf("the overturn records: %d %s", w.Code, w.Body.String())
		}
		next := p.Review{Round: 4, Decision: "wait", Message: "a newer version needs a fresh review",
			Head: sha('z'), Base: j.Base, Digest: j.Digest, Reviewer: "builtin", Guidance: "aa110001"}
		if w := execCall(t, s, "review", j.Claim, next); w.Code != 200 {
			t.Fatalf("the newer version's review records: %d %s", w.Code, w.Body.String())
		}
		w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
		rep := decodeCollaboration(t, w.Body.Bytes())
		if len(rep.Review.StaleResets) != 1 || rep.Review.StaleResets[0].ID != "F1" ||
			rep.Review.StaleResets[0].Status != p.StatusOverturned {
			t.Fatalf("the overturned judgment is stale on the newer version: %+v", rep.Review.StaleResets)
		}
		if rep.Review.Ready || rep.Review.Approval != 0 {
			t.Fatalf("nothing here supports a delivery: %+v", rep.Review)
		}
	})
}

// TestCollaborationLegacyDelivery: a delivery recorded before the round
// protocol — a decision holding a delivery review with no recorded rounds —
// is annotated as legacy, its delivered review stays the visible delivery
// basis, and the display never poses the old approval as a current one.
func TestCollaborationLegacyDelivery(t *testing.T) {
	t.Parallel()
	s, _, pr, _ := setup(t, true) // manual: the round stays in the approval hold
	j, cand := ready(t, s)
	if err := s.Finish(t.Context(), j.Claim, cand); err != nil {
		t.Fatal(err)
	}
	// Reduce the decision to the old single-reviewer shape: only the
	// delivery with its review, no round history.
	d, err := readDecision(t.Context(), pr, j.Issue.ID)
	if err != nil {
		t.Fatal(err)
	}
	d.Rounds = nil
	// A PR URL as recorded with embedded credentials: the display must not
	// carry the credential out, while the URL's path stays readable.
	d.Delivery.PR.URL = "https://user:ghp_prsecret7@github.com/org/repo/pull/7"
	if err := d.save(t.Context(), pr, j.Issue.ID); err != nil {
		t.Fatal(err)
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK {
		t.Fatalf("the display serves the old record: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if !rep.Review.LegacyDelivery || len(rep.Review.Rounds) != 0 {
		t.Fatalf("the old single-reviewer delivery is annotated: %+v", rep.Review)
	}
	if rep.Review.Ready || rep.Review.Approval != 0 || len(rep.Review.Reasons) == 0 {
		t.Fatalf("the old approval is never posed as a current one: %+v", rep.Review)
	}
	dl := rep.Delivery
	if dl == nil || dl.Hold != "approval" || dl.Pending != "" || dl.PR == nil || dl.PR.ID != "pr" {
		t.Fatalf("the recorded delivery facts are served separately: %+v", dl)
	}
	if strings.Contains(w.Body.String(), "ghp_prsecret7") || !strings.Contains(dl.PR.URL, "github.com/org/repo/pull/7") {
		t.Fatalf("the PR URL is served without its embedded credential: %q", dl.PR.URL)
	}
	if dl.Review == nil || dl.Review.Decision != "approve" || dl.Review.Head != cand.Head {
		t.Fatalf("the delivered review stays the delivery basis: %+v", dl.Review)
	}
}

// TestCollaborationReadFailureWritesNothing: a corrupted archive or an
// unreadable decision answers one bounded error — never a partial report —
// and the read changes nothing: the archive keeps its files, the decision
// keeps its revision, and no external write happens.
func TestCollaborationReadFailureWritesNothing(t *testing.T) {
	t.Parallel()
	s, f, pr, root := setup(t, false)
	j, cand := ready(t, s)
	rec := cand.Review
	rec.Round, rec.Reviewer, rec.Guidance = 1, "builtin", "aa110001"
	if w := execCall(t, s, "review", j.Claim, rec); w.Code != 200 {
		t.Fatalf("the review records: %d %s", w.Code, w.Body.String())
	}
	if err := s.Log(t.Context(), j.Claim, p.Event{ID: "x", Agent: "dev", Role: "worker",
		Kind: "command", Session: p.RunSession(j.Claim), Delegation: 1}); err != nil {
		t.Fatal(err)
	}
	revision := func() string {
		out, err := exec.Command("git", "-C", pr.Path, "for-each-ref",
			"--format=%(objectname)", "refs/clickvibe/decisions/").CombinedOutput()
		if err != nil {
			t.Fatal(string(out), err)
		}
		return strings.TrimSpace(string(out))
	}
	before := revision()
	logdir := filepath.Join(root, "events", hash(pr.Name, j.Issue.ID))
	files := func() []string {
		es, err := os.ReadDir(logdir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range es {
			names = append(names, e.Name())
		}
		return names
	}
	filesBefore := files()

	// A corrupted archive entry fails the read: one bounded error, no
	// partial success, nothing rewritten.
	event := filepath.Join(logdir, filesBefore[0])
	corrupt, err := os.ReadFile(event)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(event, corrupt[:len(corrupt)/2], 0600); err != nil {
		t.Fatal(err)
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a failed read is an error: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "\"members\"") || strings.Contains(w.Body.String(), "\"review\"") {
		t.Fatalf("a failed read never outputs a partial report: %s", w.Body.String())
	}
	if revision() != before {
		t.Fatal("the read never writes the decision")
	}
	if names := files(); len(names) != len(filesBefore) {
		t.Fatalf("the read never rewrites the archive: %v", names)
	}
	if f.merges != 0 || f.records != 0 || f.closes != 0 {
		t.Fatalf("the read performs no external write: %+v", f)
	}

	// An unreadable decision fails the same way.
	if err := os.WriteFile(event, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", pr.Path, "update-ref",
		"refs/clickvibe/decisions/"+hash(j.Issue.ID), j.Base).CombinedOutput(); err != nil {
		t.Fatal(string(out), err)
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Body.String(), "\"members\"") {
		t.Fatalf("a failed decision read answers one bounded error: %d %s", w.Code, w.Body.String())
	}
	if revision() == "" {
		t.Fatal("the ref stays for diagnosis")
	}
	if names := files(); len(names) != len(filesBefore) {
		t.Fatalf("the read never rewrites the archive: %v", names)
	}
}

// TestCollaborationScopedToExactIssue: the display answers one explicit
// project and issue only — unknown project, missing issue or empty
// parameter find nothing, and one issue's events never leak into another's
// response. An issue with no history reads as an empty, explicit report.
func TestCollaborationScopedToExactIssue(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	f.issues[0].Closed = true
	f.issues = append(f.issues, p.Issue{ID: "beta", Title: "other work", Body: "another goal"})
	j, err := s.Claim(t.Context())
	if err != nil || j.Claim == "" || j.Issue.ID != "beta" {
		t.Fatalf("beta claims: %+v %v", j, err)
	}
	marker := "beta-secret-report.md"
	digest := strings.Repeat("f", 64)
	e := p.Event{ID: "x", Agent: "beta-dev", Role: "worker", Kind: "artifact",
		Session: p.RunSession(j.Claim), Delegation: 1, To: digest, Text: marker}
	if err := s.Log(t.Context(), j.Claim, e); err != nil {
		t.Fatal(err)
	}
	cmd := p.Event{ID: "y", Agent: "beta-dev", Role: "worker", Kind: "command",
		Session: p.RunSession(j.Claim), Delegation: 1, Text: "beta-private-command-output"}
	if err := s.Log(t.Context(), j.Claim, cmd); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct{ project, issue string }{
		{"", j.Issue.ID}, {pr.Name, ""}, {"no-such-project", j.Issue.ID}, {"", ""},
	} {
		if w := collaborationGet(t, s, "admin", "pass", bad.project, bad.issue); w.Code != http.StatusNotFound {
			t.Fatalf("an unspecified %q finds nothing: %d %s", bad, w.Code, w.Body.String())
		}
	}
	w := collaborationGet(t, s, "admin", "pass", pr.Name, j.Issue.ID)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), marker) {
		t.Fatalf("the issue's own display serves: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "beta-private-command-output") {
		t.Fatalf("command text never leaves the archive: %s", w.Body.String())
	}
	w = collaborationGet(t, s, "admin", "pass", pr.Name, "opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("an issue without history reads fine: %d %s", w.Code, w.Body.String())
	}
	rep := decodeCollaboration(t, w.Body.Bytes())
	if strings.Contains(w.Body.String(), marker) || len(rep.Members) != 0 || rep.Unattributed != 0 {
		t.Fatalf("another issue's history never leaks: %s %+v", w.Body.String(), rep)
	}
	if rep.Review.Ready || len(rep.Review.Reasons) == 0 || len(rep.Review.Rounds) != 0 {
		t.Fatalf("an empty history says so explicitly: %+v", rep.Review)
	}
	if rep.Delivery != nil {
		t.Fatalf("no decision, no delivery facts: %+v", rep.Delivery)
	}
}
