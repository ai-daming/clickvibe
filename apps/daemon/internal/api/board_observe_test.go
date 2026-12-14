package api

// Board observation Control API tests (issue #484). They seed a temporary
// SQLite store through the real write paths, serve the read-only
// /api/v1/board/observe views through the full control handler, and verify
// the acceptance scenario end to end: actual returned items and envelopes,
// bearer and console-cookie authentication, rejection of Agent board
// credentials, invisible repos and posts, input bounding and invalid
// cursors, the SQLite failure phase, HEAD via GET rules, and that
// observing leaves all four board tables untouched.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/board"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// itoa renders a positive test identifier for URLs.
func itoa(id int64) string {
	return strconv.FormatInt(id, 10)
}

const (
	observeAPIX = "acme/x"
	observeAPIY = "acme/y"
	observeAPIZ = "acme/z"
)

type observeAPIRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Repo   string `json:"repo"`
	Issue  *int   `json:"issue"`
	TaskID string `json:"task_id"`
	Label  string `json:"label"`
}

type observeAPIAgent struct {
	observeAPIRef
	Posts  int64 `json:"posts"`
	Reads  int64 `json:"reads"`
	Quotes int64 `json:"quotes"`
}

type observeAPIPostRef struct {
	ID          int64         `json:"id"`
	Author      observeAPIRef `json:"author"`
	PublishedAt string        `json:"published_at"`
}

type observeAPIEvent struct {
	EventKey      string              `json:"event_key"`
	Kind          string              `json:"kind"`
	At            string              `json:"at"`
	Actor         observeAPIRef       `json:"actor"`
	Post          *observeAPIPostRef  `json:"post"`
	ReadID        int64               `json:"read_id"`
	ReturnedPosts []observeAPIPostRef `json:"returned_posts"`
	Target        *observeAPIPostRef  `json:"target"`
}

type observeAPIPostRow struct {
	ID            int64         `json:"id"`
	Author        observeAPIRef `json:"author"`
	PublishedAt   string        `json:"published_at"`
	Body          string        `json:"body"`
	BodyTruncated bool          `json:"body_truncated"`
	Readers       int64         `json:"readers"`
}

type observeAPIEdge struct {
	From          observeAPIRef `json:"from"`
	To            observeAPIRef `json:"to"`
	Reads         int64         `json:"reads"`
	DistinctPosts int64         `json:"distinct_posts"`
	ReturnedPosts int64         `json:"returned_posts"`
	Quotes        int64         `json:"quotes"`
}

type observeAPIPage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor"`
	Total      int64  `json:"total"`
}

type observeAPIFixture struct {
	handler   http.Handler
	db        *store.Store
	allowlist []string
	b1, b2    int64 // beta posts in acme/y
	c1        int64 // gamma post in acme/y (legacy worker)
	zero1     int64 // post with issue 0 (wire null projection)
	z1        int64 // post in the invisible acme/z
	qp        int64 // alpha's quote post
	read1     int64 // alpha reads b1,b2,c1
	read2     int64 // alpha reads b1 again
	readE     int64 // alpha's empty read
	readZ     int64 // invisible read originating from acme/z
	agentA    string
	agentB    string
	agentC    string
	agentQ    string
}

func observeAPIPost(t *testing.T, db *store.Store, at time.Time, repo string, issue int, taskID, role, actorID, label, body string, quotes ...int64) int64 {
	t.Helper()
	post, err := db.InsertBoardPostWithQuotes(t.Context(), store.BoardPost{
		Body: body, Repo: repo, Issue: issue, TaskID: taskID, AuthorRole: role, AuthorID: actorID, AuthorLabel: label,
	}, quotes, func(string) bool { return true })
	if err != nil {
		t.Fatalf("seed post in %s: %v", repo, err)
	}
	if !at.IsZero() {
		err := db.Change(t.Context(), func(tx *store.Tx) error {
			_, err := tx.Exec(`UPDATE board_posts SET published_at=? WHERE id=?`, at.UnixNano(), post.ID)
			return err
		})
		if err != nil {
			t.Fatalf("set post time: %v", err)
		}
	}
	return post.ID
}

func observeAPIRead(t *testing.T, db *store.Store, at time.Time, role, readerID, label, taskID, origin string, issue int, postIDs ...int64) int64 {
	t.Helper()
	read := store.BoardRead{
		ReadAt: at, ReaderRole: role, ReaderID: readerID, ReaderLabel: label, TaskID: taskID,
		Repo: origin, Issue: issue, TargetRepo: observeAPIY, TargetIssue: 1, PostIDs: postIDs,
	}
	if err := db.InsertBoardRead(t.Context(), read); err != nil {
		t.Fatalf("seed read: %v", err)
	}
	var id int64
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		return tx.QueryRow(`SELECT id FROM board_reads WHERE reader_id=? AND read_at=?`, readerID, at.UnixNano()).Scan(&id)
	})
	if err != nil {
		t.Fatalf("look up seeded read: %v", err)
	}
	return id
}

