package server

// Black-box HTTP acceptance for the V4 collaboration extension (#831),
// over the real console entry points: GET /api/logs/collaboration for the
// per-member report and GET /api/logs/event for expanding a message's
// readable body. The wire contract is asserted as plain JSON, not through
// any server-side DTO.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cv831Tail marks the far end of the long message body: a truncated preview
// must never contain it, the expanded original must.
const cv831Tail = "TAIL-OF-LONG-831"

type cv831Action struct {
	ID    string `json:"id"`
	Time  string `json:"time"`
	Kind  string `json:"kind"`
	Text  string `json:"text"`
	To    string `json:"to"`
	Round int    `json:"round"`
}

// cv831Msg is one conversation entry. The pointer fields detect presence:
// the report is a locator whitelist, so text and truncated must never appear.
type cv831Msg struct {
	ID        string  `json:"id"`
	Time      string  `json:"time"`
	From      string  `json:"from"`
	To        string  `json:"to"`
	Text      *string `json:"text"`
	Truncated *string `json:"truncated"`
	Missing   *bool   `json:"missing"`
}

type cv831Member struct {
	ID           string        `json:"id"`
	Session      string        `json:"session"`
	Actions      []cv831Action `json:"actions"`
	Conversation []cv831Msg    `json:"conversation"`
}

type cv831Collab struct {
	Members      []cv831Member `json:"members"`
	Unattributed int           `json:"unattributed"`
}

// cv831Server builds one console with two projects that share the same
// issue number, so the acceptance proves same-number issues stay separated
// by project.
func cv831Server(t *testing.T) (*Server, *fixture, *fixture) {
	t.Helper()
	d, d2 := testRepo(t), testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main", Manual: true}
	other := p.Project{Name: "beta", Kind: "local", Path: d2, Base: "main", Manual: true}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	fb := &fixture{issues: nil, base: seed.base, pr: p.PR{}}
	s, err := New(t.TempDir(), []p.Project{project, other}, map[string]p.Host{"demo": f, "beta": fb}, false)
	if err != nil {
		t.Fatal(err)
	}
	return s, f, fb
}

func cv831Log(t *testing.T, s *Server, claim, session string, e p.Event) {
	t.Helper()
	e.Session = session
	if err := s.Log(t.Context(), claim, e); err != nil {
		t.Fatal(err)
	}
}

func cv831Profile(agent, role, spec, name, version string) p.Event {
	return p.Event{ID: "p-" + agent, Agent: agent, Role: role, Kind: "profile",
		Member: &p.MemberInstance{Specialist: spec, Name: name, Version: version}}
}

func cv831Get(t *testing.T, h http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.SetBasicAuth("admin", "pass")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func cv831Report(t *testing.T, h http.Handler, project string) cv831Collab {
	t.Helper()
	w := cv831Get(t, h, "/api/logs/collaboration?project="+project+"&issue=opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("%s collaboration %d %s", project, w.Code, w.Body.String())
	}
	var rep cv831Collab
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatalf("%s collaboration must decode: %v\n%s", project, err, w.Body.String())
	}
	return rep
}

func (r cv831Collab) member(session, id string) cv831Member {
	for _, m := range r.Members {
		if m.Session == session && m.ID == id {
			return m
		}
	}
	return cv831Member{Session: "absent:" + session, ID: id}
}

// cv831Expand locates one event through the real authorized log detail.
func cv831Expand(t *testing.T, h http.Handler, project, id string) (*httptest.ResponseRecorder, p.LogOriginal) {
	t.Helper()
	w := cv831Get(t, h, "/api/logs/event?project="+project+"&issue=opaque&id="+id)
	if w.Code != http.StatusOK {
		return w, p.LogOriginal{}
	}
	var loc p.LogOriginal
	if err := json.Unmarshal(w.Body.Bytes(), &loc); err != nil {
		t.Fatalf("event expansion decodes: %v\n%s", err, w.Body.String())
	}
	return w, loc
}

// cv831CheckActions asserts the exact newest-first kind/to pairs, that every
// entry carries a non-empty event locator and a parseable recorded time in
// strictly non-increasing order, and that command/message actions never
// carry a summary body.
func cv831CheckActions(t *testing.T, owner string, got []cv831Action, want []cv831Action) {
	t.Helper()
	if len(got) > 3 || !slices.EqualFunc(got, want, func(a, b cv831Action) bool {
		return a.Kind == b.Kind && a.To == b.To
	}) {
		t.Fatalf("%s actions newest first: got %+v want %+v", owner, got, want)
	}
	prev := ""
	for i, a := range got {
		if a.Kind == "" || a.ID == "" {
			t.Fatalf("%s action %d names kind and locator: %+v", owner, i, a)
		}
		if (a.Kind == "message" || a.Kind == "command") && a.Text != "" {
			t.Fatalf("%s action %d never carries a message body: %+v", owner, i, a)
		}
		if strings.Contains(a.Text, cv831Tail) {
			t.Fatalf("%s action %d never carries a raw message body: %+v", owner, i, a)
		}
		at, err := time.Parse(time.RFC3339, a.Time)
		if err != nil || a.Time == "" {
			t.Fatalf("%s action %d carries its recorded time: %+v (%v)", owner, i, a, err)
		}
		if prev != "" && at.After(prevAt(prev)) {
			t.Fatalf("%s actions newest first in time: %+v", owner, got)
		}
		prev = a.Time
	}
}

