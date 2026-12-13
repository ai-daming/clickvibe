package board

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 25)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedTask(t *testing.T, db *store.Store, id, repo string, issue int) store.Task {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?)`, id, repo+"#"+strconv.Itoa(issue), repo, issue, "board task", "queued", now.UnixNano(), now.UnixNano())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func createActor(t *testing.T, db *store.Store, id, taskID, role string) {
	t.Helper()
	err := db.Change(context.Background(), func(tx *store.Tx) error {
		return tx.CreateActor(&store.Actor{ID: id, TaskID: taskID, Role: role})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReadMineAcrossWorkerAssignments(t *testing.T) {
	database := openStore(t)
	ctx := t.Context()
	seedTask(t, database, "first", "org/repo", 1)
	seedTask(t, database, "second", "org/repo", 2)
	service := New(database, nil)
	for _, actor := range []store.Actor{
		{ID: "w-first", Role: "worker", TaskID: "first", WorkerIdentity: "W-123"},
		{ID: "w-other", Role: "worker", TaskID: "second", WorkerIdentity: "W-456"},
		{ID: "w-return", Role: "worker", TaskID: "second", WorkerIdentity: "W-123"},
	} {
		if err := database.Change(ctx, func(tx *store.Tx) error { return tx.CreateActor(&actor) }); err != nil {
			t.Fatal(err)
		}
		token, release, err := service.Register(ctx, Identity{Role: actor.Role, TaskID: actor.TaskID, ActorID: actor.ID})
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		if _, err := service.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"note"}`)); err != nil {
			t.Fatal(err)
		}
		if actor.ID == "w-return" {
			result, err := service.Handle(ctx, token, json.RawMessage(`{"op":"read","mine":true}`))
			if err != nil {
				t.Fatal(err)
			}
			posts := result.(Page).Posts
			if len(posts) != 2 || posts[0].AuthorID != "w-return" || posts[1].AuthorID != "w-first" {
				t.Fatalf("my posts: %+v", posts)
			}
		}
		actor.State = store.ActorClosed
		if err := database.Change(ctx, func(tx *store.Tx) error { return tx.SaveActor(&actor) }); err != nil {
			t.Fatal(err)
		}
	}
	createActor(t, database, "second:lead", "second", "lead")
	token, release, err := service.Register(ctx, Identity{TaskID: "second", Role: "lead", ActorID: "second:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	result, err := service.Handle(ctx, token, json.RawMessage(`{"op":"read","worker":"W-123"}`))
	if err != nil || len(result.(Page).Posts) != 2 {
		t.Fatalf("public Worker posts: %+v %v", result, err)
	}
}

func TestRegisterLeadWorkerAndReadOwnRepo(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	svc := New(db, func(repo string) bool { return strings.EqualFold(repo, "acme/other") })

	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatalf("register lead: %v", err)
	}

	// Post through Handle; only the assigned ID is returned.
	res, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"first post"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	firstID := res.(postResult).ID
	if firstID == 0 {
		t.Fatal("expected non-zero post id")
	}

	// Second post preserves whitespace and UTF-8.
	res, err = svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"  keep\n\nspacing "}`))
	if err != nil {
		t.Fatalf("second post: %v", err)
	}
	secondID := res.(postResult).ID

	// Attribution verified by reading back the identity's own source.
	read, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	page := read.(Page)
	if len(page.Posts) != 2 || page.Posts[0].ID != secondID || page.Posts[1].ID != firstID {
		t.Fatalf("order wrong: %+v", page.Posts)
	}
	post := page.Posts[1]
	if post.Body != "first post" || post.Repo != "acme/widget" || post.Issue != 7 {
		t.Fatalf("unexpected post %+v", post)
	}
	if post.TaskID != "t-1" || post.AuthorRole != "lead" || post.AuthorID != "t-1:lead" {
		t.Fatalf("attribution wrong: %+v", post)
	}
	if post.PublishedAt.Location() != time.UTC {
		t.Fatalf("published_at not UTC: %v", post.PublishedAt.Location())
	}
	second := page.Posts[0]
	if second.Body != "  keep\n\nspacing " || !utf8.ValidString(second.Body) {
		t.Fatalf("body mutated: %q", second.Body)
	}
	if page.NextBefore != 0 {
		t.Fatalf("unexpected next_before %d", page.NextBefore)
	}

	// Cross-repo: another lead posts to its own source, then the first lead
	// reads it explicitly (case-insensitive repo match).
	seedTask(t, db, "t-2", "acme/other", 8)
	createActor(t, db, "t-2:lead", "t-2", "lead")
	otherToken, releaseOther, err := svc.Register(ctx, Identity{TaskID: "t-2", Role: "lead", ActorID: "t-2:lead"})
	if err != nil {
		t.Fatalf("register other lead: %v", err)
	}
	defer releaseOther()
	if _, err := svc.Handle(ctx, otherToken, json.RawMessage(`{"op":"post","body":"from other"}`)); err != nil {
		t.Fatalf("other post: %v", err)
	}
	cross, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","repo":"acme/OTHER"}`))
	if err != nil {
		t.Fatalf("explicit cross-repo read: %v", err)
	}
	crossPage := cross.(Page)
	if len(crossPage.Posts) != 1 || crossPage.Posts[0].Repo != "acme/other" || crossPage.Posts[0].Body != "from other" {
		t.Fatalf("cross-repo read wrong: %+v", crossPage.Posts)
	}
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","repo":"acme/elsewhere"}`)); err == nil {
		t.Fatal("expected unmanaged repo read to fail")
	}

	// Revoked token rejected.
	release()
	releaseOther()
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`)); err == nil {
		t.Fatal("expected revoked token to fail")
	}
}

func TestRegisterStructuralOnly(t *testing.T) {
	// Register performs no store I/O, so a nil store is safe for valid
	// structural identities.
	svc := New(nil, nil)
	ctx := context.Background()
	_, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatalf("structural lead register: %v", err)
	}
	release()
	_, releaseRev, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "reviewer", RunID: 5})
	if err != nil {
		t.Fatalf("structural reviewer register: %v", err)
	}
	releaseRev()
	// A cancelled context is honored without touching the store.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := svc.Register(cctx, Identity{TaskID: "t-1", Role: "worker", ActorID: "w"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	// Structurally invalid identities are rejected by Register itself.
	bad := []Identity{
		{Role: "lead", ActorID: "a"},                            // empty task
		{TaskID: "t", Role: "worker"},                           // empty actor
		{TaskID: "t", Role: "lead", ActorID: "a", RunID: 3},     // lead with run
		{TaskID: "t", Role: "reviewer", ActorID: "a", RunID: 3}, // reviewer with actor
		{TaskID: "t", Role: "reviewer"},                         // zero run
		{TaskID: "t", Role: "reviewer", RunID: -1},              // negative run
		{TaskID: "t", Role: "other", ActorID: "a"},              // unknown role
	}
	for _, id := range bad {
		if _, _, err := svc.Register(ctx, id); !errors.Is(err, ErrIdentityGone) {
			t.Fatalf("expected ErrIdentityGone for %+v, got %v", id, err)
		}
	}
}

func TestIdentityGoneDeniedAtHandle(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	seedTask(t, db, "t-2", "acme/other", 9)
	createActor(t, db, "w1", "t-1", "worker")
	workerRun, err := db.StartRun(ctx, store.Run{TaskID: "t-1", Role: "worker", Stage: "work", SessionID: "s2", Backend: "b", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	reviewRun, err := db.StartRun(ctx, store.Run{TaskID: "t-1", Role: "reviewer", Stage: "review", SessionID: "s3", Backend: "b", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(db, func(string) bool { return true })

	cases := []struct {
		name string
		id   Identity
	}{
		{"missing task", Identity{TaskID: "missing", Role: "lead", ActorID: "x"}},
		{"missing actor", Identity{TaskID: "t-1", Role: "worker", ActorID: "ghost"}},
		{"wrong role", Identity{TaskID: "t-1", Role: "lead", ActorID: "w1"}},
		{"missing run", Identity{TaskID: "t-1", Role: "reviewer", RunID: 999}},
		{"wrong run role", Identity{TaskID: "t-1", Role: "reviewer", RunID: workerRun.ID}},
		{"actor from other task", Identity{TaskID: "t-2", Role: "worker", ActorID: "w1"}},
		{"run from other task", Identity{TaskID: "t-2", Role: "reviewer", RunID: reviewRun.ID}},
	}
	for _, tc := range cases {
		token, release, err := svc.Register(ctx, tc.id)
		if err != nil {
			t.Fatalf("%s: register: %v", tc.name, err)
		}
		if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`)); !errors.Is(err, ErrIdentityGone) {
			t.Fatalf("%s: read: got %v", tc.name, err)
		}
		if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"hi"}`)); !errors.Is(err, ErrIdentityGone) {
			t.Fatalf("%s: post: got %v", tc.name, err)
		}
		// HTTP path hits the real store command and denies too.
		req := httptest.NewRequest("GET", "/board", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Fatalf("%s: GET: got %d", tc.name, rec.Code)
		}
		release()
	}

	// Closed worker with an old valid token: denied on read and post.
	closedToken, releaseClosed, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "worker", ActorID: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	defer releaseClosed()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE task_actors SET state=? WHERE task_id=? AND id=?`, store.ActorClosed, "t-1", "w1")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Handle(ctx, closedToken, json.RawMessage(`{"op":"read"}`)); !errors.Is(err, ErrIdentityGone) {
		t.Fatalf("closed worker read: got %v", err)
	}
	if _, err := svc.Handle(ctx, closedToken, json.RawMessage(`{"op":"post","body":"late"}`)); !errors.Is(err, ErrIdentityGone) {
		t.Fatalf("closed worker post: got %v", err)
	}
	req := httptest.NewRequest("POST", "/board", strings.NewReader("late"))
	req.Header.Set("Authorization", "Bearer "+closedToken)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("closed worker POST: got %d", rec.Code)
	}
}

