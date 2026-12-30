package team

// MCP-level tests for the cv_board_read / cv_board_post tools over a
// simulated board sink: schema and permission handling, argument mapping,
// rendering, failure paths, receipt replay and session closure.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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
	for _, k := range []string{"id", "query", "project", "issue", "before", "mine", "sort", "pinned", "limit"} {
		if _, ok := wp[k]; !ok {
			t.Fatal("missing cv_board_read parameter", k)
		}
	}
	if !strings.Contains(string(wp["pinned"]), `"boolean"`) {
		t.Fatal("pinned must be boolean", string(wp["pinned"]))
	}
	if !strings.Contains(string(wp["sort"]), `"quoted"`) || !strings.Contains(string(wp["sort"]), `"newest"`) {
		t.Fatal("sort must advertise newest and quoted", string(wp["sort"]))
	}
	if !strings.Contains(string(wp["id"]), `"string"`) {
		t.Fatal("id must be string", string(wp["id"]))
	}
	if postProps := boardProperties(t, worker, "cv_board_post"); postProps == nil || postProps["id"] != nil {
		t.Fatal("cv_board_post must not advertise id", postProps)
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
		props := boardProperties(t, sess, "cv_board_read")
		if props == nil || props["worker"] != nil || props["id"] == nil {
			t.Fatal(role, "must offer id and must not select a worker filter")
		}
	}
	if props := boardProperties(t, lead, "cv_board_read"); props == nil || props["id"] == nil {
		t.Fatal("lead must offer id filter")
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
		{worker, "cv_board_post", `{"id":"p1","message":"x"}`, "post does not accept id"},
		{worker, "cv_board_post", `{"message":"x","role":"human"}`, "agents cannot post as human"},
		{worker, "cv_board_post", `{"message":"x","pin_expires_at":"2026-12-27T12:00:00Z"}`, "agents cannot set pin expiry"},
		{worker, "cv_board_read", `{"id":"   "}`, "whitespace-only id"},
		{worker, "cv_board_read", `{"id":"p1 p2"}`, "id containing space"},
		{worker, "cv_board_read", `{"id":"p1\np2"}`, "id containing newline"},
		{worker, "cv_board_read", fmt.Sprintf(`{"id":%q}`, strings.Repeat("a", p.BoardMaxIDLen+1)), "id exceeding max length"},
		{worker, "cv_board_read", `{"id":"p1","query":"hello"}`, "id is exclusive with query"},
		{worker, "cv_board_read", `{"id":"p1","project":"alpha"}`, "id is exclusive with project"},
		{worker, "cv_board_read", `{"id":"p1","issue":"1"}`, "id is exclusive with issue"},
		{worker, "cv_board_read", `{"id":"p1","before":"cur"}`, "id is exclusive with before"},
		{worker, "cv_board_read", `{"id":"p1","mine":true}`, "id is exclusive with mine"},
		{lead, "cv_board_read", `{"id":"p1","worker":"go-dev"}`, "id is exclusive with worker"},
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
		{wsess, "cv_board_read", `{"id":"post-123"}`},
		{wsess, "cv_board_read", `{"id":"post-123","limit":1,"mine":false}`},
		{wsess, "cv_board_read", `{"query":"hello","limit":5}`},
		{wsess, "cv_board_read", `{}`},
		{wsess, "cv_board_post", `{"message":"note","quotes":["p1","p2"]}`},
	} {
		if res := boardCall(t, tc.sess, next(), tc.name, tc.args); res.IsError {
			t.Fatal("valid call rejected", tc.name, tc.args, res)
		}
	}
	if len(reqs) != 8 {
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
	if r := check(3, "read", "dev", "worker"); r.Filter == nil || r.Filter.ID != "post-123" || r.ID == r.Filter.ID || r.Filter.Limit != 20 {
		t.Fatal("id filter not mapped separately from request id", r)
	}
	if r := check(4, "read", "dev", "worker"); r.Filter == nil || r.Filter.ID != "post-123" || r.Filter.Limit != 1 || r.Filter.Mine {
		t.Fatal("id filter with limit/mine=false not mapped", r.Filter)
	}
	if r := check(5, "read", "dev", "worker"); r.Query != "hello" || r.Filter == nil || r.Filter.Limit != 5 {
		t.Fatal("query/limit not mapped", r)
	}
	if r := check(6, "read", "dev", "worker"); r.Filter == nil || r.Filter.Limit != 20 || r.Query != "" {
		t.Fatal("default limit must be 20", r.Filter)
	}
	if r := check(7, "post", "dev", "worker"); r.Text != "note" || !slices.Equal(r.Quotes, []string{"p1", "p2"}) || r.Filter != nil {
		t.Fatal("message/quotes not mapped", r)
	}
	// The request context stays in the member's history, like every other tool.
	hist := strings.Join(wsess.me.hist, "\n")
	if !strings.Contains(hist, "cv_board_read request — post-123") || !strings.Contains(hist, "cv_board_read request — hello") || !strings.Contains(hist, "cv_board_post request — note") || !strings.Contains(hist, "p1, p2") {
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
	posts := 0
	sink := &memSink{onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		last = r
		if r.Op == "post" {
			posts++
			return []p.Post{{BoardRequest: p.BoardRequest{ID: "new-9", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
		}
		if r.Filter.Before == "cur-2" {
			return store[2:3], nil
		}
		return store[0:2], nil
	}}
	tm, sess := boardSession(t, sink, "dev")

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

	// Reading by ID returns the single matching post with full public fields and no cursor.
	sink.onBoard = func(r p.BoardRequest) ([]p.Post, error) {
		last = r
		if r.Filter != nil && r.Filter.ID == "p1" {
			return store[0:1], nil
		}
		return nil, fmt.Errorf("unknown board post")
	}
	// Invalid sort, quoted+before, and id+sort/pinned are rejected before reaching the sink.
	for i, args := range []string{
		`{"sort":"hot"}`,
		`{"sort":"quoted","before":"p1"}`,
		`{"id":"p1","sort":"newest"}`,
		`{"id":"p1","pinned":true}`,
	} {
		if res := boardCall(t, sess, 30+i, "cv_board_read", args); !res.IsError {
			t.Fatal("expected rejection for", args, res)
		}
	}
	byID := boardCall(t, sess, 20, "cv_board_read", `{"id":"p1"}`)
	if byID.IsError || last.Filter == nil || last.Filter.ID != "p1" {
		t.Fatal("read by id failed", byID, last)
	}
	byIDText := byID.Content[0]["text"]
	if !strings.Contains(byIDText, `"id":"p1"`) || !strings.Contains(byIDText, `"quotes":["p0"]`) || !strings.Contains(byIDText, `"quote_previews"`) || strings.Contains(byIDText, "next_before") {
		t.Fatal("read by id output mismatch", byIDText)
	}
	if !sink.hasEvent("board", "read id=p1") {
		t.Fatal("expected board read id log event")
	}
	miss := boardCall(t, sess, 21, "cv_board_read", `{"id":"missing"}`)
	if !miss.IsError || !strings.Contains(miss.Content[0]["text"], "unknown board post") {
		t.Fatal("missing id should surface error", miss)
	}
	if notes := tm.drain("dev"); len(notes) != 1 || !strings.Contains(notes[0].Text, "Continue without the board") {
		t.Fatal("expected non-blocking note on missing id", notes)
	}
	// Valid sort="quoted" and pinned=true map through, log, and render pin/quote metadata.
	pinnedStore := []p.Post{
		{BoardRequest: p.BoardRequest{ID: "p-pin", Agent: "dev", Role: "worker", Op: "post", Text: "pinned pitfall"},
			Time: "2026-01-01T00:00:00Z", Project: "alpha", Issue: "I-1", AuthorDisplay: "Dev One",
			QuoteCount: 4, Pinned: true, PinnedAt: "2026-01-03T00:00:00Z"},
		{BoardRequest: p.BoardRequest{ID: "h-pin", Role: "human", Op: "post", Text: "human topic"},
			Time: "2026-01-02T00:00:00Z", Project: "alpha", Pinned: true, PinnedAt: "2026-01-03T00:00:00Z",
			PinExpiresAt: "2026-01-04T00:00:00Z"},
	}
	sink.onBoard = func(r p.BoardRequest) ([]p.Post, error) {
		last = r
		return pinnedStore, nil
	}
	disc := boardCall(t, sess, 40, "cv_board_read", `{"sort":"quoted","pinned":true,"limit":5}`)
	if disc.IsError || last.Filter == nil || last.Filter.Sort != p.BoardSortQuoted || !last.Filter.Pinned || last.Filter.Limit != 5 {
		t.Fatal("sort/pinned mapping failed", disc, last)
	}
	discText := disc.Content[0]["text"]
	if !strings.Contains(discText, `"quote_count":4`) || !strings.Contains(discText, `"pinned":true`) || !strings.Contains(discText, `"pinned_at":"2026-01-03T00:00:00Z"`) ||
		!strings.Contains(discText, `"role":"human"`) || !strings.Contains(discText, `"author_display":"human"`) ||
		!strings.Contains(discText, `"pin_expires_at":"2026-01-04T00:00:00Z"`) {
		t.Fatal("sort/pinned metadata missing from view", discText)
	}
	if !sink.hasEvent("board", "read sort=quoted pinned=true") {
		t.Fatal("expected board read sort/pinned log event")
	}
	sink.onBoard = func(r p.BoardRequest) ([]p.Post, error) {
		last = r
		if r.Op == "post" {
			posts++
			return []p.Post{{BoardRequest: p.BoardRequest{ID: "new-9", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
		}
		return store[0:2], nil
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
	replay := boardCall(t, sess, 3, "cv_board_post", `{"message":"posted","quotes":["p1"]}`)
	if posts != 1 || replay.IsError || replay.Content[0]["text"] != res.Content[0]["text"] {
		t.Fatal("receipt replay wrote twice", posts, replay)
	}
	sink.boardErr = true
	out := boardCall(t, sess, 4, "cv_board_post", `{"message":"hello"}`)
	if !out.IsError || !strings.Contains(out.Content[0]["text"], "board down") {
		t.Fatal(out)
	}
	if notes := tm.drain("dev"); len(notes) != 1 || !strings.Contains(notes[0].Text, "Continue without the board") {
		t.Fatal("expected a non-blocking note", notes)
	}
	// The failure must not block the session: ordinary tools still work.
	if res := boardCall(t, sess, 5, "cv_talk", `{"to":"lead","message":"still here"}`); res.IsError {
		t.Fatal(res)
	}
	if got := tm.drain("lead"); len(got) != 1 || got[0].Text != "still here" {
		t.Fatal(got)
	}

	sink.boardErr = false
	sink.onBoard = nil
	if res := boardCall(t, sess, 8, "cv_board_post", `{"message":"ghost"}`); !res.IsError || !strings.Contains(res.Content[0]["text"], "no id") {
		t.Fatal(res)
	}

	sess.mu.Lock()
	sess.closed = true
	sess.mu.Unlock()
	if res := boardCall(t, sess, 9, "cv_board_read", `{}`); !res.IsError || !strings.Contains(res.Content[0]["text"], "turn ended") {
		t.Fatal(res)
	}
}

func TestBoardAfterHandoff(t *testing.T) {
	for _, tc := range []struct{ id, action, args string }{
		{"rev", "changes", `{"summary":"fix","findings":[{"severity":"blocker","title":"missing test"}]}`},
		{"rev", "approve", `{"summary":"verified"}`},
		{"lead", "wait", `{}`},
		{"dev", "done", `{"summary":"delivered"}`},
	} {
		t.Run(tc.action, func(t *testing.T) {
			var posts []p.BoardRequest
			sink := &memSink{onBoard: func(r p.BoardRequest) ([]p.Post, error) {
				if r.Op == "read" {
					return nil, fmt.Errorf("board offline")
				}
				posts = append(posts, r)
				return []p.Post{{BoardRequest: r}}, nil
			}}
			tm, s := boardSession(t, sink, tc.id)
			tm.job.Base, tm.job.Digest, tm.job.Issue.ID, s.cand = "base", "version", "1", "head"
			if r := boardCall(t, s, 1, "cv_"+tc.action, tc.args); r.IsError {
				t.Fatal(r)
			}
			first := s.next
			tm.inbox[tc.id] = []msg{{From: "lead", Text: "next task"}}
			if r := boardCall(t, s, 2, "cv_board_read", `{}`); !r.IsError || !strings.Contains(r.Content[0]["text"], "board offline") {
				t.Fatalf("read did not reach the board: %+v", r)
			}
			for range 2 {
				if r := boardCall(t, s, 3, "cv_board_post", `{"message":"thought","quotes":["earlier"]}`); r.IsError {
					t.Fatal(r)
				}
			}
			if len(posts) != 1 || posts[0].Agent != tc.id || posts[0].Role != s.me.role || !slices.Equal(posts[0].Quotes, []string{"earlier"}) {
				t.Fatal(posts)
			}
			if r := boardCall(t, s, 4, "cv_"+tc.action, tc.args); !r.IsError {
				t.Fatal("second handoff accepted")
			}
			inboxOK := func() bool {
				want := []msg{{From: "lead", Text: "next task"}, {From: "system", Text: "board read failed: board offline. Continue without the board."}}
				if !slices.EqualFunc(tm.inbox[tc.id], want, func(a, b msg) bool { return a.From == b.From && a.Text == b.Text }) {
					return false
				}
				for _, v := range tm.inbox[tc.id] {
					if v.Group || len(v.Mentions) != 0 {
						return false
					}
				}
				return true
			}()
			if s.next.Action != tc.action || s.next.recorded != first.recorded || s.next.Summary != first.Summary || s.claimNow() != "" || !inboxOK {
				t.Fatal("chat changed the decision or consumed follow-up work")
			}
			if tc.id == "rev" && (first.recorded == nil || len(sink.reviewRounds) != 1) {
				t.Fatal("expected exactly one persisted review")
			}
		})
	}
}

func TestBoardHandoffAndIdleDiscussionFlow(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	job := baseJob(repo)
	job.Base, job.Board, job.Branch = headSHA(t, repo), true, "clickvibe/board-chat"
	stage := func(role, script string) []string {
		return stagedScript(t, bin, filepath.Join(bin, "rounds", role), script)
	}
	lead := stage("lead", `1) call cv_assign '{"assignments":[{"id":"api","task":"change"}]}'
	   call cv_board_post '{"message":"coffee?"}' ;;
2) call cv_review '{}' ;;`)
	worker := stage("worker", `1) echo hello > hello.txt
	   call cv_done '{"summary":"done"}'
	   call cv_board_read '{}'
	   call cv_board_post '{"message":"tea"}' ;;
2) grep -q cv_board_post "$d/in-2.md" || exit 42
	   call cv_talk '{"to":"review","message":"covered"}'
	   call cv_board_post '{"message":"also biscuits"}' ;;`)
	reviewer := stage("reviewer", `1) call cv_talk '{"to":"api","message":"tested?"}'
	   call cv_approve '{"summary":"verified"}'
	   call cv_board_post '{"message":"thanks"}' ;;`)
	sink := &memSink{repo: repo, onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		if r.Op == "read" {
			return nil, nil
		}
		return []p.Post{{BoardRequest: r}}, nil
	}}
	res, err := Run(t.Context(), job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 15}, dir, sink)
	if err != nil || res.Status != "ready" || len(sink.reviewRounds) != 1 || !sink.hasEvent("message", "covered") {
		t.Fatalf("delivery: %+v %v\n%s", res, err, eventTail(t, sink, 20))
	}
	var got []string
	for _, e := range eventsOfKind(t, sink, "board") {
		got = append(got, e.Agent+" "+strings.TrimSpace(e.Text))
	}
	if !slices.Equal(got, []string{"lead post coffee?", "api read", "api post tea", "api post also biscuits", "review post thanks"}) {
		t.Fatal(got)
	}
}

// Nobody contacts api after delivery. The Lead waits for the independent
// visit, then gives api real work while its board-only CLI is still live.
func TestIdleBoardVisitYieldsToWork(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	job := baseJob(repo)
	job.Base, job.Board, job.Branch = headSHA(t, repo), true, "clickvibe/idle-chat"
	job.Issue.Body = "private-task-marker"
	data := filepath.Join(bin, "rounds")
	lead := stagedScript(t, bin, filepath.Join(data, "lead"), `1) call cv_assign '{"assignments":[{"id":"api","task":"first"}]}' ;;
2) while ! test -f "$d/../worker/posted"; do sleep 0.05; done
   call cv_assign '{"assignments":[{"id":"api","task":"real follow-up"}]}' ;;
3) call cv_review '{}' ;;`)
	worker := stagedScript(t, bin, filepath.Join(data, "worker"), `1) call cv_done '{"summary":"first done"}' ;;
2) grep -q cv_board_post "$d/in-2.md" || exit 31
   grep -q 'first done' "$d/in-2.md" || exit 36
   grep -q 'do not fabricate' "$d/in-2.md" || exit 37
   if grep -q private-task-marker "$d/in-2.md"; then exit 32; fi
   test -e .git || exit 38
   if echo forbidden > bad.txt 2>/dev/null; then exit 39; fi
   tools=$(curl -fsS --noproxy '*' -H 'Content-Type: application/json' --data '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' "$CLICKVIBE_MCP") || exit 33
   if ! echo "$tools" | grep -q '"name":"cv_talk"'; then exit 40; fi
   if echo "$tools" | grep -Eq '"name":"cv_(done|exec|inbox|sync|assign|review|approve|changes|wait)"'; then exit 34; fi
   call cv_board_read '{}'
   call cv_board_post '{"message":"anyone up for tea?"}'
   touch "$d/posted"
   sleep 25 ;;
3) grep -q 'real follow-up' "$d/in-3.md" || exit 35
   if test -e bad.txt; then exit 41; fi
   echo hello > hello.txt
   call cv_done '{"summary":"second done"}' ;;`)
	reviewer := stagedScript(t, bin, filepath.Join(data, "reviewer"), `1) call cv_approve '{"summary":"verified"}' ;;`)
	sink := &memSink{repo: repo, onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		if r.Op == "read" {
			return nil, nil
		}
		return []p.Post{{BoardRequest: r}}, nil
	}}
	// Deadline headroom for loaded CI hosts (real sandboxed subprocess
	// fixtures); the team's own 20s TimeoutSeconds still bounds any hang.
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 20}, dir, sink, func(tm *team) { tm.boardIdleDelay = 100 * time.Millisecond })
	if err != nil || res.Status != "ready" || len(eventsOfKind(t, sink, "done")) != 2 || !sink.hasEvent("board", "post anyone up for tea?") || !sink.hasEvent("done", "second done") {
		t.Fatalf("delivery: %+v %v\n%s", res, err, eventTail(t, sink, 16))
	}
}

func TestIdleBoardVisitEligibilityAndFailure(t *testing.T) {
	sink := &memSink{}
	tm, _ := boardSession(t, sink, "rev")
	tm.dir = t.TempDir()
	tm.wctx = t.Context()
	tm.sem = make(chan struct{}, 1)
	tm.busy = map[string]bool{}
	m := tm.members["dev"]
	m.argv = []string{"/usr/bin/false"}
	now := time.Now()
	m.idleSince = now
	checkQuiet := func(before time.Time) {
		t.Helper()
		tm.visitIdleBoard(before)
		if got := eventsOfKind(t, sink, "model_in"); len(got) != 0 {
			t.Fatalf("unexpected model launch: %+v", got)
		}
	}
	checkQuiet(now.Add(-time.Second))
	tm.job.Board = false
	checkQuiet(now)
	tm.job.Board = true
	tm.busy[m.id] = true
	checkQuiet(now)
	delete(tm.busy, m.id)
	m.stopped = true
	checkQuiet(now)
	m.stopped = false
	tm.inbox[m.id] = []msg{{From: "lead", Text: "pending"}}
	checkQuiet(now)
	delete(tm.inbox, m.id)
	tm.budget.pause(now)
	checkQuiet(now)
	tm.budget.resume(now)
	tm.active = 1
	checkQuiet(now)
	tm.active = 0
	m.prof = &specialist{def: p.Specialist{Tools: []string{"cv_board_read"}}}
	checkQuiet(now)
	m.prof = nil
	m.idleSince = now
	tm.visitIdleBoard(now)
	tm.visitIdleBoard(now.Add(time.Hour))
	if len(eventsOfKind(t, sink, "model_in")) != 1 || !sink.hasEvent("note", "idle board visit") ||
		tm.extWait != nil || tm.firstLogErr() != nil || tm.active != 0 || len(tm.inbox[m.id]) != 0 || len(tm.res) != 0 || len(m.hist) != 0 {
		t.Fatalf("failed visit looped or affected delivery: %v hist=%v", sink.kinds(), m.hist)
	}
}

func TestIdleBoardContinuityMemoryAndCompactSummary(t *testing.T) {
	repo, bin, dir := parallelFixture(t)
	job := baseJob(repo)
	job.Base, job.Board, job.Branch = headSHA(t, repo), true, "clickvibe/idle-continuity"
	job.Issue.Body = "secret-issue-body"
	data := filepath.Join(bin, "rounds")
	doneFile := filepath.Join(data, "board_visit_finished")
	lead := stagedScript(t, bin, filepath.Join(data, "lead"), `1) call cv_assign '{"assignments":[{"id":"api","task":"create greeting"}]}' ;;
2) while ! test -f "$d/../board_visit_finished"; do sleep 0.05; done
   call cv_assign '{"assignments":[{"id":"api","task":"check continuity"}]}' ;;
3) call cv_review '{}' ;;`)
	worker := stagedScript(t, bin, filepath.Join(data, "worker"), `1) echo hello > hello.txt
   call cv_done '{"summary":"created hello.txt cleanly"}' ;;
2) grep -q 'created hello.txt cleanly' "$d/in-2.md" || exit 31
   grep -q 'Workspace (read-only)' "$d/in-2.md" || exit 32
   if grep -q 'secret-issue-body' "$d/in-2.md"; then exit 33; fi
   grep -q 'hello' hello.txt || exit 34
   if echo mutate > hello.txt 2>/dev/null; then exit 35; fi
   call cv_board_read '{}'
   call cv_board_post '{"message":"verified hello.txt is read-only"}'
   call cv_talk '{"to":"lead","message":"spotted nothing broken while browsing"}'
   echo "Remembered a useful tip from post p-19; $(printf 'x%.0s' $(seq 1 400))" ;;
3) grep -q 'idle board visit: posted p-idle-1; read 1x; messaged lead' "$d/in-3.md" || exit 36
   if grep -q 'BULK_BOARD_NOISE_' "$d/in-3.md"; then exit 37; fi
   grep -q 'Remembered a useful tip' "$d/in-3.md" || exit 38
   call cv_done '{"summary":"continuity verified"}' ;;`)
	reviewer := stagedScript(t, bin, filepath.Join(data, "reviewer"), `1) call cv_approve '{"summary":"verified"}' ;;`)
	sink := &memSink{repo: repo, onBoard: func(r p.BoardRequest) ([]p.Post, error) {
		if r.Op == "read" {
			posts := make([]p.Post, 0, 20)
			for i := 1; i <= 20; i++ {
				posts = append(posts, p.Post{
					BoardRequest: p.BoardRequest{
						ID:    fmt.Sprintf("p-%d", i),
						Agent: "other",
						Role:  "worker",
						Op:    "post",
						Text:  fmt.Sprintf("BULK_BOARD_NOISE_%d %s", i, strings.Repeat("y", 120)),
					},
					Time: "2026-01-01T00:00:00Z", Project: "beta",
				})
			}
			return posts, nil
		}
		return []p.Post{{BoardRequest: p.BoardRequest{ID: "p-idle-1", Agent: r.Agent, Role: r.Role, Op: "post", Text: r.Text}}}, nil
	}}
	// Deadline headroom for loaded CI hosts (real sandboxed subprocess
	// fixtures); the team's own 20s TimeoutSeconds still bounds any hang.
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var visitSummary string
	res, err := Run(ctx, job, p.Models{Lead: lead, Worker: worker, Reviewer: reviewer, MaxWorkers: 1, TimeoutSeconds: 20}, dir, sink, func(tm *team) {
		tm.boardIdleDelay = 100 * time.Millisecond
		go func() {
			tk := time.NewTicker(20 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tk.C:
					if !sink.hasEvent("board", "post verified hello.txt is read-only") {
						continue
					}
					tm.mu.Lock()
					busy := tm.boardVisitor != ""
					var hist []string
					if m := tm.members["api"]; m != nil {
						hist = slices.Clone(m.hist)
					}
					tm.mu.Unlock()
					if busy {
						continue
					}
					for _, h := range hist {
						if strings.HasPrefix(h, "idle board visit: ") {
							visitSummary = h
							_ = os.WriteFile(doneFile, []byte("ok"), 0o600)
							return
						}
					}
				}
			}
		}()
	})
	if err != nil || res.Status != "ready" || !sink.hasEvent("board", "post verified hello.txt is read-only") || !sink.hasEvent("message", "spotted nothing broken while browsing") || !sink.hasEvent("done", "continuity verified") {
		t.Fatalf("delivery: %+v %v\n%s", res, err, eventTail(t, sink, 20))
	}
	if visitSummary == "" || len(visitSummary) > idleBoardSummaryCap || !utf8.ValidString(visitSummary) || strings.Contains(visitSummary, "BULK_BOARD_NOISE_") {
		t.Fatalf("unexpected compact summary: len=%d %q", len(visitSummary), visitSummary)
	}
}

func TestIdleBoardVisitFailurePaths(t *testing.T) {
	t.Run("missing_and_overlapping_worktree_fallback", func(t *testing.T) {
		base := t.TempDir()
		scratch := filepath.Join(base, "board", "dev")
		if got, ok := resolveIdleBoardWT("", scratch); ok || got != scratch {
			t.Fatalf("empty origWT: got (%q, %v)", got, ok)
		}
		if got, ok := resolveIdleBoardWT(filepath.Join(base, "missing"), scratch); ok || got != scratch {
			t.Fatalf("missing origWT: got (%q, %v)", got, ok)
		}
		if err := os.MkdirAll(scratch, 0o700); err != nil {
			t.Fatal(err)
		}
		if got, ok := resolveIdleBoardWT(base, scratch); ok || got != scratch {
			t.Fatalf("parent origWT overlapping scratch: got (%q, %v)", got, ok)
		}
		origWT := filepath.Join(base, "wt", "dev-1")
		if err := os.MkdirAll(origWT, 0o700); err != nil {
			t.Fatal(err)
		}
		if got, ok := resolveIdleBoardWT(origWT, scratch); !ok || got != origWT {
			t.Fatalf("valid disjoint origWT: got (%q, %v)", got, ok)
		}
	})

	t.Run("cancel_timeout_and_stale_generation_preserve_history", func(t *testing.T) {
		sink := &memSink{}
		tm, _ := boardSession(t, sink, "dev")
		tm.dir = t.TempDir()
		tm.wctx = t.Context()
		tm.sem = make(chan struct{}, 1)
		tm.busy = map[string]bool{}
		m := tm.members["dev"]
		m.hist = []string{"existing work line"}
		m.histGen = 1
		m.wt = filepath.Join(tm.dir, "missing-wt")

		// Preempted visit leaves history untouched and logs clear note.
		ctxCancel, cancel := context.WithCancel(t.Context())
		cancel()
		tm.runBoardVisit(ctxCancel, m, &member{id: m.id, role: m.role}, m.wt, m.hist, m.histGen, "", []string{"/bin/sleep", "5"}, map[string]bool{"cv_board_post": true})
		if !slices.Equal(m.hist, []string{"existing work line"}) {
			t.Fatalf("preempted visit mutated history: %v", m.hist)
		}

		// Timed-out visit leaves history untouched and logs timeout diagnostic.
		ctxTO, cancelTO := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancelTO()
		tm.runBoardVisit(ctxTO, m, &member{id: m.id, role: m.role}, m.wt, m.hist, m.histGen, "", []string{"/bin/sleep", "5"}, map[string]bool{"cv_board_post": true})
		if !slices.Equal(m.hist, []string{"existing work line"}) || !sink.hasEvent("note", "idle board visit timed out") {
			t.Fatalf("timeout path failed: hist=%v events=%s", m.hist, eventTail(t, sink, 10))
		}

		// Rotation during visit discards the stale summary via histGen.
		m.histGen = 2
		tm.runBoardVisit(t.Context(), m, &member{id: m.id, role: m.role}, m.wt, []string{"old"}, 1, "", []string{"/bin/echo", "stale insight"}, map[string]bool{"cv_board_post": true})
		if !slices.Equal(m.hist, []string{"existing work line"}) {
			t.Fatalf("stale generation summary leaked into rotated history: %v", m.hist)
		}

		// Matching generation records a single compact bounded UTF-8 summary.
		longNote := strings.Repeat("启", 400)
		tm.runBoardVisit(t.Context(), m, &member{id: m.id, role: m.role}, m.wt, []string{"old"}, 2, "", []string{"/bin/echo", longNote}, map[string]bool{"cv_board_post": true})
		if len(m.hist) != 2 {
			t.Fatalf("expected 1 compact summary appended, got %v", m.hist)
		}
		got := m.hist[1]
		if !strings.HasPrefix(got, "idle board visit: browsed without posting; note: ") || len(got) > idleBoardSummaryCap || !utf8.ValidString(got) {
			t.Fatalf("summary bound/utf8 violated: len=%d valid=%v got=%q", len(got), utf8.ValidString(got), got)
		}
	})

	t.Run("sandbox_readonly_dir_blocks_writes_and_rejects_overlap", func(t *testing.T) {
		origWT := t.TempDir()
		scratch := t.TempDir()
		if err := os.WriteFile(filepath.Join(origWT, "hello.txt"), []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Reject a writable path inside readOnlyDir.
		nested := filepath.Join(origWT, "sub")
		if err := os.MkdirAll(nested, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := sandboxPathsReadOnly([]string{"/bin/echo"}, origWT, []string{nested}, true); err == nil {
			t.Fatal("expected sandboxPathsReadOnly to reject writable dir inside read-only dir")
		}
		if _, err := sandboxPathsReadOnly([]string{"/bin/echo"}, origWT, []string{origWT}, true); err == nil {
			t.Fatal("expected sandboxPathsReadOnly to reject writable dir equal to read-only dir")
		}
		// Running inside read-only sandbox allows reading origWT and writing scratch, denies writing origWT.
		cmd, _, err := sandboxCommandReadOnly(t.Context(), []string{"/bin/sh", "-c", "cat hello.txt && echo ok > \"$SCRATCH/ok.txt\" && (echo bad > bad.txt 2>/dev/null && exit 9 || exit 0)"}, origWT, []string{scratch}, []string{"SCRATCH=" + scratch}, false, true, false)
		if err != nil {
			t.Fatalf("sandboxCommandReadOnly: %v", err)
		}
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "ok") {
			t.Fatalf("read-only sandbox probe failed: %v %s", err, out)
		}
		if _, err := os.Stat(filepath.Join(origWT, "bad.txt")); !os.IsNotExist(err) {
			t.Fatalf("write leaked into read-only dir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(scratch, "ok.txt")); err != nil {
			t.Fatalf("scratch dir should remain writable: %v", err)
		}
	})
}

func TestReadOnlyBoardArgv(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{
			name: "claude_default_adds_readonly_tools",
			in:   []string{"claude", "-p", "--model", "opus"},
			want: []string{"claude", "-p", "--model", "opus", "--tools", "Read,Grep,Glob"},
		},
		{
			name: "claude_narrows_tools_and_allowedTools",
			in:   []string{"claude", "-p", "--tools", "Read,Grep,Bash,Edit,Write", "--allowedTools", "Read,Grep,Bash,Skill"},
			want: []string{"claude", "-p", "--tools", "Read,Grep", "--allowedTools", "Read,Grep"},
		},
		{
			name: "claude_allowedTools_only_space_separated",
			in:   []string{"claude", "-p", "--allowedTools", "Read", "Bash", "Write", "mcp__x__y", "--model", "opus"},
			want: []string{"claude", "-p", "--allowedTools", "Read", "mcp__x__y", "--model", "opus", "--tools", "Read"},
		},
		{
			name: "claude_write_only_becomes_empty",
			in:   []string{"claude", "-p", "--tools", "Bash,Edit,Write"},
			want: []string{"claude", "-p", "--tools", ""},
		},
		{
			name: "codex_runner_to_readonly",
			in:   []string{"codex", "exec", "--sandbox", "runner", "-"},
			want: []string{"codex", "exec", "--sandbox", "read-only", "-"},
		},
		{
			name: "codex_workspace_write_and_bypass_dropped",
			in:   []string{"codex", "exec", "--full-auto", "--dangerously-bypass-approvals-and-sandbox", "--sandbox=workspace-write", "-"},
			want: []string{"codex", "exec", "--sandbox=read-only", "-"},
		},
		{
			name: "codex_missing_sandbox_inserts_after_exec",
			in:   []string{"codex", "exec", "--skip-git-repo-check", "-"},
			want: []string{"codex", "exec", "--sandbox", "read-only", "--skip-git-repo-check", "-"},
		},
		{
			name: "pi_default_adds_readonly_tools",
			in:   []string{"pi", "-p"},
			want: []string{"pi", "-p", "--tools", "read,grep,find,ls"},
		},
		{
			name: "pi_narrows_tools",
			in:   []string{"pi", "--tools", "read,bash,edit,write", "-p"},
			want: []string{"pi", "--tools", "read", "-p"},
		},
		{
			name: "pi_short_flag_and_equals",
			in:   []string{"pi", "-t", "read,grep,bash", "--tools=bash,write"},
			want: []string{"pi", "-t", "read,grep", "--tools="},
		},
		{
			name: "wrapper_unchanged",
			in:   []string{"/opt/bin/wrapper", "--flag"},
			want: []string{"/opt/bin/wrapper", "--flag"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orig := slices.Clone(tc.in)
			got := readOnlyBoardArgv(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if !slices.Equal(tc.in, orig) {
				t.Fatalf("input mutated: %q", tc.in)
			}
		})
	}
}
