package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/board"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/boardipc"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runner"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestBoardQuoteCLI(t *testing.T) {
	ctx := t.Context()
	database, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	first := boardTestActor(t, database, "test/first", 17, "first")
	second := boardTestActor(t, database, "test/second", 32, "second")
	files := boardipc.NewServer()
	defer files.Close()
	service := board.New(database, func(repo string) bool { return repo == "test/first" || repo == "test/second" })
	open := boardSession(service, files, buildReviewDaemon(t))
	run := func(actor runner.BoardIdentity, body string, args ...string) (string, error) {
		t.Helper()
		session, err := open(ctx, t.TempDir(), actor)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		command := exec.CommandContext(ctx, session.Command, args...)
		for key, value := range session.Env {
			command.Env = append(command.Env, key+"="+value)
		}
		command.Stdin = strings.NewReader(body)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	for _, actor := range []runner.BoardIdentity{first, second} {
		if out, err := run(actor, actor.ActorID, "post"); err != nil {
			t.Fatalf("plain post: %s, %v", out, err)
		}
	}
	if out, err := run(first, "must roll back", "post", "--quote", "2", "--quote", "99"); err == nil || !strings.Contains(out, "quoted post") {
		t.Fatalf("missing source: %s, %v", out, err)
	}
	if out, err := run(first, "my note\n", "post", "--quote", "2", "--quote", "1"); err != nil {
		t.Fatalf("quote post: %s, %v", out, err)
	}
	out, err := run(first, "", "read")
	var page board.Page
	if err != nil || json.Unmarshal([]byte(out), &page) != nil || len(page.Posts) != 2 {
		t.Fatalf("read: %s, %v", out, err)
	}
	quotes := page.Posts[0].Quotes
	if page.Posts[0].Body != "my note\n" || len(quotes) != 2 || quotes[0].ID != 2 || quotes[0].Excerpt != second.ActorID ||
		quotes[1].ID != 1 || quotes[1].Excerpt != first.ActorID || len(page.Posts[1].Quotes) != 0 {
		t.Fatalf("unexpected page: %s", out)
	}
}

