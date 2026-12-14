package store

// Observation tests (issue #484). They seed temp SQLite databases through the
// real write paths, run the read models, and verify the acceptance scenario:
// mixed batches and repeats, distinct reader counts, pair isolation with
// original order, cross-project and forbidden endpoints, old roles and same
// labels, trusted Worker identity and profiles, empty reads and self quotes,
// explicit versus inferred quotes, stable order/cursors and totals, the
// inclusive edges cutoff, SQLite failure phases, and that observing leaves
// all four board tables untouched.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	obsRepoX = "acme/x"
	obsRepoY = "acme/y"
	obsRepoZ = "acme/z"
	obsBody  = "observe fixture body"
)

func observeVisible() []string {
	return []string{obsRepoX, obsRepoY}
}

func observeTestTask(t *testing.T, db *Store, taskID, repo string, issue int) {
	t.Helper()
	if _, err := db.db.ExecContext(t.Context(), `INSERT INTO tasks(id,issue_key,repo,issue_number,title,state,created_at,updated_at)
		VALUES (?,?,?,?,?,'queued',0,0)`, taskID, fmt.Sprintf("%s#%d", repo, issue), repo, issue, "observation fixture"); err != nil {
		t.Fatalf("seed task %s: %v", taskID, err)
	}
}

func observeTestActor(t *testing.T, db *Store, taskID, actorID, role, label, identity string) {
	t.Helper()
	observeTestActorState(t, db, taskID, actorID, role, label, identity, "running")
}

// observeTestActorState seeds an actor row; closed state models a past
// dispatch of the same trusted Worker identity, which the one-open-worker
// assignment index requires for identity merges.
func observeTestActorState(t *testing.T, db *Store, taskID, actorID, role, label, identity, state string) {
	t.Helper()
	if _, err := db.db.ExecContext(t.Context(), `INSERT INTO task_actors(task_id,id,role,label,backend,state,created_at,updated_at,worker_identity)
		VALUES (?,?,?,?,?, ?,0,0,?)`, taskID, actorID, role, label, "test", state, identity); err != nil {
		t.Fatalf("seed actor %s: %v", actorID, err)
	}
}

func observeTestProfile(t *testing.T, db *Store, identity, name string) {
	t.Helper()
	if _, err := db.db.ExecContext(t.Context(), `INSERT INTO worker_profiles(identity,name,intro) VALUES (?,?, 'fixture')`, identity, name); err != nil {
		t.Fatalf("seed profile %s: %v", identity, err)
	}
}

func observePost(t *testing.T, db *Store, repo string, issue int, taskID, role, actorID, label, body string, quotes ...int64) int64 {
	t.Helper()
	post, err := db.InsertBoardPostWithQuotes(t.Context(), BoardPost{
		Body: body, Repo: repo, Issue: issue, TaskID: taskID, AuthorRole: role, AuthorID: actorID, AuthorLabel: label,
	}, quotes, func(string) bool { return true })
	if err != nil {
		t.Fatalf("seed post in %s: %v", repo, err)
	}
	return post.ID
}

func observeSetPostTime(t *testing.T, db *Store, postID int64, at time.Time) {
	t.Helper()
	if _, err := db.db.ExecContext(t.Context(), `UPDATE board_posts SET published_at=? WHERE id=?`, ns(at), postID); err != nil {
		t.Fatalf("set post time: %v", err)
	}
}

func observeRead(t *testing.T, db *Store, at time.Time, role, readerID, label, taskID, origin string, issue, targetIssue int, postIDs ...int64) int64 {
	t.Helper()
	read := BoardRead{
		ReadAt: at, ReaderRole: role, ReaderID: readerID, ReaderLabel: label, TaskID: taskID,
		Repo: origin, Issue: issue, TargetRepo: obsRepoY, TargetIssue: targetIssue, PostIDs: postIDs,
	}
	if origin == obsRepoY {
		read.TargetRepo = obsRepoY
	}
	if err := db.InsertBoardRead(t.Context(), read); err != nil {
		t.Fatalf("seed read: %v", err)
	}
	return readID(t, db, at, readerID)
}

func readID(t *testing.T, db *Store, at time.Time, readerID string) int64 {
	t.Helper()
	var id int64
	if err := db.db.QueryRowContext(t.Context(), `SELECT id FROM board_reads WHERE reader_id=? AND read_at=?`, readerID, ns(at)).Scan(&id); err != nil {
		t.Fatalf("read id: %v", err)
	}
	return id
}

func observeBoardCounts(t *testing.T, db *Store) [4]int64 {
	t.Helper()
	var counts [4]int64
	tables := []string{"board_posts", "board_reads", "board_read_posts", "board_quotes"}
	for i, table := range tables {
		if err := db.db.QueryRowContext(t.Context(), fmt.Sprintf(`SELECT count(*) FROM %s`, table)).Scan(&counts[i]); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
	}
	return counts
}

func agentIDs(events []BoardObserveEvent, kind string) []string {
	ids := make([]string, 0, len(events))
	for _, event := range events {
		if kind == "" || event.Kind == kind {
			ids = append(ids, event.Actor.ID)
		}
	}
	return ids
}

func refIDs(refs []BoardObservePostRef) []int64 {
	ids := make([]int64, 0, len(refs))
	for _, ref := range refs {
		ids = append(ids, ref.ID)
	}
	return ids
}

func equalInts(t *testing.T, what string, got, want []int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}

// scenario seeds the acceptance case: B posts two, C posts one in acme/y;
// A (worker identity W-AAA, reading from acme/x) receives B's two and C's
// one in one batch, then B's first post again, then an empty page; A then
// quotes B's first post explicitly and also posts and self-quotes without
// any read in between.
type observeScenario struct {
	db                   *Store
	scope                BoardObserveScope
	b1, b2, c1           int64
	read1, read2, readE  int64
	quotePost, plainPost int64
	selfPost             int64
	agentA, agentB       string
	agentC               string
}

func observeSeedScenario(t *testing.T) *observeScenario {
	t.Helper()
	db := openTestStore(t, 25)
	ctx := t.Context()
	observeTestTask(t, db, "t-obs-a", obsRepoX, 1)
	observeTestTask(t, db, "t-obs-b", obsRepoY, 1)
	observeTestTask(t, db, "t-obs-c", obsRepoY, 2)
	observeTestActor(t, db, "t-obs-a", "a-actor-1", "worker", "board-observation-store", "W-AAA")
	observeTestActor(t, db, "t-obs-b", "b-actor-1", "worker", "board-posts-b", "W-BBB")
	observeTestProfile(t, db, "W-AAA", "Alpha Worker")
	observeTestProfile(t, db, "W-BBB", "Beta Worker")
	// C is a legacy worker: no task_actors row, so no mergeable identity.
	base := time.Unix(1719000000, 0).UTC()
	step := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }

	b1 := observePost(t, db, obsRepoY, 1, "t-obs-b", "worker", "b-actor-1", "board-posts-b", "beta one")
	b2 := observePost(t, db, obsRepoY, 1, "t-obs-b", "worker", "b-actor-1", "board-posts-b", "beta two")
	c1 := observePost(t, db, obsRepoY, 2, "t-obs-c", "worker", "c-actor-legacy", "gamma-label", "gamma one")
	observeSetPostTime(t, db, b1, step(0))
	observeSetPostTime(t, db, b2, step(1))
	observeSetPostTime(t, db, c1, step(2))

	read1 := observeRead(t, db, step(10), "worker", "a-actor-1", "board-observation-store", "t-obs-a", obsRepoX, 1, 1, b1, b2, c1)
	read2 := observeRead(t, db, step(11), "worker", "a-actor-1", "board-observation-store", "t-obs-a", obsRepoX, 1, 1, b1)
	readE := observeRead(t, db, step(12), "worker", "a-actor-1", "board-observation-store", "t-obs-a", obsRepoX, 1, 0)

	quotePost := observePost(t, db, obsRepoX, 1, "t-obs-a", "worker", "a-actor-1", "board-observation-store", "alpha replies quoting", b1)
	observeSetPostTime(t, db, quotePost, step(20))
	plainPost := observePost(t, db, obsRepoX, 1, "t-obs-a", "worker", "a-actor-1", "board-observation-store", "alpha saw beta but did not quote")
	observeSetPostTime(t, db, plainPost, step(21))
	selfPost := observePost(t, db, obsRepoX, 1, "t-obs-a", "worker", "a-actor-1", "board-observation-store", "alpha quotes itself", quotePost)
	observeSetPostTime(t, db, selfPost, step(22))

	if err := ctx.Err(); err != nil {
		t.Fatal(err)
	}
	return &observeScenario{
		db: db, scope: BoardObserveScope{Visible: observeVisible()},
		b1: b1, b2: b2, c1: c1,
		read1: read1, read2: read2, readE: readE,
		quotePost: quotePost, plainPost: plainPost, selfPost: selfPost,
		agentA: "worker:W-AAA", agentB: "worker:W-BBB",
		agentC: "worker:t-obs-c:c-actor-legacy",
	}
}

