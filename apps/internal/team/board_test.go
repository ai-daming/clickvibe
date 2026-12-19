package team

// MCP-level tests for the cv_board_read / cv_board_post tools over a
// simulated board sink: schema and permission handling, argument mapping,
// rendering, failure paths, receipt replay and session closure.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// boardSession opens one MCP tool session for a member of a small project.
func boardSession(t *testing.T, sink p.Sink, role string) (*team, *toolSession) {
	t.Helper()
	tm := &team{
		job: p.Job{Board: true, Project: p.Project{
			Name:           "alpha",
			WorkerProfiles: map[string]p.Profile{"go-dev": {ID: "go-dev", Name: "Go Worker"}},
		}},
		sink: sink,
		members: map[string]*member{
			"lead": {id: "lead", role: "lead"},
			"dev":  {id: "dev", role: "worker"},
			"rev":  {id: "rev", role: "reviewer"},
		},
		inbox: map[string][]msg{},
		wake:  make(chan struct{}, 1),
	}
	return tm, newSession(context.Background(), tm, tm.members[role], false)
}

func boardRPC(t *testing.T, sess *toolSession, body string) string {
	t.Helper()
	w := httptest.NewRecorder()
	sess.handler().ServeHTTP(w, httptest.NewRequest("POST", "http://127.0.0.1/", strings.NewReader(body)))
	if w.Code != 200 || !json.Valid(w.Body.Bytes()) {
		t.Fatal(w.Code, w.Body.String())
	}
	return w.Body.String()
}

// boardCall posts one tools/call request through the real MCP handler.
func boardCall(t *testing.T, sess *toolSession, id int, name, args string) modeltools.Result {
	t.Helper()
	var res struct {
		Result modeltools.Result `json:"result"`
	}
	body := boardRPC(t, sess, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args))
	if err := json.Unmarshal([]byte(body), &res); err != nil || len(res.Result.Content) == 0 {
		t.Fatal(body, err)
	}
	return res.Result
}