func TestReviewerRunIdentity(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	run, err := db.StartRun(ctx, store.Run{TaskID: "t-1", Role: "reviewer", Stage: "review", SessionID: "s", Backend: "b", Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	svc := New(db, func(string) bool { return true })
	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "reviewer", RunID: run.ID})
	if err != nil {
		t.Fatalf("register reviewer: %v", err)
	}
	defer release()
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"review note"}`)); err != nil {
		t.Fatalf("post: %v", err)
	}
	read, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	page := read.(Page)
	if len(page.Posts) != 1 {
		t.Fatalf("expected one post: %+v", page.Posts)
	}
	post := page.Posts[0]
	if post.AuthorRole != "reviewer" || post.AuthorID != strconv.FormatInt(run.ID, 10) || post.TaskID != "t-1" {
		t.Fatalf("reviewer attribution wrong: %+v", post)
	}
	run.Status = "done"
	if err := db.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	// Existing token for the finished run is denied on read and post.
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`)); !errors.Is(err, ErrIdentityGone) {
		t.Fatalf("finished reviewer read: got %v", err)
	}
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"late note"}`)); !errors.Is(err, ErrIdentityGone) {
		t.Fatalf("finished reviewer post: got %v", err)
	}
}

func TestSearchFilterPaging(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	svc := New(db, func(string) bool { return true })
	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i := 0; i < 5; i++ {
		body := "plain note " + strconv.Itoa(i)
		if i == 2 {
			// Multiline, non-ASCII keyword with literal % and _ characters.
			body = "find me\n50% done_快 needle here"
		}
		if _, err := svc.Handle(ctx, token, mustJSON(t, map[string]any{"op": "post", "body": body})); err != nil {
			t.Fatal(err)
		}
	}

	// Keyword search: literal match including % and _.
	page, err := readPage(svc, ctx, token, `{"op":"read","query":"50% done_快 needle"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 || !strings.Contains(page.Posts[0].Body, "needle") {
		t.Fatalf("search wrong: %+v", page.Posts)
	}
	// Issue filter: posts always carry the task's issue 7; issue 3 is empty.
	page, err = readPage(svc, ctx, token, `{"op":"read","issue":7}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 5 {
		t.Fatalf("issue 7 filter wrong: %+v", page.Posts)
	}
	for _, p := range page.Posts {
		if p.Issue != 7 {
			t.Fatalf("issue filter wrong: %+v", p)
		}
	}
	page, err = readPage(svc, ctx, token, `{"op":"read","issue":3}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 0 {
		t.Fatalf("issue 3 filter wrong: %+v", page.Posts)
	}
	// Negative values rejected.
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","issue":-1}`)); err == nil {
		t.Fatal("expected negative issue to fail")
	}
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","limit":-5}`)); err == nil {
		t.Fatal("expected negative limit to fail")
	}
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","before":-1}`)); err == nil {
		t.Fatal("expected negative before to fail")
	}
	// Paging: limit 2, then next_before.
	page, err = readPage(svc, ctx, token, `{"op":"read","limit":2}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 2 || page.NextBefore == 0 {
		t.Fatalf("paging wrong: %+v next=%d", page.Posts, page.NextBefore)
	}
	page2, err := readPage(svc, ctx, token, `{"op":"read","limit":2,"before":`+strconv.FormatInt(page.NextBefore, 10)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page2.Posts) == 0 || page2.Posts[0].ID >= page.Posts[1].ID {
		t.Fatalf("before page wrong: %+v", page2.Posts)
	}

	// Invalid body rejected.
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"post","body":""}`)); err == nil {
		t.Fatal("expected empty body to fail")
	}
	long := strings.Repeat("a", 65537)
	if _, err := svc.Handle(ctx, token, mustJSON(t, map[string]any{"op": "post", "body": long})); err == nil {
		t.Fatal("expected oversize body to fail")
	}
}