// TestBoardObserveMixedBatchAndRepeat covers the acceptance scenario: A's
// batch with B's two posts and C's one, the repeat of B's first post, the
// exact edge counters, the distinct-reader count on B's side, pair isolation
// with original order, and explicit versus inferred quotes.
func TestBoardObserveMixedBatchAndRepeat(t *testing.T) {
	s := observeSeedScenario(t)
	ctx := t.Context()

	edges, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA})
	if err != nil {
		t.Fatalf("edges: %v", err)
	}
	if len(edges.Items) != 2 || edges.Total != 2 {
		t.Fatalf("A edges = %+v (total %d), want exactly A->B and A->C", edges.Items, edges.Total)
	}
	byTo := map[string]BoardObserveEdge{}
	for _, edge := range edges.Items {
		if edge.From.ID != s.agentA {
			t.Fatalf("edge from = %s, want reader A", edge.From.ID)
		}
		byTo[edge.To.ID] = edge
	}
	ab := byTo[s.agentB]
	if ab.Reads != 2 || ab.DistinctPosts != 2 || ab.ReturnedPosts != 3 || ab.Quotes != 1 {
		t.Fatalf("A->B edge = %+v, want reads 2 distinct 2 returned 3 quotes 1", ab)
	}
	ac := byTo[s.agentC]
	if ac.Reads != 1 || ac.DistinctPosts != 1 || ac.ReturnedPosts != 1 || ac.Quotes != 0 {
		t.Fatalf("A->C edge = %+v, want reads 1 distinct 1 returned 1 quotes 0", ac)
	}
	// The explicit quote forms the only A->B quote link; the plain follow-up
	// post after reading B is never inferred into a quote.
	quoteOnly, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Kind: "quote"})
	if err != nil || len(quoteOnly.Items) != 1 || quoteOnly.Items[0].Quotes != 1 || quoteOnly.Items[0].Reads != 0 {
		t.Fatalf("quote edges = %+v (%v), want only the explicit A->B quote", quoteOnly.Items, err)
	}

	// A's own reads keep every returned post in original order; the empty
	// read stays an event with no posts.
	reads, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Kind: "read", Sort: "asc"})
	if err != nil {
		t.Fatalf("A read events: %v", err)
	}
	if reads.Total != 3 || len(reads.Items) != 3 {
		t.Fatalf("A reads total %d items %d, want 3 (batch, repeat, empty)", reads.Total, len(reads.Items))
	}
	equalInts(t, "batch order", refIDs(reads.Items[0].ReturnedPosts), []int64{s.b1, s.b2, s.c1})
	equalInts(t, "repeat order", refIDs(reads.Items[1].ReturnedPosts), []int64{s.b1})
	if len(reads.Items[2].ReturnedPosts) != 0 {
		t.Fatalf("empty read returned %+v, want []", reads.Items[2].ReturnedPosts)
	}
	if reads.Items[2].ReadID != s.readE || reads.Items[0].ReadID != s.read1 {
		t.Fatalf("read ids = %d,%d want %d,%d", reads.Items[0].ReadID, reads.Items[2].ReadID, s.read1, s.readE)
	}

	// Pair isolation: only B's posts stay, in original position order.
	pairReads, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Kind: "read", Sort: "asc"})
	if err != nil {
		t.Fatalf("pair reads: %v", err)
	}
	if pairReads.Total != 2 || len(pairReads.Items) != 2 {
		t.Fatalf("pair read events = %d (total %d), want 2", len(pairReads.Items), pairReads.Total)
	}
	equalInts(t, "pair batch order", refIDs(pairReads.Items[0].ReturnedPosts), []int64{s.b1, s.b2})
	equalInts(t, "pair repeat order", refIDs(pairReads.Items[1].ReturnedPosts), []int64{s.b1})

	// Pair context: both people's posts plus genuine direct reads/quotes,
	// never C.
	pair, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Sort: "asc"})
	if err != nil {
		t.Fatalf("pair events: %v", err)
	}
	if pair.Total != 8 || len(pair.Items) != 8 {
		t.Fatalf("pair events total %d items %d, want 8 (2 B posts, 3 A posts, 2 reads, 1 quote)", pair.Total, len(pair.Items))
	}
	for _, event := range pair.Items {
		switch event.Kind {
		case "post":
			if event.Actor.ID != s.agentA && event.Actor.ID != s.agentB {
				t.Fatalf("pair post by %s leaked a third party", event.Actor.ID)
			}
		case "read":
			if event.Actor.ID != s.agentA {
				t.Fatalf("pair read by %s leaked a third party", event.Actor.ID)
			}
		case "quote":
			if event.Target == nil || event.Target.Author.ID != s.agentB && event.Target.Author.ID != s.agentA {
				t.Fatalf("pair quote target %+v outside the pair", event.Target)
			}
		}
	}
	own, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Direction: "own", Sort: "asc"})
	if err != nil || own.Total != 6 {
		t.Fatalf("pair own total %d (%v), want 6", own.Total, err)
	}
	incoming, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Direction: "incoming", Sort: "asc"})
	if err != nil || incoming.Total != 2 {
		t.Fatalf("pair incoming total %d (%v), want 2 (B's context posts)", incoming.Total, err)
	}
	for _, event := range incoming.Items {
		if event.Actor.ID != s.agentB {
			t.Fatalf("incoming event actor %s, want B", event.Actor.ID)
		}
	}

	// B's side: one distinct reader, two read events against its posts.
	bIncoming, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentB, Direction: "incoming", Kind: "read", Sort: "asc"})
	if err != nil {
		t.Fatalf("B incoming: %v", err)
	}
	if bIncoming.Total != 2 {
		t.Fatalf("B incoming reads total %d, want 2", bIncoming.Total)
	}
	readers := map[int64]int64{}
	for _, event := range bIncoming.Items {
		for _, ref := range event.ReturnedPosts {
			readers[ref.ID]++
		}
	}
	if readers[s.b1] != 2 || readers[s.b2] != 1 {
		t.Fatalf("B post reads %+v, want b1 twice and b2 once", readers)
	}
	b1Detail, err := s.db.BoardObservePost(ctx, s.scope, s.b1)
	if err != nil || b1Detail.Readers != 1 {
		t.Fatalf("b1 readers = %d (%v), want 1 distinct trusted reader", b1Detail.Readers, err)
	}

	// Agent directory counts, with the read-only agent C present.
	agentA, err := s.db.BoardObserveAgent(ctx, s.scope, s.agentA)
	if err != nil {
		t.Fatalf("agent A: %v", err)
	}
	if agentA.Posts != 3 || agentA.Reads != 3 || agentA.Quotes != 2 {
		t.Fatalf("A counts = posts %d reads %d quotes %d, want 3/3/2", agentA.Posts, agentA.Reads, agentA.Quotes)
	}
	if agentA.Name != "Alpha Worker" || agentA.Repo != obsRepoX || agentA.Label != "board-observation-store" {
		t.Fatalf("A snapshot = %+v", agentA.BoardObserveAgentRef)
	}
	agents, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope})
	if err != nil || agents.Total != 3 {
		t.Fatalf("agents total %d (%v), want 3 (A, B and read-only legacy C)", agents.Total, err)
	}
	seen := map[string]bool{}
	for _, agent := range agents.Items {
		seen[agent.ID] = true
		if agent.ID == s.agentC && (agent.Posts != 1 || agent.Reads != 0) {
			t.Fatalf("read-only C counts = %+v", agent)
		}
	}
	if !seen[s.agentC] || !seen[s.agentA] || !seen[s.agentB] {
		t.Fatalf("agents = %v, want A, B and C", seen)
	}

	// The read detail returns the full original page, unscoped.
	detail, err := s.db.BoardObserveRead(ctx, s.scope, s.read1)
	if err != nil {
		t.Fatalf("read detail: %v", err)
	}
	equalInts(t, "detail order", refIDs(detail.ReturnedPosts), []int64{s.b1, s.b2, s.c1})
	if _, err := s.db.BoardObserveRead(ctx, s.scope, 404); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing read = %v, want ErrNotFound", err)
	}

	// Direction-filtered contacts traverse each side independently.
	out, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Limit: 1})
	if err != nil || len(out.Items) != 1 || out.Total != 2 || out.NextCursor == "" {
		t.Fatalf("out edges = %d items total %d cursor %q (%v)", len(out.Items), out.Total, out.NextCursor, err)
	}
	in, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentB, Direction: "in"})
	if err != nil || in.Total != 1 || in.Items[0].From.ID != s.agentA || in.Items[0].To.ID != s.agentB {
		t.Fatalf("in edges = %+v (%v), want the single A->B edge", in.Items, err)
	}
}