// boardProperties lists the input schema properties of one tool, nil when
// the tool is not offered to the session.
func boardProperties(t *testing.T, sess *toolSession, tool string) map[string]json.RawMessage {
	t.Helper()
	var list struct {
		Result struct {
			Tools []modeltools.Definition `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(boardRPC(t, sess, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)), &list); err != nil {
		t.Fatal(err)
	}
	for _, d := range list.Result.Tools {
		if d.Name == tool {
			var schema struct {
				Properties map[string]json.RawMessage `json:"properties"`
			}
			if err := json.Unmarshal(d.Schema, &schema); err != nil {
				t.Fatal(err)
			}
			return schema.Properties
		}
	}
	return nil
}

func TestBoardMCPSchemaPermissionsAndMapping(t *testing.T) {
	sink := &memSink{}
	_, worker := boardSession(t, sink, "dev")
	_, lead := boardSession(t, sink, "lead")

	// The worker filter is a plain optional string offered to the lead only:
	// the schema never enumerates profile IDs, so historical IDs stay
	// readable and the server owns the final permission decision.
	wp := boardProperties(t, worker, "cv_board_read")
	if wp == nil {
		t.Fatal("cv_board_read not offered")
	}
	if _, ok := wp["worker"]; ok {
		t.Fatal("only the lead schema may offer the worker filter")
	}
	for _, k := range []string{"query", "project", "issue", "before", "mine", "limit"} {
		if _, ok := wp[k]; !ok {
			t.Fatal("missing cv_board_read parameter", k)
		}
	}
	if !strings.Contains(string(wp["mine"]), `"boolean"`) {
		t.Fatal("mine must be boolean", string(wp["mine"]))
	}
	var lim struct {
		Minimum *int `json:"minimum"`
		Maximum *int `json:"maximum"`
	}
	if err := json.Unmarshal(wp["limit"], &lim); err != nil || lim.Minimum == nil || *lim.Minimum != 1 || lim.Maximum == nil || *lim.Maximum != 100 {
		t.Fatal("limit must be bounded to 1..100", string(wp["limit"]), err)
	}
	for _, role := range []string{"dev", "rev"} {
		_, sess := boardSession(t, sink, role)
		if props := boardProperties(t, sess, "cv_board_read"); props == nil || props["worker"] != nil {
			t.Fatal(role, "must not select a worker filter")
		}
	}
	var ws struct {
		Type string   `json:"type"`
		Enum []string `json:"enum"`
	}
	if err := json.Unmarshal(boardProperties(t, lead, "cv_board_read")["worker"], &ws); err != nil || ws.Type != "string" || ws.Enum != nil {
		t.Fatal("lead worker filter must be a plain optional string")
	}

	// No old aliases, and the tools stay closed when the board is off.
	off := &team{job: p.Job{}, sink: sink, members: map[string]*member{"dev": {id: "dev", role: "worker"}}, inbox: map[string][]msg{}}
	sessOff := newSession(context.Background(), off, off.members["dev"], false)
	for _, tool := range []string{"cv_board_read", "cv_board_post"} {
		if props := boardProperties(t, sessOff, tool); props != nil {
			t.Fatal("board tool offered while the board is disabled", tool)
		}
	}
	id := 0
	next := func() int { id++; return id }
	for _, name := range []string{"cv_read", "cv_post"} {
		if boardProperties(t, worker, name) != nil {
			t.Fatal("old tool still advertised", name)
		}
		if res := boardCall(t, worker, next(), name, `{}`); !res.IsError {
			t.Fatal("old tool alias accepted", name, res)
		}
	}

	// Invalid arguments are rejected before reaching the sink; every call
	// carries its own JSON-RPC ID so a repeat cannot mask an assertion.
	for _, tc := range []struct {
		sess            *toolSession
		name, args, why string
	}{
		{worker, "cv_board_read", `{"agent":"lead","role":"lead","query":"x"}`, "identity is never a model argument"},
		{worker, "cv_board_read", `{"worker":"go-dev"}`, "workers cannot select the filter"},
		{worker, "cv_board_post", `{}`, "post without message"},
		{lead, "cv_board_read", `{"limit":0}`, "limit below the schema bound"},
		{lead, "cv_board_read", `{"limit":101}`, "limit above the schema bound"},
		{lead, "cv_board_read", `{"worker":"go-dev","mine":true}`, "worker is exclusive with mine"},
		{lead, "cv_board_read", `{"worker":"x","project":"beta"}`, "worker only filters the current project"},
	} {
		if res := boardCall(t, tc.sess, next(), tc.name, tc.args); !res.IsError {
			t.Fatal("expected rejection:", tc.why, tc.args, res)
		}
	}

	// Valid calls map onto the wire request with identity from the session.
	var reqs []p.BoardRequest
	shared := &memSink{onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		reqs = append(reqs, r)
		if r.Op == "post" {
			return []p.Post{{BoardRequest: p.BoardRequest{ID: "new-7", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
		}
		return nil, nil
	}}
	_, wsess := boardSession(t, shared, "dev")
	_, lsess := boardSession(t, shared, "lead")
	for _, tc := range []struct {
		sess       *toolSession
		name, args string
	}{
		{lsess, "cv_board_read", `{"worker":"legacy-2019"}`}, // historical profile, project omitted
		{lsess, "cv_board_read", `{"worker":"go-dev","project":"alpha","limit":100}`},
		{lsess, "cv_board_read", `{"worker":"x","mine":false}`},
		{wsess, "cv_board_read", `{"query":"hello","limit":5}`},
		{wsess, "cv_board_read", `{}`},
		{wsess, "cv_board_post", `{"message":"note","quotes":["p1","p2"]}`},
	} {
		if res := boardCall(t, tc.sess, next(), tc.name, tc.args); res.IsError {
			t.Fatal("valid call rejected", tc.name, tc.args, res)
		}
	}
	if len(reqs) != 6 {
		t.Fatal("unexpected board requests", len(reqs))
	}
	check := func(i int, op, agent, role string) p.BoardRequest {
		t.Helper()
		r := reqs[i]
		if r.Op != op || r.Agent != agent || r.Role != role || r.ID == "" {
			t.Fatal("identity must come from the current member", r)
		}
		return r
	}
	if r := check(0, "read", "lead", "lead"); r.Filter.Worker != "legacy-2019" || r.Filter.Project != "alpha" || r.Filter.Limit != 20 || r.Filter.Mine {
		t.Fatal("worker filter must pin the current project and default the limit", r.Filter)
	}
	if r := check(1, "read", "lead", "lead"); r.Filter.Worker != "go-dev" || r.Filter.Project != "alpha" || r.Filter.Limit != 100 {
		t.Fatal("explicit project and limit not mapped", r.Filter)
	}
	if r := check(2, "read", "lead", "lead"); r.Filter.Worker != "x" || r.Filter.Mine {
		t.Fatal("mine=false must be accepted with worker", r.Filter)
	}
	if r := check(3, "read", "dev", "worker"); r.Query != "hello" || r.Filter == nil || r.Filter.Limit != 5 {
		t.Fatal("query/limit not mapped", r)
	}
	if r := check(4, "read", "dev", "worker"); r.Filter == nil || r.Filter.Limit != 20 || r.Query != "" {
		t.Fatal("default limit must be 20", r.Filter)
	}
	if r := check(5, "post", "dev", "worker"); r.Text != "note" || !slices.Equal(r.Quotes, []string{"p1", "p2"}) || r.Filter != nil {
		t.Fatal("message/quotes not mapped", r)
	}
	// The request context stays in the member's history, like every other tool.
	hist := strings.Join(wsess.me.hist, "\n")
	if !strings.Contains(hist, "cv_board_read request — hello") || !strings.Contains(hist, "cv_board_post request — note") || !strings.Contains(hist, "p1, p2") {
		t.Fatal("board requests must be remembered", hist)
	}
}

func TestBoardMCPReadPostQuotesAndPaging(t *testing.T) {
	store := []p.Post{
		{BoardRequest: p.BoardRequest{ID: "p1", Agent: "dev", Role: "worker", Op: "post", Text: "first", Quotes: []string{"p0"}},
			Time: "2026-01-01T00:00:00Z", Project: "alpha", Issue: "I-1", AuthorDisplay: "Dev One",
			QuotePreviews: []p.BoardQuote{{ID: "p0", Project: "alpha", Issue: "I-1", AuthorDisplay: "Lead", Role: "lead", Excerpt: "welcome"}}},
		{BoardRequest: p.BoardRequest{ID: "p2", Agent: "lead", Role: "lead", Op: "post", Text: "second"},
			Time: "2026-01-02T00:00:00Z", Project: "alpha", Issue: "I-1", NextBefore: "cur-2",
			Profile: &p.Profile{ID: "hidden-id", Name: "Lead Name", Description: "hidden-desc"}},
		{BoardRequest: p.BoardRequest{ID: "p3", Agent: "rev", Role: "reviewer", Op: "post", Text: "third"},
			Time: "2026-01-03T00:00:00Z", Project: "beta"},
	}
	var last p.BoardRequest
	sink := &memSink{onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		last = r
		if r.Op == "post" {
			return []p.Post{{BoardRequest: p.BoardRequest{ID: "new-9", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
		}
		if r.Filter.Before == "cur-2" {
			return store[2:3], nil
		}
		return store[0:2], nil
	}}
	_, sess := boardSession(t, sink, "dev")

	// The rendered page decodes back into the wire post type; an empty
	// AuthorDisplay falls back to the profile name, then the agent.
	var page struct {
		Posts      []p.Post `json:"posts"`
		NextBefore string   `json:"next_before"`
	}
	text := boardCall(t, sess, 1, "cv_board_read", `{}`).Content[0]["text"]
	if err := json.Unmarshal([]byte(text), &page); err != nil {
		t.Fatal(text, err)
	}
	if len(page.Posts) != 2 || page.NextBefore != "cur-2" || strings.Count(text, "next_before") != 1 {
		t.Fatal("page must end with exactly one cursor", text)
	}
	q := page.Posts[0]
	if q.ID != "p1" || q.Project != "alpha" || q.Issue != "I-1" || q.Role != "worker" || q.Agent != "dev" ||
		q.AuthorDisplay != "Dev One" || q.Time == "" || q.Text != "first" ||
		!slices.Equal(q.Quotes, []string{"p0"}) || len(q.QuotePreviews) != 1 || q.QuotePreviews[0].Excerpt != "welcome" {
		t.Fatal("post fields incomplete", q)
	}
	if !strings.Contains(text, `"author_display":"Lead Name"`) {
		t.Fatal("missing profile-name fallback for the author display", text)
	}
	if strings.Contains(text, `"profile"`) || strings.Contains(text, "hidden-id") || strings.Contains(text, "hidden-desc") || strings.Contains(text, `"op"`) {
		t.Fatal("private fields leaked", text)
	}

	// The cursor continues the read; the last page carries no stale cursor.
	text = boardCall(t, sess, 2, "cv_board_read", `{"before":"cur-2"}`).Content[0]["text"]
	if last.Filter == nil || last.Filter.Before != "cur-2" {
		t.Fatal("cursor not passed through", last)
	}
	if strings.Contains(text, "next_before") || !strings.Contains(text, `"author_display":"rev"`) {
		t.Fatal("expected the agent fallback and no stale cursor", text)
	}
	if !strings.Contains(text, `"id":"p3"`) || strings.Contains(text, `"id":"p1"`) {
		t.Fatal("unexpected page content", text)
	}

	// A post returns its own ID for later quotes.
	last = p.BoardRequest{}
	res := boardCall(t, sess, 3, "cv_board_post", `{"message":"posted","quotes":["p1"]}`)
	if last.Op != "post" || last.Agent != "dev" || last.Role != "worker" || last.Text != "posted" || !slices.Equal(last.Quotes, []string{"p1"}) {
		t.Fatal("post request not mapped", last)
	}
	if res.IsError || !strings.Contains(res.Content[0]["text"], `"id":"new-9"`) {
		t.Fatal("post must return its id", res)
	}
}

func TestBoardMCPFailureReceiptsAndClose(t *testing.T) {
	sink := &memSink{boardErr: true}
	tm, sess := boardSession(t, sink, "dev")

	out := boardCall(t, sess, 1, "cv_board_post", `{"message":"hello"}`)
	if !out.IsError || !strings.Contains(out.Content[0]["text"], "board down") {
		t.Fatal(out)
	}
	if notes := tm.drain("dev"); len(notes) != 1 || !strings.Contains(notes[0].Text, "Continue without the board") {
		t.Fatal("expected a non-blocking note", notes)
	}
	// The failure must not block the session: ordinary tools still work.
	if res := boardCall(t, sess, 2, "cv_talk", `{"to":"lead","message":"still here"}`); res.IsError {
		t.Fatal(res)
	}
	if got := tm.drain("lead"); len(got) != 1 || got[0].Text != "still here" {
		t.Fatal(got)
	}

	// A repeated post with the same tool request ID replays the receipt and
	// must not reach the sink twice.
	hits := 0
	ok := &memSink{onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		hits++
		return []p.Post{{BoardRequest: p.BoardRequest{ID: "kept-1", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
	}}
	_, sess2 := boardSession(t, ok, "dev")
	first := boardCall(t, sess2, 7, "cv_board_post", `{"message":"once"}`)
	replay := boardCall(t, sess2, 7, "cv_board_post", `{"message":"once"}`)
	if hits != 1 || first.IsError || replay.IsError || first.Content[0]["text"] != replay.Content[0]["text"] {
		t.Fatal("receipt replay must not write the post twice", hits, first, replay)
	}

	// An empty response for a post is an error, not a silent success.
	empty := &memSink{onBoard: func(p.BoardRequest) ([]p.Post, error) { return nil, nil }}
	_, sess3 := boardSession(t, empty, "dev")
	if res := boardCall(t, sess3, 8, "cv_board_post", `{"message":"ghost"}`); !res.IsError || !strings.Contains(res.Content[0]["text"], "no id") {
		t.Fatal(res)
	}

	sess2.mu.Lock()
	sess2.closed = true
	sess2.mu.Unlock()
	if res := boardCall(t, sess2, 9, "cv_board_read", `{}`); !res.IsError || !strings.Contains(res.Content[0]["text"], "turn ended") {
		t.Fatal(res)
	}
}