func TestBoardHTTPAndSessionFileTransportShareAttribution(t *testing.T) {
	ctx := t.Context()
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	first := boardTestActor(t, db, "test/first", 17, "signal-protection")
	second := boardTestActor(t, db, "test/second", 32, "signal-capacity")
	type boardRead struct {
		Posts []struct {
			Body          string `json:"body"`
			Repo          string `json:"repo"`
			Issue         int    `json:"issue"`
			TaskID        string `json:"task_id"`
			AuthorID      string `json:"author_id"`
			AuthorLabel   string `json:"author_label"`
			AuthorDisplay string `json:"author_display"`
		}
	}
	service, stopHistory := board.NewWithReadHistory(db, func(repo string) bool { return repo == "test/first" || repo == "test/second" })
	defer stopHistory()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	files := boardipc.NewServer()
	defer files.Close()
	openSession := boardSession(service, files, executable)
	session, err := openSession(ctx, t.TempDir(), first)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	for key, value := range session.Env {
		t.Setenv(key, value)
	}
	if target, err := os.Readlink(session.Command); err != nil || target != executable {
		t.Fatalf("cv-board alias target = %q, error = %v", target, err)
	}

	other, err := openSession(ctx, t.TempDir(), second)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	otherToken := other.Env[boardipc.EnvToken]
	const postsPath = "/api/v1/board/posts"
	handler := withBoardHTTP(http.NotFoundHandler(), service)
	request := func(method, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, postsPath, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "text/plain; charset=utf-8")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res
	}
	if res := request(http.MethodGet, "not-a-session-token", ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("HTTP unauthenticated status = %d", res.Code)
	}
	if res := request(http.MethodPost, otherToken, "端口占用\n从另一个项目提供的线索"); res.Code != http.StatusCreated {
		t.Fatalf("HTTP post status = %d: %s", res.Code, res.Body)
	}

	var stdout, stderr bytes.Buffer
	args := []string{"read", "--repo", "test/second", "--issue", "32", "--query", "端口占用"}
	if err := boardipc.Run(ctx, args, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("cross-project read: %v (%s)", err, &stderr)
	}
	var cross boardRead
	if err := json.Unmarshal(stdout.Bytes(), &cross); err != nil || len(cross.Posts) != 1 {
		t.Fatalf("cross-project read returned %s, error = %v", &stdout, err)
	}
	otherPost := cross.Posts[0]
	if !strings.Contains(otherPost.Body, "端口占用") || otherPost.AuthorID != second.ActorID ||
		otherPost.AuthorLabel != "signal-capacity" || otherPost.AuthorDisplay != "signal-capacity" {
		t.Fatalf("cross-project post = %+v", otherPost)
	}

	body := "第一行\n\n  最后一行\n"
	stdout.Reset()
	stderr.Reset()
	if err := boardipc.Run(ctx, []string{"post"}, strings.NewReader(body), &stdout, &stderr); err != nil {
		t.Fatalf("session post: %v (%s)", err, &stderr)
	}
	// Change the source record after publication. The stored post must keep the original label.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`UPDATE task_actors SET label=? WHERE task_id=? AND id=?`, "later-label", first.TaskID, first.ActorID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	res := request(http.MethodGet, session.Env[boardipc.EnvToken], "")
	var got boardRead
	if err := json.Unmarshal(res.Body.Bytes(), &got); res.Code != http.StatusOK || err != nil || len(got.Posts) != 1 {
		t.Fatalf("HTTP read status = %d, error = %v, body = %s", res.Code, err, res.Body)
	}
	post := got.Posts[0]
	if post.Body != body || post.Repo != "test/first" || post.Issue != 17 || post.TaskID != first.TaskID || post.AuthorID != first.ActorID ||
		post.AuthorLabel != "signal-protection" || post.AuthorDisplay != "signal-protection" {
		t.Fatalf("post after cross-project read = %+v", post)
	}

	session.Close()
	if _, err := os.Lstat(session.Command); !os.IsNotExist(err) {
		t.Fatalf("old cv-board alias still available after release: %v", err)
	}
	if _, err := os.Stat(session.Env[boardipc.EnvEndpoint]); !os.IsNotExist(err) {
		t.Fatalf("old request endpoint still available after release: %v", err)
	}
	if res := request(http.MethodGet, session.Env[boardipc.EnvToken], ""); res.Code != http.StatusUnauthorized {
		t.Fatalf("released session still authorized over HTTP: %d", res.Code)
	}
	stdout.Reset()
	stderr.Reset()
	if err := boardipc.Run(ctx, []string{"read"}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("the old environment still allows a board read")
	}
	for key, value := range other.Env {
		t.Setenv(key, value)
	}
	stdout.Reset()
	stderr.Reset()
	if err := boardipc.Run(ctx, []string{"read"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("the other endpoint stopped after release: %v (%s)", err, &stderr)
	}
	if !strings.Contains(stdout.String(), "端口占用") {
		t.Fatalf("second session read returned %s", &stdout)
	}
	other.Close()
	stopHistory()
	if err := db.Change(ctx, func(tx *store.Tx) error {
		var total, linked, crossProject, updated int
		err := tx.QueryRow(`SELECT (SELECT count(*) FROM board_reads), count(*),
			count(*) FILTER (WHERE r.task_id=? AND r.reader_id=? AND r.reader_role='worker'
			AND r.reader_label='signal-protection' AND r.repo='test/first' AND r.issue=17
			AND r.target_repo='test/second' AND r.target_issue=32 AND r.query='端口占用'
			AND p.repo='test/second'),
			count(*) FILTER (WHERE r.reader_id=? AND r.reader_label='later-label' AND p.repo='test/first')
			FROM board_reads r JOIN board_read_posts rp ON rp.read_id=r.id JOIN board_posts p ON p.id=rp.post_id`,
			first.TaskID, first.ActorID, first.ActorID).Scan(&total, &linked, &crossProject, &updated)
		if err != nil {
			return err
		}
		if total != 3 || linked != 3 || crossProject != 1 || updated != 1 {
			return fmt.Errorf("read history: total=%d linked=%d cross=%d updated=%d", total, linked, crossProject, updated)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func boardTestActor(t *testing.T, db *store.Store, repo string, issue int, label string) runner.BoardIdentity {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC()
	if _, err := db.GetOrStartCursor(ctx, repo, now); err != nil {
		t.Fatal(err)
	}
	if err := db.CommitDiscovery(ctx, repo, now, []store.Task{{
		IssueKey: fmt.Sprintf("%s#%d", repo, issue), Repo: repo, IssueNumber: issue,
		Title: "Board test", State: store.Queued, CreatedAt: now,
	}}, nil); err != nil {
		t.Fatal(err)
	}
	task, ok, err := db.Claim(ctx, 2, []string{repo})
	if err != nil || !ok {
		t.Fatalf("claim %s: ok = %t, error = %v", repo, ok, err)
	}
	actor := store.Actor{ID: fmt.Sprintf("w-board-%d", issue), TaskID: task.ID, Role: "worker", Label: label}
	if err := db.Change(ctx, func(tx *store.Tx) error { return tx.CreateActor(&actor) }); err != nil {
		t.Fatal(err)
	}
	return runner.BoardIdentity{TaskID: task.ID, ActorID: actor.ID, Role: actor.Role}
}