func TestBoardObserveIdentityMergeProfileAndLegacyRoles(t *testing.T) {
	db := openTestStore(t, 25)
	scope := BoardObserveScope{Visible: observeVisible()}
	observeTestTask(t, db, "t-m1", obsRepoX, 1)
	observeTestTask(t, db, "t-m2", obsRepoX, 2)
	observeTestTask(t, db, "t-legacy", obsRepoX, 3)
	// Two dispatches of the same trusted Worker identity; the earlier one
	// is closed, as the one-open-assignment index requires.
	observeTestActorState(t, db, "t-m1", "m-actor-1", "worker", "first-label", "W-MERGE", "closed")
	observeTestActor(t, db, "t-m2", "m-actor-2", "worker", "second-label", "W-MERGE")
	observeTestProfile(t, db, "W-MERGE", "Merge Worker")
	// Old roles with the same label stay distinct, and a label never merges.
	observeTestActor(t, db, "t-legacy", "lead-shared", "lead", "shared-label", "")

	base := time.Unix(1719001000, 0).UTC()
	p1 := observePost(t, db, obsRepoX, 1, "t-m1", "worker", "m-actor-1", "first-label", "merge post one")
	observeSetPostTime(t, db, p1, base)
	p2 := observePost(t, db, obsRepoX, 2, "t-m2", "worker", "m-actor-2", "second-label", "merge post two")
	observeSetPostTime(t, db, p2, base.Add(time.Second))
	shared1 := observePost(t, db, obsRepoX, 3, "t-legacy", "worker", "legacy-1", "shared-label", "legacy worker one")
	observeSetPostTime(t, db, shared1, base.Add(2*time.Second))
	shared2 := observePost(t, db, obsRepoX, 3, "t-legacy", "worker", "legacy-2", "shared-label", "legacy worker two")
	observeSetPostTime(t, db, shared2, base.Add(3*time.Second))
	shared3 := observePost(t, db, obsRepoX, 3, "t-legacy", "reviewer", "77", "shared-label", "reviewer run")
	observeSetPostTime(t, db, shared3, base.Add(4*time.Second))
	shared4 := observePost(t, db, obsRepoX, 3, "t-legacy", "lead", "lead-shared", "shared-label", "lead post")
	observeSetPostTime(t, db, shared4, base.Add(5*time.Second))

	agents, err := db.BoardObserveAgents(t.Context(), BoardObserveAgentQuery{Scope: scope})
	if err != nil {
		t.Fatalf("agents: %v", err)
	}
	want := map[string]BoardObserveAgent{}
	for _, agent := range agents.Items {
		want[agent.ID] = agent
	}
	if len(agents.Items) != 5 {
		t.Fatalf("agents = %d distinct IDs, want 5 (merged worker, two legacy workers, reviewer run, lead)", len(agents.Items))
	}
	merged := want["worker:W-MERGE"]
	if merged.Name != "Merge Worker" {
		t.Fatalf("merged name = %q, want the verified profile name", merged.Name)
	}
	if merged.Posts != 2 {
		t.Fatalf("merged posts = %d, want both dispatches merged", merged.Posts)
	}
	if merged.Label != "second-label" || merged.TaskID != "t-m2" {
		t.Fatalf("merged snapshot = %+v, want the latest dispatch label", merged.BoardObserveAgentRef)
	}
	if _, ok := want["worker:t-legacy:legacy-1"]; !ok {
		t.Fatalf("legacy worker one missing: %v", want)
	}
	if _, ok := want["worker:t-legacy:legacy-2"]; !ok {
		t.Fatalf("legacy worker two missing: %v", want)
	}
	if _, ok := want["reviewer:t-legacy:77"]; !ok {
		t.Fatalf("reviewer run identity missing: %v", want)
	}
	if _, ok := want["lead:t-legacy:lead-shared"]; !ok {
		t.Fatalf("lead identity missing: %v", want)
	}

	// Reader counts are distinct trusted identities, not raw reader rows:
	// both dispatches of W-MERGE read the same post, counting as one reader.
	bPost := observePost(t, db, obsRepoY, 1, "t-m2", "worker", "m-actor-2", "second-label", "read target")
	observeRead(t, db, base.Add(6*time.Second), "worker", "m-actor-1", "first-label", "t-m1", obsRepoX, 1, 1, bPost)
	observeRead(t, db, base.Add(7*time.Second), "worker", "m-actor-2", "second-label", "t-m2", obsRepoX, 2, 1, bPost)
	detail, err := db.BoardObservePost(t.Context(), scope, bPost)
	if err != nil || detail.Readers != 1 {
		t.Fatalf("distinct readers = %d (%v), want 1 merged identity", detail.Readers, err)
	}
	// Historical labels stay on their own event rows.
	events, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Agent: "worker:W-MERGE", Kind: "read", Sort: "asc"})
	if err != nil || len(events.Items) != 2 {
		t.Fatalf("merged read events = %d (%v), want 2", len(events.Items), err)
	}
	if events.Items[0].Actor.Label != "first-label" || events.Items[1].Actor.Label != "second-label" {
		t.Fatalf("historical labels = %q, %q; want per-dispatch labels", events.Items[0].Actor.Label, events.Items[1].Actor.Label)
	}
	if events.Items[0].Actor.TaskID != "t-m1" || events.Items[1].Actor.TaskID != "t-m2" {
		t.Fatalf("historical tasks = %q, %q; want per-dispatch origins", events.Items[0].Actor.TaskID, events.Items[1].Actor.TaskID)
	}
}

