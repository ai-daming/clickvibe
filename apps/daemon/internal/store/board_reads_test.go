package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestBoardReadLedgerRoundTrip(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	alpha := boardTestPost(t, db, "beta/gamma", 2)
	second := boardTestPost(t, db, "beta/gamma", 2)
	cross := boardTestPost(t, db, "beta/gamma", 2)

	read := BoardRead{
		ReadAt:      time.Unix(1719000000, 0).UTC(),
		ReaderRole:  "worker",
		ReaderID:    "worker-1",
		ReaderLabel: "w-alpha",
		TaskID:      "task-gone",
		Repo:        "acme/alpha",
		Issue:       1,
		TargetRepo:  "beta/gamma",
		TargetIssue: 2,
		Query:       "retry  stalled",
		PostIDs:     []int64{second, cross, alpha},
	}
	if err := db.InsertBoardRead(ctx, read); err != nil {
		t.Fatalf("insert board read: %v", err)
	}
	if err := db.InsertBoardRead(ctx, read); err != nil {
		t.Fatalf("insert duplicate board read: %v", err)
	}
	empty := read
	empty.ReadAt = time.Unix(1719000100, 0).UTC()
	empty.ReaderRole = "reviewer"
	empty.ReaderID = "reviewer-1"
	empty.ReaderLabel = ""
	empty.TargetRepo = "acme/alpha"
	empty.TargetIssue = 0
	empty.Query = ""
	empty.PostIDs = nil
	for range 2 {
		if err := db.InsertBoardRead(ctx, empty); err != nil {
			t.Fatalf("insert empty board read: %v", err)
		}
	}

	workerPosts := readerBoardReadPostIDs(t, db, "worker", "worker-1")
	if want := []int64{second, cross, alpha, second, cross, alpha}; !reflect.DeepEqual(workerPosts, want) {
		t.Fatalf("reader lookup = %v, want %v", workerPosts, want)
	}
	var emptyReads, emptyLinks int
	if err := db.db.QueryRowContext(ctx, `SELECT count(*),count(post_id) FROM board_reads LEFT JOIN board_read_posts ON read_id=id WHERE reader_role=? AND reader_id=?`, "reviewer", "reviewer-1").Scan(&emptyReads, &emptyLinks); err != nil || emptyReads != 2 || emptyLinks != 0 {
		t.Fatalf("empty reads stored = %d rows, %d links (%v), want 2 rows and 0 links", emptyReads, emptyLinks, err)
	}

	snapshot := read
	snapshot.PostIDs = nil
	gotReads := boardReadsForPost(t, db, cross)
	if want := []BoardRead{snapshot, snapshot}; !reflect.DeepEqual(gotReads, want) {
		t.Fatalf("post %d readers = %+v, want duplicated snapshot %+v", cross, gotReads, want)
	}
}

