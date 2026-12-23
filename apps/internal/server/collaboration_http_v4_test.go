package server

// Black-box HTTP acceptance for the V4 collaboration extension (#831): the
// existing per-issue collaboration query gains, per member instance, the
// member's own latest at most three meaningful actions and the bidirectional
// visible message conversation. Everything is verified through the real
// console entry points — GET /api/logs/collaboration for the report and
// GET /api/logs/event for expanding a message's readable body — decoded as
// plain JSON, without any new Go DTO: the response contract is what the
// HTTP body says, not a server-side struct. The projection invents nothing:
// same-named members of different runs and of different projects stay
// separate, only the acting member's own events enter its actions (received
// messages, identity, system and unrelated events never do), long message
// bodies are located through the authorized log detail and never truncated
// into silence, and old records without a session stay unattributed history
// that fills nobody's quota.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/connector"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// cv831Tail marks the far end of the long message body: a truncated preview
// must never contain it, the expanded original must.
const cv831Tail = "TAIL-OF-LONG-831"

// cv831Server builds one console with two projects that share the same
// issue number, so the acceptance proves same-number issues stay separated
// by project. The demo issue runs twice (two claim sessions); the beta
// issue joins only afterwards, so each claim is deterministic.
func cv831Server(t *testing.T) (*Server, *fixture, *fixture) {
	t.Helper()
	d := testRepo(t)
	d2 := testRepo(t)
	project := p.Project{Name: "demo", Kind: "local", Path: d, Base: "main", Manual: true}
	other := p.Project{Name: "beta", Kind: "local", Path: d2, Base: "main", Manual: true}
	f := &fixture{issues: []p.Issue{{ID: "opaque", Title: "work", Body: "goal"}}, base: seed.base}
	fb := &fixture{issues: nil, base: seed.base, pr: p.PR{}}
	root := t.TempDir()
	s, err := New(root, []p.Project{project, other}, map[string]p.Host{"demo": f, "beta": fb}, false)
	if err != nil {
		t.Fatal(err)
	}
	return s, f, fb
}

// cv831Log records one event the way a Team would, under its own run's
// claim-derived session marker (or deliberately without one for old
// unattributed history).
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

// cv831Get queries the console the way a browser does.
func cv831Get(t *testing.T, h http.Handler, user, pass, target string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, target, nil)
	if user != "" {
		r.SetBasicAuth(user, pass)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// cv831Report fetches and decodes one collaboration report as plain JSON:
// no server-side DTO, the wire contract is the assertion target.
func cv831Report(t *testing.T, h http.Handler, project string) map[string]any {
	t.Helper()
	w := cv831Get(t, h, "admin", "pass", "/api/logs/collaboration?project="+project+"&issue=opaque")
	if w.Code != http.StatusOK {
		t.Fatalf("%s collaboration %d %s", project, w.Code, w.Body.String())
	}
	var rep map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &rep); err != nil {
		t.Fatalf("%s collaboration must decode as JSON: %v\n%s", project, err, w.Body.String())
	}
	return rep
}

// cv831Members indexes the report's members by (session, id): one entry per
// member instance, never merged by name.
func cv831Members(t *testing.T, rep map[string]any) map[string]map[string]any {
	t.Helper()
	raw, ok := rep["members"].([]any)
	if !ok {
		t.Fatalf("report carries members: %s", rep)
	}
	out := map[string]map[string]any{}
	for _, m := range raw {
		mm, ok := m.(map[string]any)
		if !ok {
			t.Fatalf("member entry decodes: %s", m)
		}
		id, _ := mm["id"].(string)
		session, _ := mm["session"].(string)
		if id == "" || session == "" {
			t.Fatalf("member carries id and session: %s", mm)
		}
		if _, dup := out[session+"/"+id]; dup {
			t.Fatalf("member instance repeated: %s/%s", session, id)
		}
		out[session+"/"+id] = mm
	}
	return out
}