func TestBoardObserveCrossProjectAndForbiddenEndpoint(t *testing.T) {
	db := openTestStore(t, 25)
	scope := BoardObserveScope{Visible: observeVisible()}
	observeTestTask(t, db, "t-x", obsRepoX, 1)
	observeTestTask(t, db, "t-y", obsRepoY, 1)
	observeTestActor(t, db, "t-x", "x-reader", "worker", "x-reader-label", "W-X")
	observeTestActor(t, db, "t-y", "y-author", "worker", "y-label", "W-Y")
	// A third author lives in a repo this daemon does not manage at all.
	base := time.Unix(1719002000, 0).UTC()
	yPost := observePost(t, db, obsRepoY, 1, "t-y", "worker", "y-author", "y-label", "visible cross-project post")
	zPost := observePost(t, db, obsRepoZ, 1, "t-y", "worker", "z-author", "z-label", "forbidden post")
	observeSetPostTime(t, db, yPost, base)
	observeSetPostTime(t, db, zPost, base)
	// One read from acme/x that returned the visible and the forbidden post.
	read := observeRead(t, db, base.Add(time.Second), "worker", "x-reader", "x-reader-label", "t-x", obsRepoX, 1, 1, yPost, zPost)
	t.Logf("cross-project read id %d", read)

	all, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Agent: "worker:W-X", Kind: "read"})
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if all.Total != 1 || len(all.Items) != 1 {
		t.Fatalf("events = %d, want the one cross-project read", all.Total)
	}
	equalInts(t, "visible links", refIDs(all.Items[0].ReturnedPosts), []int64{yPost})

	// The reader edge exists only toward the visible author; the forbidden
	// endpoint never leaks as an edge, agent or reader.
	edges, err := db.BoardObserveEdges(t.Context(), BoardObserveEdgeQuery{Scope: scope, Agent: "worker:W-X"})
	if err != nil || len(edges.Items) != 1 || edges.Items[0].To.ID != "worker:W-Y" {
		t.Fatalf("edges = %+v (%v), want only reader->visible author", edges.Items, err)
	}
	agents, err := db.BoardObserveAgents(t.Context(), BoardObserveAgentQuery{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range agents.Items {
		if strings.Contains(agent.ID, "z-author") || agent.Repo == obsRepoZ {
			t.Fatalf("forbidden author leaked as %+v", agent)
		}
	}
	if _, err := db.BoardObservePost(t.Context(), scope, zPost); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forbidden post detail = %v, want ErrNotFound", err)
	}

	// Selecting acme/y keeps the read visible through its returned post from
	// acme/y, showing only that project's posts; selecting acme/x keeps it
	// via the origin with an empty returned list; the forbidden repo selects
	// to an empty world without errors or existence leaks.
	selY := BoardObserveScope{Visible: observeVisible(), Repo: obsRepoY}
	inY, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: selY, Agent: "worker:W-X", Kind: "read"})
	if err != nil || inY.Total != 1 || len(inY.Items) != 1 {
		t.Fatalf("events in Y = %d items %d (%v), want the cross-project read", inY.Total, len(inY.Items), err)
	}
	equalInts(t, "Y-only links", refIDs(inY.Items[0].ReturnedPosts), []int64{yPost})
	selX := BoardObserveScope{Visible: observeVisible(), Repo: obsRepoX}
	inX, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: selX, Agent: "worker:W-X", Kind: "read"})
	if err != nil || inX.Total != 1 {
		t.Fatalf("events in X (%v), want the read by origin", err)
	}
	if len(inX.Items[0].ReturnedPosts) != 0 {
		t.Fatalf("returned posts in X scope = %+v, want none from acme/y", inX.Items[0].ReturnedPosts)
	}
	forbidden := BoardObserveScope{Visible: observeVisible(), Repo: obsRepoZ}
	if projects, err := db.BoardObserveProjects(t.Context(), forbidden); err != nil || len(projects) != 0 {
		t.Fatalf("forbidden projects = %v (%v), want empty", projects, err)
	}
	if agents, err := db.BoardObserveAgents(t.Context(), BoardObserveAgentQuery{Scope: forbidden}); err != nil || agents.Total != 0 || len(agents.Items) != 0 {
		t.Fatalf("forbidden agents = %d (%v), want empty", agents.Total, err)
	}
	if posts, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: forbidden}); err != nil || posts.Total != 0 || len(posts.Items) != 0 {
		t.Fatalf("forbidden posts = %d (%v), want empty", posts.Total, err)
	}
	if _, err := db.BoardObserveRead(t.Context(), forbidden, read); !errors.Is(err, ErrNotFound) {
		t.Fatalf("forbidden read detail = %v, want ErrNotFound", err)
	}

	// A visible cross-project post still loads its detail from any selected
	// repo, and the projects list reports the allowlist spelling.
	detail, err := db.BoardObservePost(t.Context(), selX, yPost)
	if err != nil || detail.ID != yPost || detail.Body != "visible cross-project post" {
		t.Fatalf("cross-project detail = %+v (%v)", detail, err)
	}
	projects, err := db.BoardObserveProjects(t.Context(), BoardObserveScope{Visible: []string{"ACME/X", "acme/y", "other/idle"}})
	if err != nil || len(projects) != 2 || projects[0] != "ACME/X" || projects[1] != "acme/y" {
		t.Fatalf("projects = %v (%v), want allowlist spellings with activity", projects, err)
	}
}