func observeAPITableCounts(t *testing.T, db *store.Store) [4]int64 {
	t.Helper()
	var counts [4]int64
	tables := []string{"board_posts", "board_reads", "board_read_posts", "board_quotes"}
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		for i, table := range tables {
			if err := tx.QueryRow(`SELECT count(*) FROM ` + table).Scan(&counts[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("count board tables: %v", err)
	}
	return counts
}

// observeAPIHarness seeds the acceptance scenario — B posts two and C posts
// one in acme/y; A (reading from acme/x) receives all three in one batch,
// B's first post again, then an empty page; A then quotes B's first post —
// plus one zero-issue post and an invisible repo's post and read.
func observeAPIHarness(t *testing.T) *observeAPIFixture {
	t.Helper()
	db := openStore(t, 25)
	allowlist := []string{observeAPIX, observeAPIY}
	handler := New(Options{
		Store: db, Token: "test-token",
		BoardObserveRepos: func() []string { return allowlist },
	})
	base := time.Unix(1719000000, 0).UTC()
	step := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

	fixture := &observeAPIFixture{
		handler: handler, db: db, allowlist: allowlist,
		agentA: "worker:t-a:a-actor", agentB: "worker:t-b:b-actor",
		agentC: "worker:t-c:c-actor", agentQ: "worker:t-q:q-actor",
	}
	fixture.b1 = observeAPIPost(t, db, step(0), observeAPIY, 1, "t-b", "worker", "b-actor", "beta-label", "beta one")
	fixture.b2 = observeAPIPost(t, db, step(1), observeAPIY, 1, "t-b", "worker", "b-actor", "beta-label", "beta two")
	fixture.c1 = observeAPIPost(t, db, step(2), observeAPIY, 2, "t-c", "worker", "c-actor", "gamma-label", "gamma one")
	fixture.z1 = observeAPIPost(t, db, step(3), observeAPIZ, 9, "t-z", "worker", "z-actor", "zeta-label", "secret zeta body")
	longBody := strings.Repeat("零", 300)
	fixture.zero1 = observeAPIPost(t, db, step(4), observeAPIY, 0, "t-q", "worker", "q-actor", "quiet-label", longBody)
	fixture.read1 = observeAPIRead(t, db, step(10), "worker", "a-actor", "alpha-label", "t-a", observeAPIX, 1, fixture.b1, fixture.b2, fixture.c1)
	fixture.read2 = observeAPIRead(t, db, step(11), "worker", "a-actor", "alpha-label", "t-a", observeAPIX, 1, fixture.b1)
	fixture.readE = observeAPIRead(t, db, step(12), "worker", "a-actor", "alpha-label", "t-a", observeAPIX, 1)
	fixture.readZ = observeAPIRead(t, db, step(13), "worker", "z-actor", "zeta-label", "t-z", observeAPIZ, 9, fixture.b1)
	fixture.qp = observeAPIPost(t, db, step(20), observeAPIX, 1, "t-a", "worker", "a-actor", "alpha-label", "alpha quotes beta", fixture.b1)
	return fixture
}

// observeAPIFetch performs an authorized GET and decodes the JSON body.
func observeAPIFetch(t *testing.T, fixture *observeAPIFixture, path string, destination any) *httptest.ResponseRecorder {
	t.Helper()
	rec := request(fixture.handler, http.MethodGet, path, "", map[string]string{"Authorization": authHeader})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, rec.Code, rec.Body)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET %s missing no-store", path)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), destination); err != nil {
		t.Fatalf("GET %s body: %v (%s)", path, err, rec.Body)
	}
	return rec
}

func observeAPIError(t *testing.T, handler http.Handler, method, path, token string, status int, code, message string) {
	t.Helper()
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = token
	}
	rec := request(handler, method, path, "", headers)
	requireAPIError(t, rec, status, code, message)
}