func cv831List(t *testing.T, m map[string]any, field, owner string) []map[string]any {
	t.Helper()
	raw, ok := m[field].([]any)
	if !ok {
		t.Fatalf("%s carries %s: %s", owner, field, m)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		em, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("%s %s entry decodes: %s", owner, field, e)
		}
		out = append(out, em)
	}
	return out
}

// cv831ActionKinds reads an actions list down to its kind/to pairs, newest
// first, and checks every entry carries its locating facts (id, time).
func cv831ActionKinds(t *testing.T, actions []map[string]any, owner string) [][2]string {
	t.Helper()
	out := make([][2]string, 0, len(actions))
	for i, a := range actions {
		kind, _ := a["kind"].(string)
		to, _ := a["to"].(string)
		id, _ := a["id"].(string)
		at, _ := a["time"].(string)
		if kind == "" {
			t.Fatalf("%s action %d names its kind: %s", owner, i, a)
		}
		if id == "" {
			t.Fatalf("%s action %d carries its event locator: %s", owner, i, a)
		}
		if _, err := time.Parse(time.RFC3339, at); err != nil {
			t.Fatalf("%s action %d carries its recorded time: %s (%v)", owner, i, a, err)
		}
		out = append(out, [2]string{kind, to})
	}
	return out
}

// cv831Expand locates one event through the real authorized log detail the
// console uses.
func cv831Expand(t *testing.T, h http.Handler, project, id string) (*httptest.ResponseRecorder, p.LogOriginal) {
	t.Helper()
	q := "/api/logs/event?project=" + project + "&issue=opaque&id=" + id
	w := cv831Get(t, h, "admin", "pass", q)
	if w.Code != http.StatusOK {
		return w, p.LogOriginal{}
	}
	var loc p.LogOriginal
	if err := json.Unmarshal(w.Body.Bytes(), &loc); err != nil {
		t.Fatalf("event expansion decodes: %v\n%s", err, w.Body.String())
	}
	return w, loc
}

// cv831IDs collects the event locators of one conversation list.
func cv831IDs(t *testing.T, v any, where string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	list, ok := v.([]any)
	if !ok {
		t.Fatalf("%s is a list: %s", where, v)
	}
	for _, e := range list {
		if id, _ := e.(map[string]any)["id"].(string); id != "" {
			out[id] = true
		}
	}
	return out
}