func TestBoardObserveStableOrderCursorsAndTotals(t *testing.T) {
	db := openTestStore(t, 25)
	scope := BoardObserveScope{Visible: observeVisible()}
	observeTestTask(t, db, "t-o", obsRepoX, 1)
	observeTestActor(t, db, "t-o", "o-worker", "worker", "o-label", "W-O")
	base := time.Unix(1719003000, 0).UTC()
	// Same-instant post+quote+read triple proves the kind rank: the post,
	// then its quote, then reads.
	first := observePost(t, db, obsRepoX, 1, "t-o", "worker", "o-worker", "o-label", "ordered one")
	observeSetPostTime(t, db, first, base)
	second := observePost(t, db, obsRepoX, 1, "t-o", "worker", "o-worker", "o-label", "ordered two", first)
	observeSetPostTime(t, db, second, base)
	target := observePost(t, db, obsRepoY, 1, "t-o", "worker", "o-worker", "o-label", "ordered target")
	observeSetPostTime(t, db, target, base)
	read := observeRead(t, db, base, "worker", "o-worker", "o-label", "t-o", obsRepoX, 1, 1, first)
	t.Logf("same-instant read id %d", read)
	later := observePost(t, db, obsRepoX, 1, "t-o", "worker", "o-worker", "o-label", "ordered three")
	observeSetPostTime(t, db, later, base.Add(time.Second))

	events, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Sort: "asc", Limit: 2})
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if events.Total != 6 {
		t.Fatalf("total = %d, want 6 events (4 posts, 1 quote, 1 read)", events.Total)
	}
	if events.Items[0].Kind != "post" || events.Items[1].Kind != "post" {
		t.Fatalf("same-instant order starts = %s,%s; want posts first", events.Items[0].Kind, events.Items[1].Kind)
	}
	full, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Sort: "asc"})
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]string, 0, len(full.Items))
	for _, event := range full.Items {
		kinds = append(kinds, event.Kind)
	}
	want := []string{"post", "post", "post", "quote", "read", "post"}
	if strings.Join(kinds, ",") != strings.Join(want, ",") {
		t.Fatalf("full order kinds = %v, want %v", kinds, want)
	}
	// Cursor paging is deterministic: repeating the same cursor repeats the
	// page, and walking forward reconstructs exactly the full order.
	var walked []BoardObserveEvent
	cursor := ""
	pages := 0
	for {
		page, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Sort: "asc", Limit: 2, Cursor: cursor})
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		if pages > 0 {
			repeat, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Sort: "asc", Limit: 2, Cursor: cursor})
			if err != nil {
				t.Fatal(err)
			}
			if len(repeat.Items) != len(page.Items) || (len(page.Items) > 0 && repeat.Items[0].EventKey != page.Items[0].EventKey) {
				t.Fatalf("cursor %q not deterministic", cursor)
			}
		}
		walked = append(walked, page.Items...)
		pages++
		if page.NextCursor == "" {
			if page.Total != 6 {
				t.Fatalf("paged total = %d, want 6 on every page", page.Total)
			}
			break
		}
		cursor = page.NextCursor
		if pages > 10 {
			t.Fatal("cursor paging did not terminate")
		}
	}
	if pages != 4 || len(walked) != 6 {
		// Three full pages plus the empty terminator page.
		t.Fatalf("walked %d items over %d pages, want 6 over 4", len(walked), pages)
	}
	for i := range walked {
		if walked[i].EventKey != full.Items[i].EventKey {
			t.Fatalf("walked item %d key = %s, want %s", i, walked[i].EventKey, full.Items[i].EventKey)
		}
	}
	// Descending walks the exact reverse with its own sort-tagged cursors.
	desc, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Sort: "desc"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range desc.Items {
		if desc.Items[i].EventKey != full.Items[len(full.Items)-1-i].EventKey {
			t.Fatalf("desc item %d does not mirror asc", i)
		}
	}
	// Cross-view cursors and malformed inputs are rejected without echoes.
	if _, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Cursor: "garbage"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("garbage cursor = %v, want ErrBoardObserveInvalid", err)
	}
	agentsCursor := boardObserveEncodeCursor("ag", "name", "id")
	if _, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Cursor: agentsCursor}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("agents cursor in events = %v, want ErrBoardObserveInvalid", err)
	}
	if _, err := db.BoardObserveEdges(t.Context(), BoardObserveEdgeQuery{Scope: scope, Through: "nope"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("bad through = %v, want ErrBoardObserveInvalid", err)
	}
	if _, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Peer: "worker:x"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("peer without agent = %v, want ErrBoardObserveInvalid", err)
	}
	if _, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Sort: "sideways"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("bad sort = %v, want ErrBoardObserveInvalid", err)
	}

	// Posts paging: readers sort, previews, and totals across pages.
	long := strings.Repeat("长", boardObservePreviewRunes+5)
	longPost := observePost(t, db, obsRepoY, 2, "t-o", "worker", "o-worker", "o-label", long)
	observeSetPostTime(t, db, longPost, base.Add(2*time.Second))
	posts, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Sort: "readers", Limit: 2})
	if err != nil {
		t.Fatalf("posts: %v", err)
	}
	if posts.Total != 5 {
		t.Fatalf("posts total = %d, want 5", posts.Total)
	}
	if posts.Items[0].ID != first || posts.Items[0].Readers != 1 {
		t.Fatalf("top read post = %+v, want the read post first", posts.Items[0])
	}
	for _, post := range posts.Items {
		if post.ID == longPost && (!post.BodyTruncated || len([]rune(post.Body)) != boardObservePreviewRunes) {
			t.Fatalf("long body not bounded: truncated=%v runes=%d", post.BodyTruncated, len([]rune(post.Body)))
		}
	}
	fullPost, err := db.BoardObservePost(t.Context(), scope, longPost)
	if err != nil {
		t.Fatal(err)
	}
	if fullPost.Body != long || fullPost.BodyTruncated {
		t.Fatalf("detail body not full: truncated=%v len=%d", fullPost.BodyTruncated, len(fullPost.Body))
	}
	// Search matches body substring and whole-number issue/id lookups.
	byBody, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Search: "ordered"})
	if err != nil || byBody.Total != 4 {
		t.Fatalf("body search total = %d (%v), want 4", byBody.Total, err)
	}
	byIssue, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Search: "1"})
	if err != nil || byIssue.Total != 4 {
		t.Fatalf("issue/id search total = %d (%v), want posts with issue or id 1", byIssue.Total, err)
	}

	// Every list view walks its own cursor stably: posts newest-first,
	// agents by name, edges by directed pair.
	walkPosts, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Sort: "newest", Limit: 2})
	if err != nil || walkPosts.Total != 5 {
		t.Fatalf("newest posts total = %d (%v), want 5", walkPosts.Total, err)
	}
	postCursor := walkPosts.NextCursor
	postsPage2, err := db.BoardObservePosts(t.Context(), BoardObservePostQuery{Scope: scope, Sort: "newest", Limit: 2, Cursor: postCursor})
	if err != nil || len(postsPage2.Items) != 2 {
		t.Fatalf("posts page 2 = %d items (%v), want 2", len(postsPage2.Items), err)
	}
	if postsPage2.Items[0].PublishedAt.UnixNano() >= walkPosts.Items[1].PublishedAt.UnixNano() {
		t.Fatalf("posts page 2 not strictly newer-bounded: %d after %d",
			postsPage2.Items[0].PublishedAt.UnixNano(), walkPosts.Items[1].PublishedAt.UnixNano())
	}
	if _, err := db.BoardObserveAgents(t.Context(), BoardObserveAgentQuery{Scope: scope, Cursor: postCursor}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("posts cursor in agents = %v, want ErrBoardObserveInvalid", err)
	}
	agentPages, err := db.BoardObserveAgents(t.Context(), BoardObserveAgentQuery{Scope: scope, Limit: 2})
	if err != nil || agentPages.Total != 1 || len(agentPages.Items) != 1 || agentPages.NextCursor != "" {
		t.Fatalf("agents page = %+v (%v), want the single worker without a cursor", agentPages, err)
	}
}