func TestBoardObserveAPIReturnsPersistedHistory(t *testing.T) {
	f := observeAPIHarness(t)

	// Projects: plain string array, only repos with activity, allowlist spelling.
	var projects []string
	observeAPIFetch(t, f, "/api/v1/board/observe/projects", &projects)
	if len(projects) != 2 || projects[0] != observeAPIX || projects[1] != observeAPIY {
		t.Fatalf("projects = %v, want [acme/x acme/y]", projects)
	}

	// Agents: the acceptance counts, the namespaced IDs, and the issue
	// projection (positive on task-bound rows, null on the zero-issue one).
	var agents observeAPIPage[observeAPIAgent]
	observeAPIFetch(t, f, "/api/v1/board/observe/agents?limit=100", &agents)
	if agents.Total != 4 || len(agents.Items) != 4 {
		t.Fatalf("agents total %d items %d, want 4", agents.Total, len(agents.Items))
	}
	byID := map[string]observeAPIAgent{}
	for _, agent := range agents.Items {
		byID[agent.ID] = agent
		if agent.Issue == nil || *agent.Issue <= 0 {
			if agent.ID != f.agentQ {
				t.Fatalf("agent %s carries non-positive issue %v", agent.ID, agent.Issue)
			}
		}
	}
	alpha := byID[f.agentA]
	if alpha.Posts != 1 || alpha.Reads != 3 || alpha.Quotes != 1 || alpha.Repo != observeAPIX ||
		alpha.Label != "alpha-label" || alpha.Issue == nil || *alpha.Issue != 1 {
		t.Fatalf("alpha = %+v", alpha)
	}
	if beta := byID[f.agentB]; beta.Posts != 2 || beta.Reads != 0 || beta.Quotes != 0 || beta.Issue == nil || *beta.Issue != 1 {
		t.Fatalf("beta = %+v", beta)
	}
	if quiet := byID[f.agentQ]; quiet.Issue != nil {
		t.Fatalf("zero-issue agent serialized %v, want null", quiet.Issue)
	}
	if _, ok := byID["worker:t-z:z-actor"]; ok {
		t.Fatal("invisible acme/z agent leaked into the directory")
	}

	// Agent detail scoped to another visible repo: the selected repo counts
	// activity whose origin or link endpoint matches it, so alpha's x-origin
	// posts drop out while the two y-returning reads and the y-sourced quote
	// stay.
	var alphaDetail observeAPIAgent
	observeAPIFetch(t, f, "/api/v1/board/observe/agents/"+f.agentA+"?repo="+observeAPIY, &alphaDetail)
	if alphaDetail.Posts != 0 || alphaDetail.Reads != 2 || alphaDetail.Quotes != 1 {
		t.Fatalf("agent detail = %+v, want posts 0 reads 2 quotes 1 in acme/y", alphaDetail)
	}

	// Edges: combined read+quote counters by directed pair, either endpoint
	// matching the selected repo, invisible agents absent.
	var edges observeAPIPage[observeAPIEdge]
	observeAPIFetch(t, f, "/api/v1/board/observe/edges", &edges)
	if edges.Total != 2 || len(edges.Items) != 2 {
		t.Fatalf("edges total %d items %d, want 2", edges.Total, len(edges.Items))
	}
	alphaBeta := edges.Items[0]
	if alphaBeta.From.ID != f.agentA || alphaBeta.To.ID != f.agentB ||
		alphaBeta.Reads != 2 || alphaBeta.DistinctPosts != 2 || alphaBeta.ReturnedPosts != 3 || alphaBeta.Quotes != 1 {
		t.Fatalf("alpha->beta edge = %+v", alphaBeta)
	}
	var quoteOnly observeAPIPage[observeAPIEdge]
	observeAPIFetch(t, f, "/api/v1/board/observe/edges?kind=quote", &quoteOnly)
	if quoteOnly.Total != 1 || quoteOnly.Items[0].Quotes != 1 || quoteOnly.Items[0].Reads != 0 {
		t.Fatalf("quote edges = %+v", quoteOnly.Items)
	}

	// Events: global stable order asc, totals include empty reads, invisible
	// content excluded. Five visible posts (b1 b2 c1 zero1 and the quote
	// post), three reads and one quote event make nine.
	var events observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/events?sort=asc&limit=100", &events)
	if events.Total != 9 || len(events.Items) != 9 {
		t.Fatalf("events total %d items %d, want 9", events.Total, len(events.Items))
	}
	if events.Items[0].Kind != "post" || events.Items[0].Post == nil || events.Items[0].Post.ID != f.b1 {
		t.Fatalf("first event = %+v, want post b1", events.Items[0])
	}
	reads := 0
	for _, event := range events.Items {
		if event.Kind == "read" {
			reads++
			if event.ReadID == 0 || event.Actor.ID != f.agentA {
				t.Fatalf("read event = %+v", event)
			}
			if event.ReadID == f.readE && len(event.ReturnedPosts) != 0 {
				t.Fatalf("empty read returned %v", event.ReturnedPosts)
			}
		}
	}
	if reads != 3 {
		t.Fatalf("event reads = %d, want 3 (empty read included)", reads)
	}

	// Personal view: own + incoming relative to the agent, direction filter.
	var own observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/events?agent="+f.agentA+"&direction=own", &own)
	// Three reads, the quote post and its quote event are all A's own actions.
	if own.Total != 5 || len(own.Items) != 5 {
		t.Fatalf("own events total %d, want 5", own.Total)
	}

	// Pair scope: keep only counterpart links in original position order.
	var pair observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/events?agent="+f.agentA+"&peer="+f.agentB+"&direction=own&sort=asc", &pair)
	// Asc pair-own order: read1, read2, then the quote post and its quote
	// event at the same instant (post rank precedes quote). The empty read
	// has no counterpart link and stays out.
	if pair.Total != 4 || len(pair.Items) != 4 {
		t.Fatalf("pair total %d, want 4 (read1, read2, quote post, quote)", pair.Total)
	}
	if len(pair.Items[0].ReturnedPosts) != 2 || pair.Items[0].ReturnedPosts[0].ID != f.b1 || pair.Items[0].ReturnedPosts[1].ID != f.b2 {
		t.Fatalf("pair read links = %+v, want [b1 b2] in original order", pair.Items[0].ReturnedPosts)
	}
	if len(pair.Items[1].ReturnedPosts) != 1 || pair.Items[1].ReturnedPosts[0].ID != f.b1 {
		t.Fatalf("repeat read links = %+v, want [b1]", pair.Items[1].ReturnedPosts)
	}
	if len(pair.Items[2].ReturnedPosts) != 0 || pair.Items[2].Post == nil || pair.Items[2].Post.ID != f.qp {
		t.Fatalf("pair quote post = %+v", pair.Items[2])
	}
	if pair.Items[3].Kind != "quote" || pair.Items[3].Target == nil || pair.Items[3].Target.ID != f.b1 {
		t.Fatalf("pair quote event = %+v", pair.Items[3])
	}

	// Read detail: all visible returned posts in actual position order, no
	// selected-project restriction; invisible reads are the same 404.
	var read1 observeAPIEvent
	observeAPIFetch(t, f, "/api/v1/board/observe/reads/"+itoa(f.read1), &read1)
	if read1.ReadID != f.read1 || len(read1.ReturnedPosts) != 3 ||
		read1.ReturnedPosts[0].ID != f.b1 || read1.ReturnedPosts[1].ID != f.b2 || read1.ReturnedPosts[2].ID != f.c1 {
		t.Fatalf("read detail = %+v", read1)
	}
	var empty observeAPIEvent
	observeAPIFetch(t, f, "/api/v1/board/observe/reads/"+itoa(f.readE), &empty)
	if len(empty.ReturnedPosts) != 0 {
		t.Fatalf("empty read detail = %+v", empty)
	}
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/reads/"+itoa(f.readZ), authHeader, http.StatusNotFound, "not_found", "resource not found")
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/reads/99999", authHeader, http.StatusNotFound, "not_found", "resource not found")

	// Posts: previews, reader counts, sorting; invisible post absent.
	var posts observeAPIPage[observeAPIPostRow]
	observeAPIFetch(t, f, "/api/v1/board/observe/posts?limit=100", &posts)
	if posts.Total != 5 || len(posts.Items) != 5 {
		t.Fatalf("posts total %d, want 5", posts.Total)
	}
	if posts.Items[0].ID != f.qp || posts.Items[0].Body != "alpha quotes beta" || posts.Items[0].BodyTruncated {
		t.Fatalf("newest post = %+v", posts.Items[0])
	}
	truncated := false
	for _, post := range posts.Items {
		if post.ID == f.zero1 {
			if !post.BodyTruncated || len([]rune(post.Body)) != 200 || post.Author.Issue != nil {
				t.Fatalf("zero-issue post = %+v (body runes %d)", post, len([]rune(post.Body)))
			}
			truncated = true
		}
		if post.ID == f.z1 {
			t.Fatal("invisible post leaked into the list")
		}
	}
	if !truncated {
		t.Fatal("no truncated preview in the post page")
	}
	// readers sort: the three once-read posts (desc by publish time) precede
	// the never-read ones.
	var byReaders observeAPIPage[observeAPIPostRow]
	observeAPIFetch(t, f, "/api/v1/board/observe/posts?sort=readers&limit=100", &byReaders)
	if byReaders.Items[0].Readers != 1 || byReaders.Items[0].ID != f.c1 ||
		byReaders.Items[1].ID != f.b2 || byReaders.Items[2].ID != f.b1 ||
		byReaders.Items[3].Readers != 0 || byReaders.Items[4].Readers != 0 {
		t.Fatalf("readers sort = %+v", byReaders.Items)
	}

	// Post detail: full body, reader count, null issue projection.
	var b1 observeAPIPostRow
	observeAPIFetch(t, f, "/api/v1/board/observe/posts/"+itoa(f.b1)+"?repo="+observeAPIX, &b1)
	if b1.ID != f.b1 || b1.Body != "beta one" || b1.BodyTruncated || b1.Readers != 1 || b1.Author.ID != f.agentB {
		t.Fatalf("post detail = %+v", b1)
	}

	// Post-anchored events: readers include both reads of b1 in stable
	// order; before counts the author session; quotes link the explicit
	// quote; the invisible read never appears.
	var readers observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/posts/"+itoa(f.b1)+"/events?kind=readers&sort=asc", &readers)
	if readers.Total != 2 || readers.Items[0].ReadID != f.read1 || readers.Items[1].ReadID != f.read2 {
		t.Fatalf("readers = %+v", readers.Items)
	}
	var before observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/posts/"+itoa(f.b1)+"/events?kind=before", &before)
	if before.Total != 0 || len(before.Items) != 0 {
		t.Fatalf("before = %+v, want empty", before.Items)
	}
	var quotes observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/posts/"+itoa(f.b1)+"/events?kind=quotes", &quotes)
	if quotes.Total != 1 || quotes.Items[0].Post == nil || quotes.Items[0].Post.ID != f.qp ||
		quotes.Items[0].Target == nil || quotes.Items[0].Target.ID != f.b1 {
		t.Fatalf("quotes = %+v", quotes.Items)
	}

	// Pagination: two pages cover exactly the global events, cursor is
	// opaque and view-bound, totals stay view-wide.
	var page1 observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/events?sort=asc&limit=3", &page1)
	if page1.Total != 9 || len(page1.Items) != 3 || page1.NextCursor == "" {
		t.Fatalf("page1 total %d items %d cursor %q", page1.Total, len(page1.Items), page1.NextCursor)
	}
	var page2 observeAPIPage[observeAPIEvent]
	observeAPIFetch(t, f, "/api/v1/board/observe/events?sort=asc&limit=3&cursor="+page1.NextCursor, &page2)
	if len(page2.Items) != 3 || page2.Items[0].EventKey == page1.Items[0].EventKey {
		t.Fatalf("page2 overlaps page1: %+v", page2.Items)
	}
	seen := map[string]bool{}
	for _, event := range append(append([]observeAPIEvent{}, page1.Items...), page2.Items...) {
		seen[event.EventKey] = true
	}
	if len(seen) != 6 {
		t.Fatalf("pages overlap: %d distinct keys", len(seen))
	}
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/events?cursor="+page1.NextCursor[:len(page1.NextCursor)/2]+"x", authHeader,
		http.StatusBadRequest, "invalid_request", "board observe events: invalid parameters or cursor")
}