// TestCollaborationV4ActionsAndConversation runs the whole acceptance over
// one live console: same-named workers of two runs and of two projects stay
// separate with their own latest three actions; workers messaging each other
// are visible to both parties in the right direction; long and bodyless
// messages are distinguishable and the readable body always comes from the
// authorized log detail; consecutive unrelated events never crowd the
// latest-three window; and unauthenticated calls stay closed.
func TestCollaborationV4ActionsAndConversation(t *testing.T) {
	t.Parallel()
	s, f, fb := cv831Server(t)

	// Run one: the demo issue's first run, with the same-named worker and
	// two old unattributed events that carry no session marker at all.
	j1, r1 := ready(t, s)
	run1 := p.RunSession(j1.Claim)
	cv831Log(t, s, j1.Claim, "", p.Event{ID: "u1", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Text: "old run assignment"})
	cv831Log(t, s, j1.Claim, "", p.Event{ID: "u2", Agent: "legacy", Role: "worker", Kind: "message", To: "lead", Text: "old chatter"})
	cv831Log(t, s, j1.Claim, run1, cv831Profile("dev", "worker", "designer", "设计师", "dv100001"))
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "a1", Agent: "dev", Role: "worker", Kind: "assign", To: "dev", Delegation: 1, Text: "run one task"})
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "c1", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1})
	cv831Log(t, s, j1.Claim, run1, p.Event{ID: "d1", Agent: "dev", Role: "worker", Kind: "done", Delegation: 1, Text: "run one done"})
	if err := s.Finish(t.Context(), j1.Claim, r1); err != nil {
		t.Fatal(err)
	}
	f.pr = p.PR{}

	// Run two reclaims the same issue: a second session whose same-named
	// dev works with a second worker, ops. The recorded sequence stacks
	// consecutive unrelated events around the meaningful ones and ends
	// with events that belong to other members.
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
	cv831Log(t, s, j2.Claim, run2, cv831Profile("dev", "worker", "designer", "设计师", "dv100001"))
	cv831Log(t, s, j2.Claim, run2, cv831Profile("ops", "worker", "ops", "运维", "op100001"))
	cv831Log(t, s, j2.Claim, run2, cv831Profile("review", "reviewer", "builtin", "", "aa110001"))
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "a2", Agent: "lead", Role: "lead", Kind: "assign", To: "dev", Delegation: 1, Text: "run two task"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "c2", Agent: "dev", Role: "worker", Kind: "command", Delegation: 1})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "d2", Agent: "dev", Role: "worker", Kind: "done", Delegation: 1, Text: "run two done"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "m5", Agent: "dev", Role: "worker", Kind: "message", To: "ops", Text: normal})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "m6", Agent: "ops", Role: "worker", Kind: "message", To: "dev", Text: "on it"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "m7", Agent: "dev", Role: "worker", Kind: "message", To: "ops", Text: long})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "m8", Agent: "ops", Role: "worker", Kind: "message", To: "dev"}) // bodyless
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "n1", Agent: "dev", Role: "worker", Kind: "note", Text: "unrelated"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "n2", Agent: "dev", Role: "worker", Kind: "note", Text: "unrelated too"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "k1", Agent: "lead", Role: "lead", Kind: "asked", To: "dev", Text: "needs_input: which icon?"})
	cv831Log(t, s, j2.Claim, run2, p.Event{ID: "v1", Agent: "review", Role: "reviewer", Kind: "decision", Text: "approve: ready", ReviewRound: 1})
	if err := s.Finish(t.Context(), j2.Claim, p.Result{Status: "needs_input", Summary: "hold for input"}); err != nil {
		t.Fatal(err)
	}

	// The beta project's same-numbered issue joins only now, so the third
	// claim is deterministic and its same-named dev is another project's
	// entirely separate member instance.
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
	h := s.Handler("private", "admin", "pass", conn)

	// Without console credentials both entry points stay closed.
	if w := cv831Get(t, h, "", "", "/api/logs/collaboration?project=demo&issue=opaque"); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated collaboration %d", w.Code)
	}
	if w := cv831Get(t, h, "", "", "/api/logs/event?project=demo&issue=opaque&id=x"); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated event detail %d", w.Code)
	}

	rep := cv831Report(t, h, "demo")
	members := cv831Members(t, rep)

	// Old history without a session stays unattributed: counted as
	// history, never attached to a same-named member and never shown as
	// a member of its own.
	if n, _ := rep["unattributed"].(float64); n < 2 {
		t.Fatalf("unattributed old events are counted: %s", rep["unattributed"])
	}
	if _, found := members["/legacy"]; found {
		t.Fatalf("an unattributed event must not invent a member: %s", members)
	}

	// Same-named dev of the two demo runs: two separate member instances,
	// each with its own actions window.
	dev1, ok := members[run1+"/dev"]
	if !ok {
		t.Fatalf("run one's dev is a member of its own: %s", members)
	}
	dev2, ok := members[run2+"/dev"]
	if !ok {
		t.Fatalf("run two's dev is a member of its own: %s", members)
	}
	if dev1["id"] != dev2["id"] || dev1["session"] == dev2["session"] {
		t.Fatalf("same id, different runs: %s vs %s", dev1, dev2)
	}

	// Run one's dev: exactly its own three meaningful events, newest
	// first — the unattributed assignment to the same name belongs to no
	// member and fills nobody's quota.
	got := cv831ActionKinds(t, cv831List(t, dev1, "actions", "run1 dev"), "run1 dev")
	want := [][2]string{{"done", ""}, {"command", ""}, {"assign", ""}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("run1 dev actions newest first: got %v want %v", got, want)
	}
	for _, a := range cv831List(t, dev1, "actions", "run1 dev") {
		if r, _ := a["round"].(float64); r != 1 {
			t.Fatalf("run1 dev action carries its round: %s", a)
		}
	}

	// Run two's dev: the latest three of its own five meaningful events —
	// the two messages it sent and its done — not the raw tail of the
	// log (which ends with ops's events, notes and other members' facts).
	got = cv831ActionKinds(t, cv831List(t, dev2, "actions", "run2 dev"), "run2 dev")
	want = [][2]string{{"message", "ops"}, {"message", "ops"}, {"done", ""}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("run2 dev actions newest first: got %v want %v", got, want)
	}
	for _, a := range cv831List(t, dev2, "actions", "run2 dev") {
		txt, _ := a["text"].(string)
		if strings.Contains(txt, cv831Tail) || strings.Contains(txt, "rerun the export suite") {
			t.Fatalf("a message action never carries the raw body: %s", a)
		}
	}
	devActions := cv831List(t, dev2, "actions", "run2 dev")
	_, doneLoc := cv831Expand(t, h, "demo", devActions[2]["id"].(string))
	if doneLoc.Event.Kind != "done" {
		t.Fatalf("an action locates its own event: %+v", doneLoc.Event)
	}

	// ops sent two messages: exactly those two, oldest dropped before
	// padding from other members' or received events.
	ops, ok := members[run2+"/ops"]
	if !ok {
		t.Fatalf("run two's ops is a member of its own: %s", members)
	}
	got = cv831ActionKinds(t, cv831List(t, ops, "actions", "run2 ops"), "run2 ops")
	want = [][2]string{{"message", "dev"}, {"message", "dev"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("run2 ops actions newest first: got %v want %v", got, want)
	}
	// The newest one is bodyless: no usable text is shown for it, not an
	// invented one.
	bodyless := cv831List(t, ops, "actions", "run2 ops")[0]
	if txt, _ := bodyless["text"].(string); strings.TrimSpace(txt) != "" {
		t.Fatalf("a bodyless message shows no invented text: %s", bodyless)
	}

	// Lead and reviewer keep their own actions — asked and the review
	// conclusion — not each other's and not the workers'.
	lead, ok := members[run2+"/lead"]
	if !ok {
		t.Fatalf("run two's lead is a member of its own: %s", members)
	}
	got = cv831ActionKinds(t, cv831List(t, lead, "actions", "run2 lead"), "run2 lead")
	if fmt.Sprint(got) != fmt.Sprint([][2]string{{"asked", "dev"}}) {
		t.Fatalf("run2 lead actions: %v", got)
	}
	reviewer, ok := members[run2+"/review"]
	if !ok {
		t.Fatalf("run two's reviewer is a member of its own: %s", members)
	}
	got = cv831ActionKinds(t, cv831List(t, reviewer, "actions", "run2 review"), "run2 review")
	if fmt.Sprint(got) != fmt.Sprint([][2]string{{"decision", ""}}) {
		t.Fatalf("run2 reviewer actions: %v", got)
	}

	// The conversation shows both directions to both parties, newest
	// first: dev's four visible messages and ops's mirror of the same.
	devConv := cv831List(t, dev2, "conversation", "run2 dev")
	opsConv := cv831List(t, ops, "conversation", "run2 ops")
	if len(devConv) != 4 || len(opsConv) != 4 {
		t.Fatalf("both parties see all four messages: %d vs %d", len(devConv), len(opsConv))
	}
	type cvMsg struct {
		from, to string
		missing  bool
		id       string
	}
	// The conversation stays a locator whitelist: no message body and no
	// truncation preview ever enters the report — private message text
	// stays in the archive, reachable only through the authorized log
	// detail by id.
	cv831Read := func(entries []map[string]any, who string) []cvMsg {
		t.Helper()
		out := make([]cvMsg, 0, len(entries))
		for i, e := range entries {
			from, _ := e["from"].(string)
			to, _ := e["to"].(string)
			id, _ := e["id"].(string)
			if from == "" || to == "" {
				t.Fatalf("%s conversation %d names both parties: %s", who, i, e)
			}
			if _, has := e["text"]; has {
				t.Fatalf("%s conversation %d carries no message body: %s", who, i, e)
			}
			if _, has := e["truncated"]; has {
				t.Fatalf("%s conversation %d carries no truncation preview: %s", who, i, e)
			}
			_, missing := e["missing"]
			out = append(out, cvMsg{from: from, to: to, missing: missing, id: id})
		}
		return out
	}
	devSeen := cv831Read(devConv, "run2 dev")
	opsSeen := cv831Read(opsConv, "run2 ops")
	wantSeen := []cvMsg{
		{from: "ops", to: "dev", missing: true}, // bodyless, newest
		{from: "dev", to: "ops"},                // long
		{from: "ops", to: "dev"},                // normal reply
		{from: "dev", to: "ops"},                // normal sent
	}
	if fmt.Sprint(devSeen) != fmt.Sprint(wantSeen) {
		t.Fatalf("dev conversation newest first: got %v want %v", devSeen, wantSeen)
	}
	if fmt.Sprint(opsSeen) != fmt.Sprint(wantSeen) {
		t.Fatalf("ops conversation mirrors dev's: got %v want %v", opsSeen, wantSeen)
	}

	// The readable body always comes from the authorized log detail: the
	// normal messages expand to their exact original text, and the long
	// message expands to the full body including its far end — reachable
	// from both parties' entries by id, with no truncation in between.
	cv831ExpandCheck := func(entries []map[string]any, who, wantText string) {
		t.Helper()
		found := 0
		for _, e := range entries {
			id, _ := e["id"].(string)
			if id == "" {
				continue
			}
			w, loc := cv831Expand(t, h, "demo", id)
			if w.Code != http.StatusOK {
				t.Fatalf("%s expands its message %s: %d %s", who, id, w.Code, w.Body.String())
			}
			if loc.Event.Text == wantText {
				found++
			}
		}
		if found == 0 {
			t.Fatalf("%s reaches the original body through the log detail", who)
		}
	}
	cv831ExpandCheck(devConv, "run2 dev", normal)
	cv831ExpandCheck(devConv, "run2 dev", long)
	cv831ExpandCheck(opsConv, "run2 ops", normal)
	cv831ExpandCheck(opsConv, "run2 ops", long)
	// The bodyless message carries no locator that pretends to have a
	// body: its entry cannot expand into text.
	for _, e := range devConv {
		if missing, _ := e["missing"].(bool); missing {
			if id, _ := e["id"].(string); id != "" {
				if _, loc := cv831Expand(t, h, "demo", id); loc.Event.Text != "" {
					t.Fatalf("a missing body never expands into text: %s", loc.Event.Text)
				}
			}
		}
	}

	// The other project's same-numbered issue is a different world: its
	// same-named dev owns its own actions, its own session, and none of
	// its event locators resolve inside demo's scope.
	betaRep := cv831Report(t, h, "beta")
	betaMembers := cv831Members(t, betaRep)
	betaDev, ok := betaMembers[run3+"/dev"]
	if !ok {
		t.Fatalf("beta's dev is a member of its own: %s", betaMembers)
	}
	got = cv831ActionKinds(t, cv831List(t, betaDev, "actions", "beta dev"), "beta dev")
	if fmt.Sprint(got) != fmt.Sprint([][2]string{{"message", "lead"}}) {
		t.Fatalf("beta dev actions: %v", got)
	}
	if len(cv831List(t, betaDev, "conversation", "beta dev")) != 1 {
		t.Fatalf("beta dev conversation: %s", betaDev["conversation"])
	}
	betaIDs := cv831IDs(t, betaDev["conversation"], "beta conversation")
	for id := range betaIDs {
		if w := cv831Get(t, h, "admin", "pass", "/api/logs/event?project=demo&issue=opaque&id="+id); w.Code != http.StatusNotFound {
			t.Fatalf("beta's event id must not resolve in demo's scope: %d", w.Code)
		}
		if w, _ := cv831Expand(t, h, "beta", id); w.Code != http.StatusOK {
			t.Fatalf("beta's own scope resolves its event: %d", w.Code)
		}
	}
}