func TestBoardObserveEdgeCutoffInclusivePrefix(t *testing.T) {
	db := openTestStore(t, 25)
	scope := BoardObserveScope{Visible: observeVisible()}
	observeTestTask(t, db, "t-c", obsRepoX, 1)
	observeTestTask(t, db, "t-cy", obsRepoY, 1)
	observeTestActor(t, db, "t-c", "c-reader", "worker", "c-label", "W-C")
	base := time.Unix(1719004000, 0).UTC()
	post := observePost(t, db, obsRepoY, 1, "t-cy", "worker", "cy-author", "cy-label", "cutoff target")
	observeSetPostTime(t, db, post, base)
	read1 := observeRead(t, db, base.Add(time.Second), "worker", "c-reader", "c-label", "t-c", obsRepoX, 1, 1, post)
	read2 := observeRead(t, db, base.Add(2*time.Second), "worker", "c-reader", "c-label", "t-c", obsRepoX, 1, 1, post)
	t.Logf("cutoff reads %d and %d", read1, read2)
	quote := observePost(t, db, obsRepoX, 1, "t-c", "worker", "c-reader", "c-label", "quote after reads", post)
	observeSetPostTime(t, db, quote, base.Add(3*time.Second))

	events, err := db.BoardObserveEvents(t.Context(), BoardObserveEventQuery{Scope: scope, Agent: "worker:W-C", Sort: "asc"})
	if err != nil || len(events.Items) != 4 {
		t.Fatalf("events = %d items (%v), want read,read,quoting post,quote", len(events.Items), err)
	}
	read1Key, read2Key := events.Items[0].EventKey, events.Items[1].EventKey
	// The quoting post's own post event shares its instant and row ID with
	// the quote event but sorts ahead of it by kind rank.
	quotePostKey, quoteKey := events.Items[2].EventKey, events.Items[3].EventKey
	if events.Items[2].Kind != "post" || events.Items[3].Kind != "quote" {
		t.Fatalf("tail events = %s,%s; want post then quote", events.Items[2].Kind, events.Items[3].Kind)
	}
	cases := []struct {
		through                        string
		reads, returned, quotes, total int64
	}{
		{read1Key, 1, 1, 0, 1},
		{read2Key, 2, 2, 0, 1}, // cutoff equality: the boundary read is in the prefix
		{quotePostKey, 2, 2, 0, 1},
		{quoteKey, 2, 2, 1, 1},
	}
	for _, tc := range cases {
		edge, err := db.BoardObserveEdges(t.Context(), BoardObserveEdgeQuery{Scope: scope, Agent: "worker:W-C", Through: tc.through})
		if err != nil {
			t.Fatalf("edges through %s: %v", tc.through, err)
		}
		if edge.Total != tc.total || len(edge.Items) != 1 {
			t.Fatalf("through %s: total %d items %d, want %d", tc.through, edge.Total, len(edge.Items), tc.total)
		}
		got := edge.Items[0]
		if got.Reads != tc.reads || got.ReturnedPosts != tc.returned || got.Quotes != tc.quotes {
			t.Fatalf("through %s: counters %+v, want reads %d returned %d quotes %d",
				tc.through, got, tc.reads, tc.returned, tc.quotes)
		}
	}
}

func TestBoardObservePostAnchoredEvents(t *testing.T) {
	db := openTestStore(t, 25)
	scope := BoardObserveScope{Visible: observeVisible()}
	observeTestTask(t, db, "t-p", obsRepoX, 1)
	observeTestTask(t, db, "t-p2", obsRepoX, 2)
	observeTestTask(t, db, "t-pb", obsRepoY, 1)
	observeTestActor(t, db, "t-p", "p-author", "worker", "p-label", "W-P")
	observeTestActorState(t, db, "t-p2", "p-author2", "worker", "p2-label", "W-P", "closed")
	observeTestActor(t, db, "t-pb", "p-reader", "worker", "pb-label", "W-PB")
	base := time.Unix(1719005000, 0).UTC()
	step := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	other := observePost(t, db, obsRepoY, 1, "t-pb", "worker", "p-reader", "pb-label", "other post")
	observeSetPostTime(t, db, other, step(0))
	// The author's own session reads before posting (same task and actor).
	observeRead(t, db, step(1), "worker", "p-author", "p-label", "t-p", obsRepoX, 1, 1, other)
	observeRead(t, db, step(2), "worker", "p-author", "p-label", "t-p", obsRepoX, 1, 0)
	// The same merged identity reading from a different dispatch is a
	// different session and never counts as the author's prior read.
	observeRead(t, db, step(3), "worker", "p-author2", "p2-label", "t-p2", obsRepoX, 2, 1, other)
	post := observePost(t, db, obsRepoX, 1, "t-p", "worker", "p-author", "p-label", "anchored post")
	observeSetPostTime(t, db, post, step(4))
	// Actual later reads that included this post: the author itself and B.
	observeRead(t, db, step(5), "worker", "p-author", "p-label", "t-p", obsRepoX, 1, 1, other, post)
	observeRead(t, db, step(6), "worker", "p-reader", "pb-label", "t-pb", obsRepoY, 1, 1, post)
	// Explicit quotes: incoming from B, self-quote from the author.
	bQuote := observePost(t, db, obsRepoY, 1, "t-pb", "worker", "p-reader", "pb-label", "B quotes the anchor", post)
	observeSetPostTime(t, db, bQuote, step(7))
	selfQuote := observePost(t, db, obsRepoX, 1, "t-p", "worker", "p-author", "p-label", "author quotes itself", post)
	observeSetPostTime(t, db, selfQuote, step(8))

	before, err := db.BoardObservePostEvents(t.Context(), BoardObservePostEventQuery{Scope: scope, PostID: post, Kind: "before", Sort: "asc"})
	if err != nil {
		t.Fatalf("before: %v", err)
	}
	if before.Total != 2 || len(before.Items) != 2 {
		t.Fatalf("before total %d items %d, want the two same-session reads", before.Total, len(before.Items))
	}
	if got := agentIDs(before.Items, ""); len(got) != 2 || got[0] != "worker:W-P" || got[1] != "worker:W-P" {
		t.Fatalf("before actors = %v, want the author's session twice", got)
	}

	readers, err := db.BoardObservePostEvents(t.Context(), BoardObservePostEventQuery{Scope: scope, PostID: post, Kind: "readers", Sort: "asc"})
	if err != nil {
		t.Fatalf("readers: %v", err)
	}
	if readers.Total != 2 || len(readers.Items) != 2 {
		t.Fatalf("readers total %d, want author and B reads", readers.Total)
	}
	if got := agentIDs(readers.Items, ""); got[0] != "worker:W-P" || got[1] != "worker:W-PB" {
		t.Fatalf("reader actors = %v, want author then B in time order", got)
	}
	equalInts(t, "reader links", refIDs(readers.Items[0].ReturnedPosts), []int64{other, post})
	equalInts(t, "B reader links", refIDs(readers.Items[1].ReturnedPosts), []int64{post})

	quotes, err := db.BoardObservePostEvents(t.Context(), BoardObservePostEventQuery{Scope: scope, PostID: post, Kind: "quotes", Sort: "asc"})
	if err != nil {
		t.Fatalf("quotes: %v", err)
	}
	if quotes.Total != 2 || len(quotes.Items) != 2 {
		t.Fatalf("quotes total %d, want incoming B quote plus self quote", quotes.Total)
	}
	if quotes.Items[0].Actor.ID != "worker:W-PB" || quotes.Items[1].Actor.ID != "worker:W-P" {
		t.Fatalf("quote actors = %v, want B then the self quote", agentIDs(quotes.Items, ""))
	}
	if quotes.Items[0].Target == nil || quotes.Items[0].Target.ID != post || quotes.Items[0].Post == nil || quotes.Items[0].Post.ID != bQuote {
		t.Fatalf("incoming quote refs = %+v", quotes.Items[0])
	}
	if quotes.Items[1].Target == nil || quotes.Items[1].Target.ID != post || quotes.Items[1].Post == nil || quotes.Items[1].Post.ID != selfQuote {
		t.Fatalf("self quote refs = %+v", quotes.Items[1])
	}
	// The self quote never becomes an interpersonal edge.
	edges, err := db.BoardObserveEdges(t.Context(), BoardObserveEdgeQuery{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	for _, edge := range edges.Items {
		if edge.From.ID == edge.To.ID {
			t.Fatalf("self edge leaked: %+v", edge)
		}
	}
	pb, err := db.BoardObservePost(t.Context(), scope, post)
	if err != nil || pb.Readers != 2 {
		t.Fatalf("anchor readers = %d (%v), want 2 distinct identities", pb.Readers, err)
	}
	if _, err := db.BoardObservePostEvents(t.Context(), BoardObservePostEventQuery{Scope: scope, PostID: 12345, Kind: "readers"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing anchor = %v, want ErrNotFound", err)
	}
}

func TestBoardObserveInvalidAndEmptyScopes(t *testing.T) {
	db := openTestStore(t, 25)
	empty := BoardObserveScope{}
	ctx := t.Context()
	if projects, err := db.BoardObserveProjects(ctx, empty); err != nil || len(projects) != 0 {
		t.Fatalf("empty projects = %v (%v)", projects, err)
	}
	if agents, err := db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: empty}); err != nil || agents.Total != 0 || len(agents.Items) != 0 {
		t.Fatalf("empty agents = %+v (%v)", agents, err)
	}
	if edges, err := db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: empty}); err != nil || edges.Total != 0 || len(edges.Items) != 0 {
		t.Fatalf("empty edges = %+v (%v)", edges, err)
	}
	if events, err := db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: empty}); err != nil || events.Total != 0 || len(events.Items) != 0 {
		t.Fatalf("empty events = %+v (%v)", events, err)
	}
	if posts, err := db.BoardObservePosts(ctx, BoardObservePostQuery{Scope: empty}); err != nil || posts.Total != 0 || len(posts.Items) != 0 {
		t.Fatalf("empty posts = %+v (%v)", posts, err)
	}
	if _, err := db.BoardObserveAgent(ctx, empty, "worker:x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty agent = %v, want ErrNotFound", err)
	}
	if _, err := db.BoardObserveRead(ctx, empty, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty read = %v, want ErrNotFound", err)
	}
	if _, err := db.BoardObservePost(ctx, empty, 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty post = %v, want ErrNotFound", err)
	}
	// A database with no board activity reports no projects.
	active := BoardObserveScope{Visible: observeVisible()}
	if projects, err := db.BoardObserveProjects(ctx, active); err != nil || len(projects) != 0 {
		t.Fatalf("quiet projects = %v (%v), want empty", projects, err)
	}
	if agents, err := db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: active}); err != nil || agents.Total != 0 {
		t.Fatalf("quiet agents = %d (%v), want zero", agents.Total, err)
	}
}