func TestBoardObserveAPIAuthenticatesControlCallersOnly(t *testing.T) {
	f := observeAPIHarness(t)

	// Missing, malformed and foreign credentials are all the same control
	// 401 with a bearer challenge. An Agent board session token is a real
	// registered credential of the Agent channel — and it never opens the
	// Control observation views.
	boardService := board.New(f.db, func(string) bool { return true })
	agentToken, release, err := boardService.Register(t.Context(), board.Identity{TaskID: "t-a", Role: "worker", ActorID: "a-actor"})
	if err != nil {
		t.Fatal(err)
	}
	release()

	for _, path := range []string{
		"/api/v1/board/observe/projects", "/api/v1/board/observe/agents", "/api/v1/board/observe/edges",
		"/api/v1/board/observe/events", "/api/v1/board/observe/reads/" + itoa(f.read1),
		"/api/v1/board/observe/posts", "/api/v1/board/observe/posts/" + itoa(f.b1),
		"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=readers",
	} {
		observeAPIError(t, f.handler, http.MethodGet, path, "", http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		observeAPIError(t, f.handler, http.MethodGet, path, "Bearer "+agentToken, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		observeAPIError(t, f.handler, http.MethodGet, path, "Bearer wrong-token", http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
	}

	// Console session cookie authenticates without any bearer header, and
	// GETs need no CSRF evidence.
	setup := request(f.handler, http.MethodPost, "/api/v1/auth/setup",
		`{"username":"admin","password":"fixture password 123"}`, map[string]string{"Content-Type": "application/json"})
	requireCode(t, setup, http.StatusCreated)
	cookies := setup.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("setup did not issue a session cookie")
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/board/observe/projects", nil)
	req.AddCookie(cookies[0])
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cookie GET projects = %d (%v)", rec.Code, rec.Header())
	}
	var projects []string
	if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil || len(projects) != 2 {
		t.Fatalf("cookie projects = %s (%v)", rec.Body, err)
	}

	// The valid bearer still works alongside.
	var agents observeAPIPage[observeAPIAgent]
	observeAPIFetch(t, f, "/api/v1/board/observe/agents", &agents)
	if agents.Total != 4 {
		t.Fatalf("bearer agents total = %d", agents.Total)
	}
}

func TestBoardObserveAPIBoundsInputsAndNeverLeaks(t *testing.T) {
	f := observeAPIHarness(t)

	// Unsupported mutations and unknown observe paths stay outside; GET and
	// HEAD share routing rules.
	rec := request(f.handler, http.MethodPost, "/api/v1/board/observe/projects", "", map[string]string{"Authorization": authHeader})
	requireCode(t, rec, http.StatusMethodNotAllowed)
	if allow := rec.Header().Get("Allow"); allow != "GET, HEAD" {
		t.Fatalf("Allow = %q, want GET, HEAD", allow)
	}
	rec = request(f.handler, http.MethodDelete, "/api/v1/board/observe/posts/"+itoa(f.b1), "", map[string]string{"Authorization": authHeader})
	requireCode(t, rec, http.StatusMethodNotAllowed)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec = request(f.handler, method, "/api/v1/board/observe/projects", "", map[string]string{"Authorization": authHeader})
		requireCode(t, rec, http.StatusOK)
		if rec.Header().Get("Cache-Control") != "no-store" || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("%s headers = %v", method, rec.Header())
		}
	}

	// A repo outside the allowlist yields empty results and never leaks
	// existence through details.
	var empty observeAPIPage[observeAPIAgent]
	rec = observeAPIFetch(t, f, "/api/v1/board/observe/agents?repo=other/hidden", &empty)
	if empty.Total != 0 || len(empty.Items) != 0 {
		t.Fatalf("hidden repo agents = %+v", empty.Items)
	}
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/posts/"+itoa(f.z1)+"?repo="+observeAPIZ, authHeader,
		http.StatusNotFound, "not_found", "resource not found")
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/posts/"+itoa(f.z1)+"/events?kind=readers", authHeader,
		http.StatusNotFound, "not_found", "resource not found")
	observeAPIError(t, f.handler, http.MethodGet, "/api/v1/board/observe/agents/"+f.agentA+"?repo="+observeAPIZ, authHeader,
		http.StatusNotFound, "not_found", "resource not found")

	// Case-insensitive allowlist membership matches the board service; the
	// selected repo also scopes the directory to that project's agents.
	var upper observeAPIPage[observeAPIAgent]
	observeAPIFetch(t, f, "/api/v1/board/observe/agents?repo=ACME/X&limit=100", &upper)
	if upper.Total != 1 || len(upper.Items) != 1 || upper.Items[0].ID != f.agentA {
		t.Fatalf("upper repo agents = %+v, want only alpha (case-insensitive scope)", upper.Items)
	}

	// Boundary rejections: every message names the phase, stays single-line,
	// and never echoes the offending value.
	for _, test := range []struct{ path, message string }{
		{"/api/v1/board/observe/agents?limit=abc", "board observe agents: limit must be an integer"},
		{"/api/v1/board/observe/events?sort=sideways", "board observe events: invalid sort"},
		{"/api/v1/board/observe/events?kind=deleted", "board observe events: invalid kind"},
		{"/api/v1/board/observe/events?direction=incoming", "board observe events: direction requires agent"},
		{"/api/v1/board/observe/events?peer=" + itoa(f.b1), "board observe events: peer requires agent"},
		{"/api/v1/board/observe/edges?direction=around", "board observe edges: invalid direction"},
		{"/api/v1/board/observe/edges?kind=mentions", "board observe edges: invalid kind"},
		{"/api/v1/board/observe/edges?through=not-an-event-key", "board observe edges: invalid parameters or cursor"},
		{"/api/v1/board/observe/posts?sort=shuffled", "board observe posts: invalid sort"},
		{"/api/v1/board/observe/agents?cursor=garbage", "board observe agents: invalid parameters or cursor"},
		{"/api/v1/board/observe/posts?cursor=garbage", "board observe posts: invalid parameters or cursor"},
		{"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events", "board observe post events: kind must be before, readers, or quotes"},
		{"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=dreams", "board observe post events: kind must be before, readers, or quotes"},
		{"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=readers&sort=newest", "board observe post events: invalid sort"},
		{"/api/v1/board/observe/posts/abc", "board observe post: post ID must be a positive integer"},
		{"/api/v1/board/observe/posts/0", "board observe post: post ID must be a positive integer"},
		{"/api/v1/board/observe/reads/xyz", "board observe read: read ID must be a positive integer"},
		{"/api/v1/board/observe/posts?q=" + strings.Repeat("查", 200), "board observe posts: search text is too long"},
		{"/api/v1/board/observe/posts?repo=" + strings.Repeat("r", 300), "board observe posts: repo parameter is too long"},
	} {
		observeAPIError(t, f.handler, http.MethodGet, test.path, authHeader, http.StatusBadRequest, "invalid_request", test.message)
	}
	// The rejection itself must not cache.
	rec = request(f.handler, http.MethodGet, "/api/v1/board/observe/agents?limit=abc", "", map[string]string{"Authorization": authHeader})
	requireCode(t, rec, http.StatusBadRequest)
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("invalid observation response missing no-store")
	}

	// Nil allowlist wiring hides everything without failing.
	nilHandler := New(Options{Store: f.db, Token: "test-token"})
	rec = request(nilHandler, http.MethodGet, "/api/v1/board/observe/agents", "", map[string]string{"Authorization": authHeader})
	requireCode(t, rec, http.StatusOK)
	var hidden observeAPIPage[observeAPIAgent]
	if err := json.Unmarshal(rec.Body.Bytes(), &hidden); err != nil || hidden.Total != 0 || len(hidden.Items) != 0 {
		t.Fatalf("nil allowlist agents = %s (%v)", rec.Body, err)
	}
	observeAPIError(t, nilHandler, http.MethodGet, "/api/v1/board/observe/posts/"+itoa(f.b1), authHeader,
		http.StatusNotFound, "not_found", "resource not found")
}

