package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestHTTPExecutionBoundary(t *testing.T) {
	t.Parallel()
	s, f, pr, _ := setup(t, false)
	s.EnableConsoleLogin()
	ui := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := s.Handler("private", "admin", "pass", ui)
	call := func(path, token, claim string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
		if token == "admin" {
			r.SetBasicAuth("admin", "pass")
		} else {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		r.Header.Set("X-ClickVibe-Claim", claim)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := call("/", "private", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := call("/", "admin", ""); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := call("/feishu/webhook", "", ""); w.Code != 204 {
		t.Fatal(w.Code)
	}
	if w := call("/api/v1/exec/claim", "admin", ""); w.Code != 401 {
		t.Fatal(w.Code)
	}
	c := call("/api/v1/exec/claim", "private", "")
	var j p.Job
	if err := json.Unmarshal(c.Body.Bytes(), &j); err != nil || j.Claim == "" {
		t.Fatal(c.Code, err)
	}
	if w := call("/api/v1/exec/tick", "private", j.Claim); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if w := call("/api/v1/exec/base", "private", "bad"); w.Code != 409 {
		t.Fatal("invalid claim could refresh target", w.Code)
	}
	gitTest(t, pr.Path, "commit", "--allow-empty", "-m", "target advanced")
	f.base = gitTest(t, pr.Path, "rev-parse", "HEAD")
	w := call("/api/v1/exec/base", "private", j.Claim)
	var tip string
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &tip) != nil || tip != f.base || tip == j.Base {
		t.Fatal("did not get the latest project target", w.Code, w.Body.String())
	}
	f.base = "not-a-revision"
	if w := call("/api/v1/exec/base", "private", j.Claim); w.Code != 422 {
		t.Fatal("invalid branch target must fail", w.Code)
	}
	if w := call("/api/v1/exec/tick", "private", "bad"); w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestNoRepeatOnUnconfirmedMerge(t *testing.T) {
	t.Parallel()
	s, f, _, _ := setup(t, false)
	j, r := ready(t, s)
	f.failMerge = true
	if err := s.Finish(t.Context(), j.Claim, r); err == nil {
		t.Fatal("unknown result must be visible")
	}
	for range 2 {
		next, _ := s.Claim(t.Context())
		if next.Claim != "" {
			t.Fatal("resubmitted unknown result")
		}
	}
	if f.merges != 1 || f.closes != 0 {
		t.Fatalf("writes repeated: %+v", f)
	}
}
func TestArchiveRefusesIDConflict(t *testing.T) {
	t.Parallel()
	s, _, _, _ := setup(t, false)
	j, _ := ready(t, s)
	ctx := t.Context()
	v := p.Event{ID: "one", Agent: "reviewer", Role: "reviewer", Kind: "talk", Text: "data"}
	if err := s.Log(ctx, j.Claim, v); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(ctx, j.Claim, v); err != nil {
		t.Fatal(err)
	}
	v.Text = "change"
	if err := s.Log(ctx, j.Claim, v); err == nil {
		t.Fatal("overwrote record")
	}
	if es, e := s.Logs(ctx, "demo", j.Issue.ID); e != nil || len(es) != 1 || es[0].Text != "data" {
		t.Fatal(e, es)
	}

	// The structured collaboration facts participate in the same replay:
	// an identical structured event replays, and any differing fact
	// conflicts instead of silently replacing the record. The session
	// marker is the claim's own derivation — a different marker is refused
	// outright, so a client cannot cross-link another run's members.
	session := p.RunSession(j.Claim)
	sha := func(b byte) string { return strings.Repeat(string(b), 40) }
	v2 := p.Event{ID: "two", Agent: "lead", Role: "lead", Kind: "assign", To: "w",
		Text: "task", Session: session, Delegation: 1, ReviewRound: 3,
		Member:  &p.MemberInstance{Specialist: "designer", Name: "设计师", Version: "v1"},
		Commits: []string{sha('a'), sha('b')}, Candidate: sha('c')}
	if err := s.Log(ctx, j.Claim, v2); err != nil {
		t.Fatal(err)
	}
	if err := s.Log(ctx, j.Claim, v2); err != nil {
		t.Fatal(err)
	}
	mutants := []func(e *p.Event){
		func(e *p.Event) { e.Session = "run-2" },
		func(e *p.Event) { e.Delegation = 2 },
		func(e *p.Event) { e.ReviewRound = 4 },
		func(e *p.Event) { e.Candidate = sha('d') },
		func(e *p.Event) { e.Commits = e.Commits[:1] },
		func(e *p.Event) { m := *e.Member; m.Specialist = "planner"; e.Member = &m },
		func(e *p.Event) { e.Member = nil },
	}
	for _, mutate := range mutants {
		e := v2
		mutate(&e)
		if err := s.Log(ctx, j.Claim, e); err == nil {
			t.Fatalf("conflicting structured fact accepted: %+v", e)
		}
	}
	// A fresh event with a session marker that is not this claim's own is
	// refused at the archive itself: the Server binds every recorded marker
	// to its claim, so no client can inject one that cross-links another
	// run's members into this issue's history. An old-style event without a
	// marker ("one" above) stays accepted as unattributed history.
	foreign := p.Event{ID: "three", Agent: "dev", Role: "worker", Kind: "done", Session: "run-2"}
	if err := s.Log(ctx, j.Claim, foreign); err == nil {
		t.Fatal("a foreign session marker must be refused")
	}
	es, e := s.Logs(ctx, "demo", j.Issue.ID)
	if e != nil {
		t.Fatal(e)
	}
	var round *p.Event
	for i := range es {
		if es[i].Session == session {
			round = &es[i]
		}
	}
	if round == nil || round.Delegation != 1 || round.ReviewRound != 3 || round.Member == nil || round.Member.Specialist != "designer" ||
		!reflect.DeepEqual(round.Commits, []string{sha('a'), sha('b')}) || round.Candidate != sha('c') {
		t.Fatalf("structured facts did not round-trip: %+v", round)
	}
}