func TestBoardObserveSQLiteFailureKeepsPhaseAndSafeCause(t *testing.T) {
	db := openTestStore(t, 25)
	observeTestTask(t, db, "t-f", obsRepoX, 1)
	observeTestActor(t, db, "t-f", "f-worker", "worker", "f-label", "W-F")
	post := observePost(t, db, obsRepoX, 1, "t-f", "worker", "f-worker", "f-label", "secret body text")
	// Close only the SQL pool; the test cleanup closes the rest of the store.
	if err := db.db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	scope := BoardObserveScope{Visible: observeVisible()}
	ctx := t.Context()
	cases := []struct {
		name  string
		call  func() error
		phase string
	}{
		{"projects", func() error { _, err := db.BoardObserveProjects(ctx, scope); return err }, "board observe projects"},
		{"agents", func() error { _, err := db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: scope}); return err }, "board observe agents"},
		{"agent", func() error { _, err := db.BoardObserveAgent(ctx, scope, "worker:W-F"); return err }, "board observe agent"},
		{"edges", func() error { _, err := db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: scope}); return err }, "board observe edges"},
		{"events", func() error { _, err := db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: scope}); return err }, "board observe events"},
		{"read detail", func() error { _, err := db.BoardObserveRead(ctx, scope, 1); return err }, "board observe read"},
		{"posts", func() error { _, err := db.BoardObservePosts(ctx, BoardObservePostQuery{Scope: scope}); return err }, "board observe posts"},
		{"post detail", func() error { _, err := db.BoardObservePost(ctx, scope, post); return err }, "board observe post"},
		{"post events", func() error {
			_, err := db.BoardObservePostEvents(ctx, BoardObservePostEventQuery{Scope: scope, PostID: post, Kind: "readers"})
			return err
		}, "board observe post events"},
	}
	for _, tc := range cases {
		err := tc.call()
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("%s on closed database = %v, want a failure", tc.name, err)
		}
		message := err.Error()
		if !strings.HasPrefix(message, tc.phase+":") {
			t.Fatalf("%s failure %q misses phase prefix %q", tc.name, message, tc.phase)
		}
		if strings.Contains(message, "\n") || strings.Contains(message, "secret body") {
			t.Fatalf("%s failure %q is multiline or leaks data", tc.name, message)
		}
	}
	// Cursor validation precedes any SQL: a malformed cursor is rejected as
	// a client error even while the database is down, never replaced by a
	// database failure.
	if _, err := db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: scope, Cursor: "garbage"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("agents garbage cursor on closed database = %v, want ErrBoardObserveInvalid", err)
	}
	if _, err := db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: scope, Cursor: "garbage"}); !errors.Is(err, ErrBoardObserveInvalid) {
		t.Fatalf("edges garbage cursor on closed database = %v, want ErrBoardObserveInvalid", err)
	}
}