func TestInsertBoardReadRollsBackWhenPostWriteFails(t *testing.T) {
	db := openTestStore(t, 25)
	ctx := t.Context()
	kept := boardTestPost(t, db, "acme/alpha", 1)
	if _, err := db.db.ExecContext(ctx, `CREATE TRIGGER board_read_posts_block BEFORE INSERT ON board_read_posts
		WHEN NEW.post_id=404 BEGIN SELECT RAISE(ABORT,'post write blocked'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}
	blocked := BoardRead{
		ReadAt:      time.Unix(1719000500, 0).UTC(),
		ReaderRole:  "lead",
		ReaderID:    "lead-1",
		TaskID:      "t-blocked",
		Repo:        "acme/alpha",
		Issue:       1,
		TargetRepo:  "acme/alpha",
		TargetIssue: 2,
		Query:       "status",
		PostIDs:     []int64{kept, 404, kept},
	}
	if err := db.InsertBoardRead(ctx, blocked); err == nil {
		t.Fatal("insert board read with blocked post write: want error")
	}
	var readRows, postRows int
	if err := db.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM board_reads),(SELECT count(*) FROM board_read_posts)`).Scan(&readRows, &postRows); err != nil || readRows != 0 || postRows != 0 {
		t.Fatalf("rollback left board_reads=%d board_read_posts=%d (%v), want 0 and 0", readRows, postRows, err)
	}
	allowed := blocked
	allowed.PostIDs = []int64{kept}
	if err := db.InsertBoardRead(ctx, allowed); err != nil {
		t.Fatalf("insert board read without blocked post: %v", err)
	}
	var keptReads, keptPosts int
	if err := db.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM board_reads),(SELECT count(*) FROM board_read_posts)`).Scan(&keptReads, &keptPosts); err != nil || keptReads != 1 || keptPosts != 1 {
		t.Fatalf("kept rows: board_reads=%d board_read_posts=%d (%v), want 1 and 1", keptReads, keptPosts, err)
	}
}

func TestMigrateBoardQuotesFromV33(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	database, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	source := boardTestPost(t, database, "acme/widget", 7)
	if _, err := database.db.Exec("DROP TABLE IF EXISTS board_quotes; PRAGMA user_version=33"); err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	post, err := database.InsertBoardPostWithQuotes(ctx, BoardPost{Repo: "acme/widget", Body: "new"}, []int64{source}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	database, err = Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	quotes, err := database.BoardQuotes(ctx, []int64{source, post.ID})
	if err != nil || len(quotes) != 1 || len(quotes[post.ID]) != 1 || quotes[post.ID][0].ID != source || quotes[post.ID][0].Excerpt != "board read fixture" {
		t.Fatalf("quotes after restart: %+v, %v", quotes, err)
	}
}

func TestMigrateBoardReadsFromV28KeepsLegacyPosts(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.sqlite")
	db, err := Open(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	legacy, err := open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Change(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`DROP TABLE board_read_posts;
			DROP TABLE board_reads;
			PRAGMA user_version=28;`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO board_posts(body,repo,issue,task_id,author_role,author_id,author_label,published_at)
			VALUES ('legacy body','acme/widget',7,'t-1','worker','w-legacy','w-label',1234)`)
		return err
	}); err != nil {
		_ = legacy.Close()
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	db, err = Open(path, 100)
	if err != nil {
		t.Fatalf("migrate v28 database: %v", err)
	}
	defer db.Close()
	var version int
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("reopened version = %d, %v; want %d", version, err, schemaVersion)
	}
	var postBody string
	if err := db.db.QueryRowContext(ctx, `SELECT body FROM board_posts WHERE id=1`).Scan(&postBody); err != nil || postBody != "legacy body" {
		t.Fatalf("legacy post = %q, %v", postBody, err)
	}
	var readRows, postLinks int
	if err := db.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM board_reads),(SELECT count(*) FROM board_read_posts)`).Scan(&readRows, &postLinks); err != nil || readRows != 0 || postLinks != 0 {
		t.Fatalf("backfilled rows: board_reads=%d board_read_posts=%d (%v), want 0 and 0", readRows, postLinks, err)
	}
	migrated := BoardRead{
		ReadAt:     time.Unix(1719000400, 0).UTC(),
		ReaderRole: "lead",
		ReaderID:   "lead-9",
		TaskID:     "t-migrated",
		Repo:       "acme/widget",
		Issue:      7,
		TargetRepo: "acme/widget",
		Query:      "legacy",
		PostIDs:    []int64{1},
	}
	if err := db.InsertBoardRead(ctx, migrated); err != nil {
		t.Fatalf("insert read into migrated database: %v", err)
	}
}

func boardTestPost(t *testing.T, db *Store, repo string, issue int) int64 {
	t.Helper()
	post, err := db.InsertBoardPost(t.Context(), BoardPost{
		Body:       "board read fixture",
		Repo:       repo,
		Issue:      issue,
		TaskID:     "t-board",
		AuthorRole: "worker",
		AuthorID:   "worker-0",
	})
	if err != nil {
		t.Fatalf("insert board post: %v", err)
	}
	return post.ID
}

func readerBoardReadPostIDs(t *testing.T, db *Store, readerRole, readerID string) []int64 {
	t.Helper()
	rows, err := db.db.QueryContext(t.Context(), `SELECT board_read_posts.post_id FROM board_reads
		JOIN board_read_posts ON board_read_posts.read_id=board_reads.id
		WHERE reader_role=? AND reader_id=? ORDER BY read_at,id,position`, readerRole, readerID)
	if err != nil {
		t.Fatalf("reader lookup: %v", err)
	}
	defer rows.Close()
	postIDs := make([]int64, 0)
	for rows.Next() {
		var postID int64
		if err := rows.Scan(&postID); err != nil {
			t.Fatalf("scan reader lookup: %v", err)
		}
		postIDs = append(postIDs, postID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("reader lookup rows: %v", err)
	}
	return postIDs
}

func boardReadsForPost(t *testing.T, db *Store, postID int64) []BoardRead {
	t.Helper()
	rows, err := db.db.QueryContext(t.Context(), `SELECT read_at,reader_role,reader_id,reader_label,task_id,repo,issue,target_repo,target_issue,query
		FROM board_reads JOIN board_read_posts ON board_read_posts.read_id=board_reads.id
		WHERE post_id=? ORDER BY read_at,id`, postID)
	if err != nil {
		t.Fatalf("post lookup: %v", err)
	}
	defer rows.Close()
	reads := make([]BoardRead, 0)
	for rows.Next() {
		var read BoardRead
		var readAt int64
		if err := rows.Scan(&readAt, &read.ReaderRole, &read.ReaderID, &read.ReaderLabel, &read.TaskID, &read.Repo, &read.Issue, &read.TargetRepo, &read.TargetIssue, &read.Query); err != nil {
			t.Fatalf("scan post lookup: %v", err)
		}
		read.ReadAt = time.Unix(0, readAt).UTC()
		reads = append(reads, read)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("post lookup rows: %v", err)
	}
	return reads
}
