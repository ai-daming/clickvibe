package board

import (
	"context"
	"encoding/json"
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

func TestRegisterRejectsBadIdentities(t *testing.T) {
	db := openStore(t)
	ctx := context.Background()
	seedTask(t, db, "t-1", "acme/widget", 7)
	createActor(t, db, "w1", "t-1", "worker")
	svc := New(db, func(string) bool { return true })
	if _, _, err := svc.Register(ctx, Identity{TaskID: "missing", Role: "lead", ActorID: "x"}); err == nil {
		t.Fatal("expected missing task to fail")
	}
	if _, _, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "lead", ActorID: "w1"}); err == nil {
		t.Fatal("expected role mismatch to fail")
	}
	_, release, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "worker", ActorID: "w1"})
	if err != nil {
		t.Fatalf("expected idle worker to register: %v", err)
	}
	defer release()
	if _, _, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "reviewer", ActorID: "w1", RunID: 99}); err == nil {
		t.Fatal("expected reviewer with missing run to fail")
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
	// Finished run no longer registers.
	run.Status = "done"
	if err := db.FinishRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Register(ctx, Identity{TaskID: "t-1", Role: "reviewer", RunID: run.ID}); err == nil {
		t.Fatal("expected finished run reviewer to fail")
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