// TestBoardObserveFilteredCursorPagesKeepFilteredTotals covers keyset
// pagination on the agents and edges views with limit=1 across >=2 matching
// rows: the filtered full total must stay the same on the cursor page, page 2
// must return exactly the subsequent rows without overlap, the ordering must
// stay stable, and the inclusive edges cutoff must keep agreeing with the
// totals while paging.
func TestBoardObserveFilteredCursorPagesKeepFilteredTotals(t *testing.T) {
	s := observeSeedScenario(t)
	ctx := t.Context()

	// The agents and edges sections are separate subtests so a failure in
	// one never masks the other's baseline behaviour.
	t.Run("agents", func(t *testing.T) {
		// Agents: the search filter over labels matches exactly Alpha and Beta
		// (two agents), ordered by name then stable ID.
		full, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope, Search: "board-"})
		if err != nil {
			t.Fatalf("agents full: %v", err)
		}
		if full.Total != 2 || len(full.Items) != 2 || full.NextCursor != "" {
			t.Fatalf("filtered agents = total %d items %+v, want Alpha and Beta without a cursor", full.Total, full.Items)
		}
		if full.Items[0].ID != s.agentA || full.Items[1].ID != s.agentB {
			t.Fatalf("filtered agent order = %s,%s; want name order %s,%s", full.Items[0].ID, full.Items[1].ID, s.agentA, s.agentB)
		}
		page1, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope, Search: "board-", Limit: 1})
		if err != nil {
			t.Fatalf("agents page 1: %v", err)
		}
		if page1.Total != 2 || len(page1.Items) != 1 || page1.Items[0].ID != s.agentA || page1.NextCursor == "" {
			t.Fatalf("agents page 1 = total %d items %+v cursor %q, want Alpha with a cursor and the filtered total 2", page1.Total, page1.Items, page1.NextCursor)
		}
		page2, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope, Search: "board-", Limit: 1, Cursor: page1.NextCursor})
		if err != nil {
			t.Fatalf("agents page 2: %v", err)
		}
		if page2.Total != 2 {
			t.Fatalf("agents page 2 total = %d, want the same filtered total 2 (cursor must not shrink the count)", page2.Total)
		}
		if len(page2.Items) != 1 || page2.Items[0].ID != s.agentB {
			t.Fatalf("agents page 2 = items %+v, want Beta only", page2.Items)
		}
		// A full final page still carries a cursor; the empty terminator page
		// ends the walk with the same filtered total.
		if page2.NextCursor != "" {
			terminator, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope, Search: "board-", Limit: 1, Cursor: page2.NextCursor})
			if err != nil {
				t.Fatalf("agents terminator: %v", err)
			}
			if len(terminator.Items) != 0 || terminator.Total != 2 || terminator.NextCursor != "" {
				t.Fatalf("agents terminator = items %d total %d cursor %q, want an empty end page with the filtered total", len(terminator.Items), terminator.Total, terminator.NextCursor)
			}
		} else {
			t.Fatal("agents page 2 missing its terminator cursor")
		}

	})

	t.Run("edges", func(t *testing.T) {
		// Edges: scoped directional edges out of A, ordered by directed pair.
		edgeFull, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out"})
		if err != nil {
			t.Fatalf("edges full: %v", err)
		}
		if edgeFull.Total != 2 || len(edgeFull.Items) != 2 {
			t.Fatalf("scoped edges = total %d items %d, want A->B and A->C", edgeFull.Total, len(edgeFull.Items))
		}
		edgePage1, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Limit: 1})
		if err != nil {
			t.Fatalf("edges page 1: %v", err)
		}
		if edgePage1.Total != 2 || len(edgePage1.Items) != 1 || edgePage1.Items[0].To.ID != s.agentB || edgePage1.NextCursor == "" {
			t.Fatalf("edges page 1 = total %d items %+v cursor %q, want A->B with a cursor and the total 2", edgePage1.Total, edgePage1.Items, edgePage1.NextCursor)
		}
		edgePage2, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Limit: 1, Cursor: edgePage1.NextCursor})
		if err != nil {
			t.Fatalf("edges page 2: %v", err)
		}
		if edgePage2.Total != 2 {
			t.Fatalf("edges page 2 total = %d, want the same filtered total 2", edgePage2.Total)
		}
		if len(edgePage2.Items) != 1 || edgePage2.Items[0].To.ID != s.agentC || edgePage2.Items[0].From.ID != s.agentA {
			t.Fatalf("edges page 2 = items %+v, want A->C only", edgePage2.Items)
		}
		if edgePage1.Items[0].To.ID == edgePage2.Items[0].To.ID {
			t.Fatal("edge pages overlap")
		}
		// The full page 2 carries its terminator cursor; walking it yields the
		// empty end page with the same filtered total.
		if edgePage2.NextCursor != "" {
			edgeTerminator, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Limit: 1, Cursor: edgePage2.NextCursor})
			if err != nil {
				t.Fatalf("edges terminator: %v", err)
			}
			if len(edgeTerminator.Items) != 0 || edgeTerminator.Total != 2 || edgeTerminator.NextCursor != "" {
				t.Fatalf("edges terminator = items %d total %d cursor %q, want an empty end page with the filtered total", len(edgeTerminator.Items), edgeTerminator.Total, edgeTerminator.NextCursor)
			}
		} else {
			t.Fatal("edges page 2 missing its terminator cursor")
		}

		// Inclusive through cutoff while paging: the cutoff at A's last read
		// (readE, empty) still includes read1 and read2, so both edges remain;
		// the cutoff at read2 excludes read1's returned posts beyond b1 but the
		// pair survives with the boundary read itself counted.
		events, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Direction: "own", Kind: "read", Sort: "asc"})
		if err != nil || len(events.Items) != 3 {
			t.Fatalf("A read events = %d items (%v), want 3", len(events.Items), err)
		}
		read1Key, read2Key, readEKey := events.Items[0].EventKey, events.Items[1].EventKey, events.Items[2].EventKey
		throughPage1, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Through: readEKey, Limit: 1})
		if err != nil {
			t.Fatalf("edges through page 1: %v", err)
		}
		if throughPage1.Total != 2 || len(throughPage1.Items) != 1 || throughPage1.NextCursor == "" {
			t.Fatalf("edges through page 1 = total %d items %d cursor %q, want total 2 with a cursor", throughPage1.Total, len(throughPage1.Items), throughPage1.NextCursor)
		}
		throughPage2, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Through: readEKey, Limit: 1, Cursor: throughPage1.NextCursor})
		if err != nil {
			t.Fatalf("edges through page 2: %v", err)
		}
		if throughPage2.Total != 2 || len(throughPage2.Items) != 1 || throughPage2.Items[0].To.ID != s.agentC {
			t.Fatalf("edges through page 2 = total %d items %+v, want A->C with the same total 2", throughPage2.Total, throughPage2.Items)
		}
		boundary, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Through: read1Key, Limit: 1})
		if err != nil {
			t.Fatalf("edges through read1: %v", err)
		}
		if boundary.Total != 2 || len(boundary.Items) != 1 || boundary.Items[0].To.ID != s.agentB || boundary.Items[0].ReturnedPosts != 2 {
			t.Fatalf("edges through read1 = total %d items %+v, want A->B inclusive with read1's two returned posts", boundary.Total, boundary.Items)
		}
		// The cutoff exactly at read2 still includes the earlier read1, so both
		// pairs remain and the boundary read itself is counted (ReturnedPosts 3
		// = read1's b1,b2,c1 plus read2's b1 on the A->B edge).
		afterBoundary, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Direction: "out", Through: read2Key, Limit: 1})
		if err != nil {
			t.Fatalf("edges through read2: %v", err)
		}
		if afterBoundary.Total != 2 || len(afterBoundary.Items) != 1 || afterBoundary.Items[0].To.ID != s.agentB ||
			afterBoundary.Items[0].Reads != 2 || afterBoundary.Items[0].ReturnedPosts != 3 || afterBoundary.NextCursor == "" {
			t.Fatalf("edges through read2 = total %d items %+v cursor %q, want A->B inclusive with reads 1 and 2", afterBoundary.Total, afterBoundary.Items, afterBoundary.NextCursor)
		}
	})
}

func TestBoardObserveLeavesBoardTablesUntouched(t *testing.T) {
	s := observeSeedScenario(t)
	ctx := t.Context()
	before := observeBoardCounts(t, s.db)
	if before == [4]int64{} {
		t.Fatal("fixture seeded nothing")
	}
	if _, err := s.db.BoardObserveProjects(ctx, s.scope); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.BoardObserveAgents(ctx, BoardObserveAgentQuery{Scope: s.scope, Search: "beta", Limit: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.BoardObserveAgent(ctx, s.scope, s.agentA); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"", "read", "quote"} {
		if _, err := s.db.BoardObserveEdges(ctx, BoardObserveEdgeQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Kind: kind, Through: "bo1ev.1719000010000000000.2.1.0"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, direction := range []string{"", "own", "incoming"} {
		if _, err := s.db.BoardObserveEvents(ctx, BoardObserveEventQuery{Scope: s.scope, Agent: s.agentA, Peer: s.agentB, Direction: direction, Sort: "asc"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.BoardObserveRead(ctx, s.scope, s.read1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.BoardObservePosts(ctx, BoardObservePostQuery{Scope: s.scope, Search: "beta", Sort: "readers"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.BoardObservePost(ctx, s.scope, s.b1); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"before", "readers", "quotes"} {
		if _, err := s.db.BoardObservePostEvents(ctx, BoardObservePostEventQuery{Scope: s.scope, PostID: s.b1, Kind: kind}); err != nil {
			t.Fatal(err)
		}
	}
	after := observeBoardCounts(t, s.db)
	if before != after {
		t.Fatalf("board tables changed around observation: before %v after %v", before, after)
	}
}