func prevAt(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// TestCollaborationV4ActionsAndConversation runs the whole acceptance over
// one live console: same-named workers of two runs and of two projects stay
// separate; each member's actions are its own latest three events; the
// conversation lists both directions newest first with real event locators;
// bodies come only from the authorized log detail; and unattributed old
// history fills nobody's quota.
func TestCollaborationV4ActionsAndConversation(t *testing.T) {
	t.Parallel()
	s, f, fb := cv831Server(t)

	// Run one: an unattributed legacy pair without a session, then the
	// lead's assignment and the same-named dev's own work.
	j1, r1 := ready(t, s)
	run1 := p.RunSession(j1.Claim)
	cv831Log(t, s, j1.Claim, "", p.Event{ID: "u1", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Text: "old run assignment"})
	cv831Log(t, s, j1.Claim, "", p.Event{ID: "u2", Agent: "legacy", Role: "worker", Kind: "message", To: "lead", Text: "old chatter"})
	cv831Log(t, s, j1.Claim, run1, cv831Profile("dev", "worker", "designer", "设计师", "dv100001"))
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "a1", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 1, Text: "run one task"})
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "c1", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1})
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "d1", Agent: "dev", Role: "worker", Kind: "done", Delegation: 1, Text: "run one done"})
	if err := s.Finish(t.Context(), j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	f.pr = p.PR{}

	// Run two reclaims the same issue: the same-named dev and a second
	// worker, ops. Consecutive unrelated events and other members' events
	// surround the meaningful ones, so a raw tail of the log would fail.
	if err := s.Act(t.Context(), p.Action{Project: "demo", Issue: "opaque", Action: "reply", Text: "rework it"}); err != nil {
		t.Fatal(err)
	}
	j2, err := s.Claim(t.Context())
	if err != nil || j2.Claim == "" {
		t.Fatal(err, j2)
	}
	run2 := p.RunSession(j2.Claim)
	long := strings.Repeat("运维上下文，", 2000) + cv831Tail
	normal := "ops: please rerun the export suite"
	for _, e := range []p.Event{
		cv831Profile("dev", "worker", "designer", "设计师", "dv100001"),
		cv831Profile("ops", "worker", "ops", "运维", "op100001"),
		cv831Profile("review", "reviewer", "builtin", "", "aa110001"),
		{ID: "a2", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 1, Text: "run two task"},
		{ID: "c2", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1},
		{ID: "d2", Agent: "dev", Role: "worker", Kind: "done", Delegation: 1, Text: "run two done"},
		{ID: "m5", Agent: "dev", Role: "worker", Kind: "message", To: "ops", Text: normal},
		{ID: "m6", Agent: "ops", Role: "worker", Kind: "message", To: "dev", Text: "on it"},
		{ID: "m7", Agent: "dev", Role: "worker", Kind: "message", To: "ops", Text: long},
		{ID: "m8", Agent: "ops", Role: "worker", Kind: "message", To: "dev"}, // bodyless
		{ID: "n1", Agent: "dev", Role: "worker", Kind: "note", Text: "unrelated"},
		{ID: "n2", Agent: "dev", Role: "worker", Kind: "note", Text: "unrelated too"},
		{ID: "k1", Agent: "lead", Role: "lead", Kind: "asked", Text: "needs_input: which icon?"}, // production asked carries no To
		{ID: "v1", Agent: "review", Role: "reviewer", Kind: "decision", Text: "approve: ready", ReviewRound: 1},
	} {
		cv831Log(t, s, j2.Claim, run2, e)
	}
	if err := s.Finish(t.Context(), j2.Claim, p.Result{Status: "needs_input", Summary: "hold for input"}); err != nil {
		t.Fatal(err)
	}

	// The beta project's same-numbered issue joins only now, so its claim
	// is deterministic and its same-named dev is a separate member.
	fb.issues = []p.Issue{{ID: "opaque", Title: "beta work", Body: "goal", CreatedAt: s.now().UTC()}}
	j3, err := s.Claim(t.Context())
	if err != nil || j3.Claim == "" || j3.Project.Name != "beta" {
		t.Fatal(err, j3)
	}
	run3 := p.RunSession(j3.Claim)
	cv831Log(t, s, j3.Claim, run3, cv831Profile("dev", "worker", "designer", "设计师", "dv100001"))
	cv831Log(t, s, j3.Claim, run3, p.Event{ID: "b1", Agent: "dev", Role: "worker", Kind: "message", To: "lead", Text: "beta note"})

	conn, err := connector.New(s, connector.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s.EnableConsoleLogin()
	h := s.Handler("private", "admin", "pass", conn)

	// Without console credentials both entry points stay closed.
	for _, q := range []string{"/api/logs/collaboration?project=demo&issue=opaque", "/api/logs/event?project=demo&issue=opaque&id=x"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, q, nil))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s: %d", q, w.Code)
		}
	}

	// The Server re-keys every archived event to hash(claim, id), so the
	// detail endpoint must resolve the transformed id, never the submitted
	// one. Prove that first, on its own: each known transformed id expands
	// with the exact original body and a recorded time, and a same-numbered
	// issue in another project never resolves another project's id.
	wantBody := map[string]string{
		archived(j2.Claim, "m5"): normal,
		archived(j2.Claim, "m6"): "on it",
		archived(j2.Claim, "m7"): long,
		archived(j2.Claim, "m8"): "",
	}
	archTime := map[string]string{}
	for id, body := range wantBody {
		w, loc := cv831Expand(t, h, "demo", id)
		if w.Code != http.StatusOK {
			t.Fatalf("expand %s: %d %s", id, w.Code, w.Body.String())
		}
		if loc.Event.Text != body {
			t.Fatalf("expand %s body: got %q want %q", id, loc.Event.Text, body)
		}
		if _, err := time.Parse(time.RFC3339, loc.Event.Time); err != nil || loc.Event.Time == "" {
			t.Fatalf("expand %s carries its recorded time: %q (%v)", id, loc.Event.Time, err)
		}
		archTime[id] = loc.Event.Time
	}
	ab1 := archived(j3.Claim, "b1")
	if w, loc := cv831Expand(t, h, "beta", ab1); w.Code != http.StatusOK || loc.Event.Text != "beta note" {
		t.Fatalf("beta expands its own event: %d %s", w.Code, w.Body.String())
	}
	for _, x := range []struct{ project, id string }{
		{"demo", ab1}, {"beta", archived(j2.Claim, "m5")},
	} {
		if w := cv831Get(t, h, "/api/logs/event?project="+x.project+"&issue=opaque&id="+x.id); w.Code != http.StatusNotFound {
			t.Fatalf("%s must not resolve a foreign archived id: %d", x.project, w.Code)
		}
	}

	rep := cv831Report(t, h, "demo")

	// Old history without a session stays unattributed: counted, never
	// attached to a same-named member and never shown as a member of its own.
	if rep.Unattributed < 2 {
		t.Fatalf("unattributed old events are counted: %+v", rep)
	}
	for _, m := range rep.Members {
		if m.Session == "" {
			t.Fatalf("an unattributed event must not invent a member: %+v", m)
		}
	}

	// Run one: lead's assign and dev's done/command belong to their own
	// instances; the legacy assignment to dev fills nobody's quota.
	cv831CheckActions(t, "run1 lead", rep.member(run1, "lead").Actions,
		[]cv831Action{{Kind: "assign", To: "dev"}})
	dev1 := rep.member(run1, "dev")
	cv831CheckActions(t, "run1 dev", dev1.Actions,
		[]cv831Action{{Kind: "done"}, {Kind: "command"}})
	if dev1.Actions[0].Round != 1 {
		t.Fatalf("run1 dev actions carry round 1: %+v", dev1.Actions)
	}

	// Run two's dev: latest three of its own five meaningful events — the
	// two sent messages and its done — not the raw tail (which ends with
	// notes, lead's asked and the reviewer's decision).
	dev2 := rep.member(run2, "dev")
	cv831CheckActions(t, "run2 dev", dev2.Actions,
		[]cv831Action{{Kind: "message", To: "ops"}, {Kind: "message", To: "ops"}, {Kind: "done"}})
	ops := rep.member(run2, "ops")
	cv831CheckActions(t, "run2 ops", ops.Actions,
		[]cv831Action{{Kind: "message", To: "dev"}, {Kind: "message", To: "dev"}})
	// The newest one is bodyless: no invented text is shown for it.
	if ops.Actions[0].Text != "" {
		t.Fatalf("a bodyless message shows no invented text: %+v", ops.Actions[0])
	}
	// Production records asked without a To: still attributed, no receiver.
	cv831CheckActions(t, "run2 lead", rep.member(run2, "lead").Actions,
		[]cv831Action{{Kind: "asked"}, {Kind: "assign", To: "dev"}})
	cv831CheckActions(t, "run2 review", rep.member(run2, "review").Actions,
		[]cv831Action{{Kind: "decision"}})

	// The conversation shows both directions to both parties, newest
	// first, keyed by the archived ids the report must locate. No message
	// body and no truncation preview ever enters the report; the bodyless
	// message is the only missing one; each located time matches the
	// archived event's own recorded time.
	am := func(id string) string { return archived(j2.Claim, id) }
	wantSeen := []cv831Msg{
		{ID: am("m8"), Time: archTime[am("m8")], From: "ops", To: "dev", Missing: boolPtr(true)},
		{ID: am("m7"), Time: archTime[am("m7")], From: "dev", To: "ops"},
		{ID: am("m6"), Time: archTime[am("m6")], From: "ops", To: "dev"},
		{ID: am("m5"), Time: archTime[am("m5")], From: "dev", To: "ops"},
	}
	for _, c := range []struct {
		who  string
		conv []cv831Msg
	}{{"run2 dev", dev2.Conversation}, {"run2 ops", rep.member(run2, "ops").Conversation}} {
		if !slices.EqualFunc(c.conv, wantSeen, func(a, b cv831Msg) bool {
			return a.ID == b.ID && a.From == b.From && a.To == b.To && a.Time == b.Time &&
				(a.Missing == nil) == (b.Missing == nil) &&
				(a.Missing == nil || *a.Missing == *b.Missing)
		}) || len(c.conv) != 4 {
			t.Fatalf("%s conversation newest first: got %+v want %+v", c.who, c.conv, wantSeen)
		}
		prev := ""
		for i, e := range c.conv {
			if e.Text != nil || e.Truncated != nil {
				t.Fatalf("%s conversation %d carries no message body or preview: %+v", c.who, i, e)
			}
			at, err := time.Parse(time.RFC3339, e.Time)
			if err != nil {
				t.Fatalf("%s conversation %d carries its recorded time: %+v (%v)", c.who, i, e, err)
			}
			if prev != "" && at.After(prevAt(prev)) {
				t.Fatalf("%s conversation newest first in time: %+v", c.who, c.conv)
			}
			prev = e.Time
		}
	}
	// The archived time comes from the expansion above; the report's
	// locator must name the same event, so its time matches too.
	for _, e := range dev2.Conversation {
		if e.Time != archTime[e.ID] {
			t.Fatalf("conversation %s time %q disagrees with the archived event: %+v", e.ID, e.Time, dev2.Conversation)
		}
	}
	// The bodyless entry is the only missing one and expands to no text.
	for _, e := range dev2.Conversation {
		if (e.Missing != nil && *e.Missing) != (e.ID == am("m8")) {
			t.Fatalf("only the bodyless message is missing: %+v", dev2.Conversation)
		}
	}

	// Every readable body again expands from its own archived locator.
	cv831ExpandBody(t, h, dev2.Conversation, am("m5"), normal)
	cv831ExpandBody(t, h, dev2.Conversation, am("m7"), long)
	cv831ExpandBody(t, h, dev2.Conversation, am("m6"), "on it")
	cv831ExpandBody(t, h, dev2.Conversation, am("m8"), "")

	// Beta's same-named dev is another world: its own actions and locator,
	// whose id does not resolve inside demo's scope.
	betaRep := cv831Report(t, h, "beta").member(run3, "dev")
	cv831CheckActions(t, "beta dev", betaRep.Actions, []cv831Action{{Kind: "message", To: "lead"}})
	if len(betaRep.Conversation) != 1 || betaRep.Conversation[0].ID != ab1 ||
		betaRep.Conversation[0].From != "dev" || betaRep.Conversation[0].To != "lead" {
		t.Fatalf("beta dev conversation: %+v", betaRep.Conversation)
	}
	if w := cv831Get(t, h, "/api/logs/event?project=demo&issue=opaque&id="+ab1); w.Code != http.StatusNotFound {
		t.Fatalf("beta's archived id must not resolve in demo's scope: %d", w.Code)
	}
}

// cv831ExpandBody expands one conversation entry through the authorized log
// detail and checks its exact original body.
func cv831ExpandBody(t *testing.T, h http.Handler, conv []cv831Msg, id, want string) {
	t.Helper()
	for _, e := range conv {
		if e.ID == id {
			w, loc := cv831Expand(t, h, "demo", id)
			if w.Code != http.StatusOK {
				t.Fatalf("expand %s: %d %s", id, w.Code, w.Body.String())
			}
			if loc.Event.Text != want {
				t.Fatalf("expand %s body: got %q want %q", id, loc.Event.Text, want)
			}
			return
		}
	}
	t.Fatalf("conversation lacks %s: %+v", id, conv)
}

func boolPtr(b bool) *bool { return &b }