func TestBoardQuotes(t *testing.T) {
	database := openStore(t)
	ctx := t.Context()
	seedTask(t, database, "home", "acme/home", 1)
	createActor(t, database, "self", "home", "worker")
	managed := true
	service := New(database, func(repo string) bool { return managed && repo == "acme/other" })
	delivery := &readDelivery{}
	service.onRead = delivery.record
	token, release, err := service.Register(ctx, Identity{TaskID: "home", Role: "worker", ActorID: "self"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := database.InsertBoardPost(ctx, store.BoardPost{
		Repo: "acme/other", Issue: 8, AuthorID: "old", AuthorRole: "worker", AuthorLabel: "legacy",
		Body: strings.Repeat("字", 121),
	}); err != nil {
		t.Fatal(err)
	}
	post := func(query string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/board?"+query, strings.NewReader("  new\n"))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		service.ServeHTTP(response, request)
		return response
	}
	for _, query := range []string{"quote=bad", "quote=0", "quote=1&quote=2", "quote=1&quote=99", "quote=1&quote=%zz", strings.Repeat("quote=1&", 21)} {
		response := post(query)
		if response.Code != 400 || !strings.Contains(response.Body.String(), "quote") {
			t.Fatalf("invalid quote %s: %d %s", query, response.Code, response.Body)
		}
	}
	if _, err := service.Handle(ctx, token, json.RawMessage(`{"op":"post","body":"mine","quote_ids":[1]}`)); err != nil {
		t.Fatal(err)
	}
	if response := post("quote=2&quote=1"); response.Code != 201 || !strings.Contains(response.Body.String(), `"id":3`) {
		t.Fatalf("post: %d %s", response.Code, response.Body)
	}
	page, err := readPage(service, ctx, token, `{"op":"read","mine":true,"limit":1}`)
	if err != nil || len(page.Posts) != 1 || page.NextBefore != 3 || page.Posts[0].Body != "  new\n" {
		t.Fatalf("page: %+v %v", page, err)
	}
	raw := mustJSON(t, page)
	quotes := page.Posts[0].Quotes
	if len(quotes) != 2 || quotes[0].ID != 2 || quotes[0].AuthorDisplay != "self" || quotes[0].Excerpt != "mine" ||
		quotes[1].ID != 1 || quotes[1].AuthorDisplay != "legacy" || quotes[1].Repo != "acme/other" || quotes[1].Issue != 8 ||
		quotes[1].Excerpt != strings.Repeat("字", 120)+"…" || strings.Count(string(raw), `"quotes"`) != 1 {
		t.Fatalf("ordered one-level quotes: %s", raw)
	}
	page.Delivered()
	if delivery.calls != 1 || len(delivery.ids) != 1 || delivery.ids[0] != 3 {
		t.Fatalf("unexpected read history: %+v", delivery)
	}
	managed = false
	if response := post("quote=2&quote=1"); response.Code != 400 || strings.Contains(response.Body.String(), "acme/other") {
		t.Fatalf("unmanaged post: %d %s", response.Code, response.Body)
	}
	page, err = readPage(service, ctx, token, `{"op":"read"}`)
	raw = mustJSON(t, page)
	if err != nil || len(page.Posts) != 2 || strings.Contains(string(raw), "legacy") || strings.Count(string(raw), `"quotes"`) != 1 {
		t.Fatalf("visibility after removal: %s %v", raw, err)
	}
}

func TestServeHTTP(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	svc := New(db, func(string) bool { return true })
	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	// Unauthenticated.
	req := httptest.NewRequest("GET", "/board", nil)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("unauthenticated GET: got %d", rec.Code)
	}

	// POST plain text.
	req = httptest.NewRequest("POST", "/board", strings.NewReader("hello board\n"))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "text/plain")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 201 {
		t.Fatalf("POST: got %d body %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 {
		t.Fatalf("created payload: %v %s", err, rec.Body.String())
	}

	// GET with params.
	req = httptest.NewRequest("GET", "/board?q=hello&limit=10&before=0", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET: got %d body %s", rec.Code, rec.Body.String())
	}
	var page struct {
		Posts      []store.BoardPost `json:"posts"`
		NextBefore int64             `json:"next_before,omitempty"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 1 || page.Posts[0].Body != "hello board\n" || page.Posts[0].Repo != "acme/widget" {
		t.Fatalf("GET payload wrong: %+v", page.Posts)
	}

	// Bad token 401, even with an explicit repo param; DELETE 405.
	req = httptest.NewRequest("GET", "/board?repo=acme/widget", nil)
	req.Header.Set("Authorization", "Bearer nope")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("bad token: got %d", rec.Code)
	}
	req = httptest.NewRequest("DELETE", "/board", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 405 {
		t.Fatalf("DELETE: got %d", rec.Code)
	}

	// Error messages must not leak inputs or credentials.
	release()
	req = httptest.NewRequest("GET", "/board?q=secretneedle", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != 401 || strings.Contains(rec.Body.String(), "secretneedle") {
		t.Fatalf("leaked token/inputs: %d %s", rec.Code, rec.Body.String())
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readPage(svc *Service, ctx context.Context, token string, raw string) (Page, error) {
	res, err := svc.Handle(ctx, token, json.RawMessage(raw))
	if err != nil {
		return Page{}, err
	}
	return res.(Page), nil
}

func TestReadDisplaysAuthorIDWithoutStoredLabel(t *testing.T) {
	ctx := t.Context()
	db := openStore(t)
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	svc := New(db, nil)
	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	if _, err := db.InsertBoardPost(ctx, store.BoardPost{
		Body: "old post", Repo: "acme/widget", Issue: 7, TaskID: "t-1",
		AuthorRole: "worker", AuthorID: "w-legacy",
	}); err != nil {
		t.Fatal(err)
	}
	result, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var page struct {
		Posts []struct {
			AuthorID      string `json:"author_id"`
			AuthorLabel   string `json:"author_label"`
			AuthorDisplay string `json:"author_display"`
		}
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Posts) != 1 {
		t.Fatalf("read response = %s, error = %v", raw, err)
	}
	post := page.Posts[0]
	if post.AuthorLabel != "" || post.AuthorID != "w-legacy" || post.AuthorDisplay != "w-legacy" {
		t.Fatalf("legacy post should display its original author ID: %+v", post)
	}
}

type readDelivery struct {
	calls  int
	id     Identity
	origin store.BoardOrigin
	repo   string
	issue  int
	query  string
	ids    []int64
}

func (r *readDelivery) record(id Identity, origin store.BoardOrigin, repo string, issue int, query string, ids []int64) {
	r.calls++
	r.id, r.origin, r.repo, r.issue, r.query, r.ids = id, origin, repo, issue, query, ids
}

func TestReadDeliveryOnHandle(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	seedTask(t, db, "t-2", "acme/other", 8)
	svc := New(db, func(repo string) bool { return strings.EqualFold(repo, "acme/other") })
	delivery := &readDelivery{}
	svc.onRead = delivery.record
	identity := Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"}
	token, release, err := svc.Register(ctx, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for i := 0; i < 3; i++ {
		if _, err := svc.Handle(ctx, token, mustJSON(t, map[string]any{"op": "post", "body": "note " + strconv.Itoa(i)})); err != nil {
			t.Fatal(err)
		}
	}

	page, err := readPage(svc, ctx, token, `{"op":"read","limit":2}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 2 || page.NextBefore == 0 {
		t.Fatalf("page wrong: %+v next=%d", page.Posts, page.NextBefore)
	}
	if delivery.calls != 0 {
		t.Fatalf("Handle alone must not deliver, got %d calls", delivery.calls)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "deliver") {
		t.Fatalf("Page JSON changed: %s", raw)
	}
	page.Delivered()
	if delivery.calls != 1 {
		t.Fatalf("expected exactly one delivery, got %d", delivery.calls)
	}
	if delivery.id != identity {
		t.Fatalf("identity wrong: %+v", delivery.id)
	}
	if delivery.origin != (store.BoardOrigin{Repo: "acme/widget", Issue: 7}) {
		t.Fatalf("origin wrong: %+v", delivery.origin)
	}
	if delivery.repo != "acme/widget" || delivery.issue != 0 || delivery.query != "" {
		t.Fatalf("target wrong: repo=%q issue=%d query=%q", delivery.repo, delivery.issue, delivery.query)
	}
	if len(delivery.ids) != 2 || delivery.ids[0] != page.Posts[0].ID || delivery.ids[1] != page.Posts[1].ID {
		t.Fatalf("page ids wrong: %v vs %+v", delivery.ids, page.Posts)
	}

	delivery.calls = 0
	page, err = readPage(svc, ctx, token, `{"op":"read","repo":"acme/other","query":"needle","issue":8}`)
	if err != nil {
		t.Fatal(err)
	}
	page.Delivered()
	if delivery.calls != 1 || delivery.repo != "acme/other" || delivery.query != "needle" || delivery.issue != 8 {
		t.Fatalf("explicit read delivery wrong: calls=%d repo=%q query=%q issue=%d", delivery.calls, delivery.repo, delivery.query, delivery.issue)
	}

	delivery.calls = 0
	page, err = readPage(svc, ctx, token, `{"op":"read","query":"nomatch"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Posts) != 0 {
		t.Fatalf("unexpected posts: %+v", page.Posts)
	}
	page.Delivered()
	if delivery.calls != 1 || len(delivery.ids) != 0 {
		t.Fatalf("empty page delivery wrong: calls=%d ids=%v", delivery.calls, delivery.ids)
	}

	delivery.calls = 0
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read","repo":"acme/nowhere"}`)); err == nil {
		t.Fatal("expected unmanaged repo read to fail")
	}
	if _, err := svc.Handle(ctx, token, mustJSON(t, map[string]any{"op": "post", "body": "one more"})); err != nil {
		t.Fatal(err)
	}
	release()
	if _, err := svc.Handle(ctx, token, json.RawMessage(`{"op":"read"}`)); err == nil {
		t.Fatal("expected revoked token to fail")
	}
	if delivery.calls != 0 {
		t.Fatalf("failures and posts must not deliver, got %d calls", delivery.calls)
	}
}

type failingWriter struct {
	code int
}

func (w *failingWriter) Header() http.Header { return http.Header{} }

func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func (w *failingWriter) WriteHeader(code int) { w.code = code }

func TestReadDeliveryOnHTTP(t *testing.T) {
	db := openStore(t)
	ctx := t.Context()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "t-1:lead", "t-1", "lead")
	svc := New(db, func(repo string) bool { return strings.EqualFold(repo, "acme/widget") })
	delivery := &readDelivery{}
	svc.onRead = delivery.record
	token, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "t-1:lead"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := svc.Handle(ctx, token, mustJSON(t, map[string]any{"op": "post", "body": "hello board"})); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/board?q=hello&issue=7&limit=5", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET: got %d body %s", rec.Code, rec.Body.String())
	}
	if delivery.calls != 1 {
		t.Fatalf("successful GET must deliver once, got %d", delivery.calls)
	}
	if delivery.repo != "acme/widget" || delivery.issue != 7 || delivery.query != "hello" || len(delivery.ids) != 1 {
		t.Fatalf("GET delivery wrong: repo=%q issue=%d query=%q ids=%v", delivery.repo, delivery.issue, delivery.query, delivery.ids)
	}

	delivery.calls = 0
	req = httptest.NewRequest("GET", "/board", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	fail := &failingWriter{}
	svc.ServeHTTP(fail, req)
	if delivery.calls != 0 {
		t.Fatalf("failed encode must not deliver: calls=%d", delivery.calls)
	}

	req = httptest.NewRequest("GET", "/board", nil)
	req.Header.Set("Authorization", "Bearer nope")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized || delivery.calls != 0 {
		t.Fatalf("bad token must not deliver: code=%d calls=%d", rec.Code, delivery.calls)
	}
	req = httptest.NewRequest("GET", "/board?repo=acme/elsewhere", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || delivery.calls != 0 {
		t.Fatalf("forbidden repo must not deliver: code=%d calls=%d", rec.Code, delivery.calls)
	}
	req = httptest.NewRequest("POST", "/board", strings.NewReader("text post"))
	req.Header.Set("Authorization", "Bearer "+token)
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || delivery.calls != 0 {
		t.Fatalf("post must not deliver: code=%d calls=%d", rec.Code, delivery.calls)
	}
}