func TestBoardObserveAPISQLiteFailureKeepsSafePhase(t *testing.T) {
	f := observeAPIHarness(t)
	// Close only the SQL pool; the test cleanup closes the rest of the store.
	if err := f.db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	for _, test := range []struct{ path, phase string }{
		{"/api/v1/board/observe/projects", "board observe projects"},
		{"/api/v1/board/observe/agents", "board observe agents"},
		{"/api/v1/board/observe/edges", "board observe edges"},
		{"/api/v1/board/observe/events", "board observe events"},
		{"/api/v1/board/observe/reads/" + itoa(f.read1), "board observe read"},
		{"/api/v1/board/observe/posts", "board observe posts"},
		{"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=readers", "board observe post events"},
	} {
		rec := request(f.handler, http.MethodGet, test.path, "", map[string]string{"Authorization": authHeader})
		requireCode(t, rec, http.StatusInternalServerError)
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s body: %v (%s)", test.path, err, rec.Body)
		}
		message := body.Error.Message
		if body.Error.Code != "internal_error" || !strings.HasPrefix(message, test.phase+":") ||
			strings.ContainsAny(message, "\n\r") || len(message) > 300 {
			t.Fatalf("%s failure = %q %q, want phase %q with a bounded single line", test.path, body.Error.Code, message, test.phase)
		}
		if strings.Contains(message, "secret zeta body") {
			t.Fatalf("%s failure leaks board content: %q", test.path, message)
		}
	}
}

func TestBoardObserveAPIFilteredCursorPagesKeepFilteredTotals(t *testing.T) {
	f := observeAPIHarness(t)
	base := time.Unix(1719000000, 0).UTC()
	// A fifth visible agent (delta) whose label matches the same search as
	// beta's, so the agents filter selects exactly two agents to page over.
	observeAPIPost(t, f.db, base.Add(5*time.Second), observeAPIY, 3, "t-d", "worker", "d-actor", "delta-label", "delta one")

	// Agents and edges run as separate subtests so a failure in one never
	// masks the other's baseline behaviour.
	t.Run("agents", func(t *testing.T) {
		// Agents: filtered directory paged with limit=1. The filtered total must
		// stay 2 on the cursor page, and page 2 must be exactly the second agent.
		var agentsFull observeAPIPage[observeAPIAgent]
		observeAPIFetch(t, f, "/api/v1/board/observe/agents?q=ta-l", &agentsFull)
		if agentsFull.Total != 2 || len(agentsFull.Items) != 2 || agentsFull.NextCursor != "" {
			t.Fatalf("filtered agents = total %d items %d cursor %q, want beta and delta without a cursor", agentsFull.Total, len(agentsFull.Items), agentsFull.NextCursor)
		}
		if agentsFull.Items[0].ID != f.agentB || agentsFull.Items[1].ID != "worker:t-d:d-actor" {
			t.Fatalf("filtered agent order = %s,%s", agentsFull.Items[0].ID, agentsFull.Items[1].ID)
		}
		var agentsPage1 observeAPIPage[observeAPIAgent]
		observeAPIFetch(t, f, "/api/v1/board/observe/agents?q=ta-l&limit=1", &agentsPage1)
		if agentsPage1.Total != 2 || len(agentsPage1.Items) != 1 || agentsPage1.Items[0].ID != f.agentB || agentsPage1.NextCursor == "" {
			t.Fatalf("agents page 1 = total %d items %+v cursor %q", agentsPage1.Total, agentsPage1.Items, agentsPage1.NextCursor)
		}
		var agentsPage2 observeAPIPage[observeAPIAgent]
		observeAPIFetch(t, f, "/api/v1/board/observe/agents?q=ta-l&limit=1&cursor="+agentsPage1.NextCursor, &agentsPage2)
		if agentsPage2.Total != 2 || len(agentsPage2.Items) != 1 || agentsPage2.Items[0].ID != "worker:t-d:d-actor" {
			t.Fatalf("agents page 2 = total %d items %+v cursor %q, want delta with the same filtered total", agentsPage2.Total, agentsPage2.Items, agentsPage2.NextCursor)
		}

	})

	t.Run("edges", func(t *testing.T) {
		// Edges: scoped directional edges out of A, paged with limit=1.
		var edgesFull observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out", &edgesFull)
		if edgesFull.Total != 2 || len(edgesFull.Items) != 2 {
			t.Fatalf("scoped edges = total %d items %d, want A->B and A->C", edgesFull.Total, len(edgesFull.Items))
		}
		var edgesPage1 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&limit=1", &edgesPage1)
		if edgesPage1.Total != 2 || len(edgesPage1.Items) != 1 || edgesPage1.Items[0].To.ID != f.agentB || edgesPage1.NextCursor == "" {
			t.Fatalf("edges page 1 = total %d items %+v cursor %q", edgesPage1.Total, edgesPage1.Items, edgesPage1.NextCursor)
		}
		var edgesPage2 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&limit=1&cursor="+edgesPage1.NextCursor, &edgesPage2)
		if edgesPage2.Total != 2 || len(edgesPage2.Items) != 1 || edgesPage2.Items[0].To.ID != f.agentC || edgesPage2.Items[0].From.ID != f.agentA {
			t.Fatalf("edges page 2 = total %d items %+v cursor %q, want A->C with the same filtered total", edgesPage2.Total, edgesPage2.Items, edgesPage2.NextCursor)
		}

		// Inclusive through cutoff while paging: A's own reads in ascending
		// order give the event keys; the cutoff at read1 (inclusive) keeps both
		// edges, the cutoff at read2 leaves only A->B without a cursor.
		var reads observeAPIPage[observeAPIEvent]
		observeAPIFetch(t, f, "/api/v1/board/observe/events?agent="+f.agentA+"&direction=own&kind=read&sort=asc", &reads)
		if reads.Total != 3 || len(reads.Items) != 3 || reads.Items[0].ReadID != f.read1 || reads.Items[2].ReadID != f.readE {
			t.Fatalf("A read events = total %d items %+v, want read1, read2, readE ascending", reads.Total, reads.Items)
		}
		read1Key, read2Key, readEKey := reads.Items[0].EventKey, reads.Items[1].EventKey, reads.Items[2].EventKey
		var throughPage1 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&through="+readEKey+"&limit=1", &throughPage1)
		if throughPage1.Total != 2 || len(throughPage1.Items) != 1 || throughPage1.NextCursor == "" {
			t.Fatalf("edges through page 1 = total %d items %+v cursor %q", throughPage1.Total, throughPage1.Items, throughPage1.NextCursor)
		}
		var throughPage2 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&through="+readEKey+"&limit=1&cursor="+throughPage1.NextCursor, &throughPage2)
		if throughPage2.Total != 2 || len(throughPage2.Items) != 1 || throughPage2.Items[0].To.ID != f.agentC {
			t.Fatalf("edges through page 2 = total %d items %+v cursor %q", throughPage2.Total, throughPage2.Items, throughPage2.NextCursor)
		}
		var throughRead1 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&through="+read1Key+"&limit=1", &throughRead1)
		if throughRead1.Total != 2 || len(throughRead1.Items) != 1 || throughRead1.Items[0].To.ID != f.agentB || throughRead1.Items[0].ReturnedPosts != 2 {
			t.Fatalf("edges through read1 = total %d items %+v, want A->B inclusive with read1's two returned posts", throughRead1.Total, throughRead1.Items)
		}
		var throughRead2 observeAPIPage[observeAPIEdge]
		observeAPIFetch(t, f, "/api/v1/board/observe/edges?agent="+f.agentA+"&direction=out&through="+read2Key+"&limit=1", &throughRead2)
		if throughRead2.Total != 2 || len(throughRead2.Items) != 1 || throughRead2.Items[0].To.ID != f.agentB ||
			throughRead2.Items[0].Reads != 2 || throughRead2.Items[0].ReturnedPosts != 3 || throughRead2.NextCursor == "" {
			t.Fatalf("edges through read2 = total %d items %+v cursor %q, want A->B inclusive with reads 1 and 2", throughRead2.Total, throughRead2.Items, throughRead2.NextCursor)
		}
	})
}

func TestBoardObserveAPILeavesBoardTablesUntouched(t *testing.T) {
	f := observeAPIHarness(t)
	before := observeAPITableCounts(t, f.db)
	if before[0] != 6 || before[1] != 4 || before[3] != 1 {
		t.Fatalf("fixture seeded unexpectedly: %v", before)
	}
	paths := []string{
		"/api/v1/board/observe/projects",
		"/api/v1/board/observe/agents",
		"/api/v1/board/observe/agents/" + f.agentA,
		"/api/v1/board/observe/edges",
		"/api/v1/board/observe/edges?agent=" + f.agentA + "&peer=" + f.agentB,
		"/api/v1/board/observe/events?sort=asc&limit=2",
		"/api/v1/board/observe/events?agent=" + f.agentB + "&direction=incoming",
		"/api/v1/board/observe/reads/" + itoa(f.read1),
		"/api/v1/board/observe/posts?sort=readers",
		"/api/v1/board/observe/posts/" + itoa(f.b1),
		"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=before",
		"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=readers",
		"/api/v1/board/observe/posts/" + itoa(f.b1) + "/events?kind=quotes",
	}
	for _, path := range paths {
		rec := request(f.handler, http.MethodGet, path, "", map[string]string{"Authorization": authHeader})
		requireCode(t, rec, http.StatusOK)
	}
	after := observeAPITableCounts(t, f.db)
	if before != after {
		t.Fatalf("board tables changed around observation: before %v after %v", before, after)
	}
}
