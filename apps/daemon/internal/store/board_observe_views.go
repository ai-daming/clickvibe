package store

// Observation list views over the coordination board (issue #484): visible
// read links, the event projection with its stable server order, directed
// agent-pair edges, the projects list, post listings and post-anchored
// events. Pure reads; scopes and identity semantics are documented in
// board_observe.go, which owns the shared projections.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// ---- link projections ----

// boardObserveLinksCTE projects visible read links: the read origin and the
// post repo must both be on the allowlist. When selected is true the post
// must also be in the selected repo, so a read from outside the selected
// project only contributes the posts returned from it.
func boardObserveLinksCTE(r boardObserveScope, selected bool, alias string) (string, []any) {
	author := boardObservePostsSource("p", "la", "lp")
	sqlText := fmt.Sprintf(`%s AS (
		SELECT %s.read_id, %s.position, %s AS author_id, %s AS author_name,
			p.author_role AS author_role, p.repo AS repo, p.issue AS issue,
			p.task_id AS task_id, p.author_label AS label,
			p.id AS post_id, p.published_at AS post_at
		FROM board_read_posts %s
		JOIN board_reads r ON r.id=%s.read_id
		JOIN board_posts p ON p.id=%s.post_id %s
		WHERE %s AND %s`,
		alias, alias, alias, author.keyExpr(), author.nameExpr(), alias, alias, alias, author.joins(),
		r.in("r.repo"), r.in("p.repo"))
	args := []any{r.visibleJSON, r.visibleJSON}
	if selected && r.repo != "" {
		sqlText += " AND p.repo=?"
		args = append(args, r.repo)
	}
	sqlText += "\n\t)"
	return sqlText, args
}

// boardObserveLinkRefs fetches the visible returned posts of a bounded set
// of reads, in original position order, narrowed by the optional view filter.
func (s *Store) boardObserveLinkRefs(ctx context.Context, r boardObserveScope, selected bool, readIDs []int64) (map[int64][]BoardObservePostRef, error) {
	links := make(map[int64][]BoardObservePostRef, len(readIDs))
	if len(readIDs) == 0 {
		return links, nil
	}
	cte, args := boardObserveLinksCTE(r, selected, "lp")
	query := fmt.Sprintf(`WITH %s
		SELECT lp.read_id, lp.post_id, lp.author_id, lp.author_name, lp.author_role,
			lp.repo, lp.issue, lp.task_id, lp.label, lp.post_at
		FROM lp WHERE lp.read_id IN (SELECT value FROM json_each(?))
		ORDER BY lp.read_id, lp.position`, cte)
	rows, err := s.db.QueryContext(ctx, query, append(args, boardObserveJSON(readIDs))...)
	if err != nil {
		return nil, fmt.Errorf("board observe links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var readID, postID, postAt int64
		var ref BoardObserveAgentRef
		if err := rows.Scan(&readID, &postID, &ref.ID, &ref.Name, &ref.Role, &ref.Repo, &ref.Issue, &ref.TaskID, &ref.Label, &postAt); err != nil {
			return nil, fmt.Errorf("board observe links: %w", err)
		}
		links[readID] = append(links[readID], BoardObservePostRef{ID: postID, Author: ref, PublishedAt: fromNS(postAt)})
	}
	return links, rows.Err()
}

// ---- event projection ----

const boardObserveEventCols = `at, rank, rowid, pos, kind, read_id, post_id, target_id,
	agent_id, agent_name, agent_role, agent_repo, agent_issue, agent_task, agent_label,
	post_agent_id, post_agent_name, post_agent_role, post_repo, post_issue, post_task, post_label, post_at,
	target_agent_id, target_agent_name, target_agent_role, target_repo, target_issue, target_task, target_label, target_at`

const boardObserveEventNulls = `NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL,
	NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL`

// Aliased nulls name the post/target columns of the first union branch; a
// compound SELECT takes its column names from the leftmost branch.
const boardObserveEventNullsAs = `NULL AS post_agent_id, NULL AS post_agent_name, NULL AS post_agent_role,
	NULL AS post_repo, NULL AS post_issue, NULL AS post_task, NULL AS post_label, NULL AS post_at,
	NULL AS target_agent_id, NULL AS target_agent_name, NULL AS target_agent_role, NULL AS target_repo,
	NULL AS target_issue, NULL AS target_task, NULL AS target_label, NULL AS target_at`

type boardObserveNullRef struct {
	valid                     bool
	agentID, name, role, repo sql.NullString
	issue                     sql.NullInt64
	taskID, label             sql.NullString
	at                        sql.NullInt64
}

func (n boardObserveNullRef) postRef(id int64) *BoardObservePostRef {
	if !n.valid {
		return nil
	}
	return &BoardObservePostRef{ID: id, Author: BoardObserveAgentRef{
		ID: n.agentID.String, Name: n.name.String, Role: n.role.String, Repo: n.repo.String,
		Issue: int(n.issue.Int64), TaskID: n.taskID.String, Label: n.label.String,
	}, PublishedAt: fromNS(n.at.Int64)}
}

type boardObserveEventScan struct {
	order    boardObserveOrder
	kind     string
	readID   sql.NullInt64
	postID   sql.NullInt64
	targetID sql.NullInt64
	actor    BoardObserveAgentRef
	post     boardObserveNullRef
	target   boardObserveNullRef
}

func boardObserveScanEvent(row boardObserveRowScanner) (boardObserveEventScan, error) {
	var e boardObserveEventScan
	err := row.Scan(
		&e.order.at, &e.order.rank, &e.order.rowID, &e.order.pos, &e.kind,
		&e.readID, &e.postID, &e.targetID,
		&e.actor.ID, &e.actor.Name, &e.actor.Role, &e.actor.Repo, &e.actor.Issue, &e.actor.TaskID, &e.actor.Label,
		&e.post.agentID, &e.post.name, &e.post.role, &e.post.repo, &e.post.issue, &e.post.taskID, &e.post.label, &e.post.at,
		&e.target.agentID, &e.target.name, &e.target.role, &e.target.repo, &e.target.issue, &e.target.taskID, &e.target.label, &e.target.at,
	)
	e.post.valid = e.post.at.Valid
	e.target.valid = e.target.at.Valid
	return e, err
}

func boardObserveEventFromScan(scan boardObserveEventScan) BoardObserveEvent {
	event := BoardObserveEvent{
		EventKey:      scan.order.key(),
		Kind:          scan.kind,
		At:            fromNS(scan.order.at),
		Actor:         scan.actor,
		ReturnedPosts: []BoardObservePostRef{},
	}
	switch scan.kind {
	case "post":
		event.Post = &BoardObservePostRef{ID: scan.order.rowID, Author: scan.actor, PublishedAt: fromNS(scan.order.at)}
	case "read":
		event.ReadID = scan.readID.Int64
	case "quote":
		event.Post = scan.post.postRef(scan.postID.Int64)
		event.Target = scan.target.postRef(scan.targetID.Int64)
	}
	return event
}

// boardObserveEventCTE projects the visible events. Visibility gates every
// origin and link endpoint; the selected repo matches either endpoint of a
// cross-project contact, and a read outside the selected project only shows
// the posts returned from it. The lp link projection is included whenever
// the filters or the repo scope reference it.
func boardObserveEventCTE(r boardObserveScope, withLinks bool) (string, []any) {
	posts := boardObservePostsSource("p", "pa", "pp")
	reads := boardObserveReadsSource("r", "ra", "rp")
	quotes := boardObservePostsSource("np", "qa", "qp")
	source := boardObservePostsSource("sp", "sa", "sq")
	postWhere := r.in("p.repo")
	readWhere := r.in("r.repo")
	quoteWhere := fmt.Sprintf("%s AND %s", r.in("np.repo"), r.in("sp.repo"))
	// Placeholder order follows the SQL text: posts IN [sel], reads IN
	// [sel], quotes np IN + sp IN [either-endpoint sel].
	args := []any{r.visibleJSON}
	if r.repo != "" {
		postWhere += " AND p.repo=?"
		args = append(args, r.repo)
	}
	args = append(args, r.visibleJSON)
	if r.repo != "" {
		readWhere += " AND (r.repo=? OR EXISTS (SELECT 1 FROM lp WHERE lp.read_id=r.id))"
		args = append(args, r.repo)
	}
	args = append(args, r.visibleJSON, r.visibleJSON)
	if r.repo != "" {
		quoteWhere += " AND (np.repo=? OR sp.repo=?)"
		args = append(args, r.repo, r.repo)
		withLinks = true
	}
	var parts []string
	if withLinks {
		lpSQL, lpArgs := boardObserveLinksCTE(r, true, "lp")
		parts = append(parts, lpSQL)
		args = append(lpArgs, args...)
	}
	parts = append(parts, fmt.Sprintf(`ev AS (
		SELECT %s FROM (
		SELECT p.published_at AS at, %d AS rank, p.id AS rowid, 0 AS pos, 'post' AS kind,
				NULL AS read_id, NULL AS post_id, NULL AS target_id,
				%s AS agent_id, %s AS agent_name, %s AS agent_role, p.repo AS agent_repo,
				p.issue AS agent_issue, p.task_id AS agent_task, p.author_label AS agent_label,
				%s
			FROM board_posts p %s
			WHERE %s
			UNION ALL
			SELECT r.read_at AS at, %d AS rank, r.id AS rowid, 0 AS pos, 'read' AS kind,
				r.id AS read_id, NULL AS post_id, NULL AS target_id,
				%s AS agent_id, %s AS agent_name, %s AS agent_role, r.repo AS agent_repo,
				r.issue AS agent_issue, r.task_id AS agent_task, r.reader_label AS agent_label,
				%s
			FROM board_reads r %s
			WHERE %s
			UNION ALL
			SELECT np.published_at AS at, %d AS rank, np.id AS rowid, q.position AS pos, 'quote' AS kind,
				NULL AS read_id, np.id AS post_id, sp.id AS target_id,
				%s AS agent_id, %s AS agent_name, %s AS agent_role, np.repo AS agent_repo,
				np.issue AS agent_issue, np.task_id AS agent_task, np.author_label AS agent_label,
				%s AS post_agent_id, %s AS post_agent_name, np.author_role AS post_agent_role,
				np.repo AS post_repo, np.issue AS post_issue, np.task_id AS post_task,
				np.author_label AS post_label, np.published_at AS post_at,
				%s AS target_agent_id, %s AS target_agent_name, sp.author_role AS target_agent_role,
				sp.repo AS target_repo, sp.issue AS target_issue, sp.task_id AS target_task,
				sp.author_label AS target_label, sp.published_at AS target_at
			FROM board_quotes q
			JOIN board_posts np ON np.id=q.post_id %s
			JOIN board_posts sp ON sp.id=q.quoted_post_id %s
			WHERE %s
		)
	)`,
		boardObserveEventCols,
		boardObserveRankPost,
		posts.keyExpr(), posts.nameExpr(), posts.roleCol,
		boardObserveEventNullsAs,
		posts.joins(), postWhere,
		boardObserveRankRead,
		reads.keyExpr(), reads.nameExpr(), reads.roleCol,
		boardObserveEventNulls,
		reads.joins(), readWhere,
		boardObserveRankQuote,
		quotes.keyExpr(), quotes.nameExpr(), quotes.roleCol,
		quotes.keyExpr(), quotes.nameExpr(),
		source.keyExpr(), source.nameExpr(),
		quotes.joins(), source.joins(), quoteWhere))
	return strings.Join(parts, ",\n"), args
}

// boardObserveQueryEvents runs a page (or single) event query, then fills
// the returned posts of its read events from the selected visible links,
// narrowed per event by keepLink (nil keeps every visible link) so pair and
// incoming views keep only their selected links in original position order.
// The stable order key of every row is returned alongside for cursors.
func (s *Store) boardObserveQueryEvents(ctx context.Context, query string, args []any, r boardObserveScope, linkSelected bool, keepLink func(event BoardObserveEvent, authorID string) bool) ([]BoardObserveEvent, []boardObserveOrder, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	events := make([]BoardObserveEvent, 0)
	var orders []boardObserveOrder
	var readIDs []int64
	for rows.Next() {
		scan, err := boardObserveScanEvent(rows)
		if err != nil {
			return nil, nil, err
		}
		event := boardObserveEventFromScan(scan)
		if scan.kind == "read" {
			readIDs = append(readIDs, scan.readID.Int64)
		}
		events = append(events, event)
		orders = append(orders, scan.order)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	links, err := s.boardObserveLinkRefs(ctx, r, linkSelected, readIDs)
	if err != nil {
		return nil, nil, err
	}
	for i := range events {
		if events[i].Kind != "read" {
			continue
		}
		all := links[events[i].ReadID]
		if keepLink == nil {
			if all == nil {
				all = []BoardObservePostRef{}
			}
			events[i].ReturnedPosts = all
			continue
		}
		filtered := make([]BoardObservePostRef, 0, len(all))
		for _, ref := range all {
			if keepLink(events[i], ref.Author.ID) {
				filtered = append(filtered, ref)
			}
		}
		events[i].ReturnedPosts = filtered
	}
	return events, orders, nil
}

// boardObserveEventFilters assembles the agent/peer/direction conditions.
// The lp reference inside incoming conditions honors the same visible,
// selected links the events display.
func boardObserveEventFilters(q BoardObserveEventQuery) (string, []any, error) {
	var conds []string
	var args []any
	linkOf := func() string {
		return "EXISTS (SELECT 1 FROM lp WHERE lp.read_id=ev.rowid AND lp.author_id=?)"
	}
	switch {
	case q.Agent == "":
		if q.Peer != "" {
			return "", nil, fmt.Errorf("%w: peer requires agent", ErrBoardObserveInvalid)
		}
		if q.Direction != "" {
			return "", nil, fmt.Errorf("%w: direction requires agent", ErrBoardObserveInvalid)
		}
	case q.Peer == "":
		incoming := fmt.Sprintf(`(ev.agent_id<>? AND ((ev.rank=%d AND %s) OR (ev.rank=%d AND ev.target_agent_id=?)))`,
			boardObserveRankRead, linkOf(), boardObserveRankQuote)
		switch q.Direction {
		case "own":
			conds = append(conds, "ev.agent_id=?")
			args = append(args, q.Agent)
		case "incoming":
			conds = append(conds, incoming)
			args = append(args, q.Agent, q.Agent, q.Agent)
		case "":
			conds = append(conds, "(ev.agent_id=? OR "+incoming+")")
			args = append(args, q.Agent, q.Agent, q.Agent, q.Agent)
		default:
			return "", nil, fmt.Errorf("%w: direction", ErrBoardObserveInvalid)
		}
	default:
		if q.Peer == q.Agent {
			return "", nil, fmt.Errorf("%w: peer equals agent", ErrBoardObserveInvalid)
		}
		pairOwn := fmt.Sprintf(`(ev.agent_id=? AND (ev.rank=%d OR (ev.rank=%d AND %s) OR (ev.rank=%d AND ev.target_agent_id=?)))`,
			boardObserveRankPost, boardObserveRankRead, linkOf(), boardObserveRankQuote)
		pairIn := fmt.Sprintf(`(ev.agent_id=? AND (ev.rank=%d OR (ev.rank=%d AND %s) OR (ev.rank=%d AND ev.target_agent_id=?)))`,
			boardObserveRankPost, boardObserveRankRead, linkOf(), boardObserveRankQuote)
		switch q.Direction {
		case "own":
			conds = append(conds, pairOwn)
			args = append(args, q.Agent, q.Peer, q.Peer)
		case "incoming":
			conds = append(conds, pairIn)
			args = append(args, q.Peer, q.Agent, q.Agent)
		case "":
			conds = append(conds, "("+pairOwn+" OR "+pairIn+")")
			args = append(args, q.Agent, q.Peer, q.Peer, q.Peer, q.Agent, q.Agent)
		default:
			return "", nil, fmt.Errorf("%w: direction", ErrBoardObserveInvalid)
		}
	}
	if q.Kind != "" {
		rank, ok := map[string]int{
			"post": boardObserveRankPost, "quote": boardObserveRankQuote, "read": boardObserveRankRead,
		}[q.Kind]
		if !ok {
			return "", nil, fmt.Errorf("%w: kind", ErrBoardObserveInvalid)
		}
		conds = append(conds, "ev.rank=?")
		args = append(args, rank)
	}
	return strings.Join(conds, " AND "), args, nil
}

// BoardObserveEvents lists events in the stable server order — by UTC
// nanos, kind rank, row ID and quote position — so playback and cursors see
// exactly one order. Totals cover the scope and filters without the cursor.
func (s *Store) BoardObserveEvents(ctx context.Context, q BoardObserveEventQuery) (BoardObservePage[BoardObserveEvent], error) {
	page := BoardObservePage[BoardObserveEvent]{Items: []BoardObserveEvent{}}
	r, ok := q.Scope.resolve()
	if !ok {
		return page, nil
	}
	sort := q.Sort
	if sort == "" {
		sort = "desc"
	}
	if sort != "asc" && sort != "desc" {
		return page, fmt.Errorf("%w: sort", ErrBoardObserveInvalid)
	}
	filterSQL, filterArgs, err := boardObserveEventFilters(q)
	if err != nil {
		return page, err
	}
	cteSQL, cteArgs := boardObserveEventCTE(r, filterSQL != "")
	var conds []string
	if filterSQL != "" {
		conds = append(conds, filterSQL)
	}
	baseArgs := append([]any{}, cteArgs...)
	baseArgs = append(baseArgs, filterArgs...)
	where := ""
	if len(conds) > 0 {
		where = " WHERE " + strings.Join(conds, " AND ")
	}
	limit := boardObserveLimit(q.Limit)
	countQuery := fmt.Sprintf(`WITH %s SELECT count(*) FROM ev%s`, cteSQL, where)
	if err := s.db.QueryRowContext(ctx, countQuery, baseArgs...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("board observe events: %w", err)
	}
	order := "ORDER BY at DESC, rank DESC, rowid DESC, pos DESC"
	if sort == "asc" {
		order = "ORDER BY at ASC, rank ASC, rowid ASC, pos ASC"
	}
	// The view's selected links, resolved per event: pair views keep only
	// the counterpart's posts (the peer's on own events, the agent's on
	// incoming ones); incoming views keep the agent's own posts; own and
	// global views keep every visible selected link.
	var keepLink func(event BoardObserveEvent, authorID string) bool
	switch {
	case q.Peer != "":
		keepLink = func(event BoardObserveEvent, authorID string) bool {
			if event.Actor.ID == q.Agent {
				return authorID == q.Peer
			}
			return authorID == q.Agent
		}
	case q.Agent != "" && q.Direction == "incoming":
		keepLink = func(_ BoardObserveEvent, authorID string) bool { return authorID == q.Agent }
	case q.Agent != "" && q.Direction == "":
		keepLink = func(event BoardObserveEvent, authorID string) bool {
			return event.Actor.ID == q.Agent || authorID == q.Agent
		}
	}
	var keysetArgs []any
	if q.Cursor != "" {
		cursor, err := boardObserveParseEventCursor(sort, q.Cursor)
		if err != nil {
			return page, err
		}
		op := "<"
		if sort == "asc" {
			op = ">"
		}
		pageWhere := where
		if pageWhere == "" {
			pageWhere = " WHERE "
		} else {
			pageWhere += " AND "
		}
		pageWhere += fmt.Sprintf("(at, rank, rowid, pos) %s (?,?,?,?)", op)
		keysetArgs = []any{cursor.at, cursor.rank, cursor.rowID, cursor.pos}
		pageQuery := fmt.Sprintf(`WITH %s SELECT %s FROM ev%s %s LIMIT ?`, cteSQL, boardObserveEventCols, pageWhere, order)
		items, orders, err := s.boardObserveQueryEvents(ctx, pageQuery, append(append(baseArgs, keysetArgs...), limit), r, true, keepLink)
		if err != nil {
			return page, fmt.Errorf("board observe events: %w", err)
		}
		page.Items = items
		if len(page.Items) == limit {
			page.NextCursor = boardObserveEventCursor(sort, orders[len(orders)-1])
		}
		return page, nil
	}
	pageQuery := fmt.Sprintf(`WITH %s SELECT %s FROM ev%s %s LIMIT ?`, cteSQL, boardObserveEventCols, where, order)
	items, orders, err := s.boardObserveQueryEvents(ctx, pageQuery, append(baseArgs, limit), r, true, keepLink)
	if err != nil {
		return page, fmt.Errorf("board observe events: %w", err)
	}
	page.Items = items
	if len(page.Items) == limit {
		page.NextCursor = boardObserveEventCursor(sort, orders[len(orders)-1])
	}
	return page, nil
}

// BoardObserveRead returns one read as an event with every visible returned
// post in the actual position order — the explicit original detail, without
// the selected-project filter. Missing and invisible reads both report
// ErrNotFound so existence never leaks.
func (s *Store) BoardObserveRead(ctx context.Context, scope BoardObserveScope, readID int64) (BoardObserveEvent, error) {
	r, ok := scope.resolve()
	if !ok {
		return BoardObserveEvent{}, ErrNotFound
	}
	reads := boardObserveReadsSource("r", "ra", "rp")
	query := fmt.Sprintf(`SELECT r.read_at AS at, %d AS rank, r.id AS rowid, 0 AS pos, 'read' AS kind,
			r.id AS read_id, NULL AS post_id, NULL AS target_id,
			%s AS agent_id, %s AS agent_name, %s AS agent_role, r.repo AS agent_repo,
			r.issue AS agent_issue, r.task_id AS agent_task, r.reader_label AS agent_label,
			%s
		FROM board_reads r %s
		WHERE %s AND r.id=?`,
		boardObserveRankRead,
		reads.keyExpr(), reads.nameExpr(), reads.roleCol,
		boardObserveEventNulls, reads.joins(), r.in("r.repo"))
	scan, err := boardObserveScanEvent(s.db.QueryRowContext(ctx, query, r.visibleJSON, readID))
	if errors.Is(err, sql.ErrNoRows) {
		return BoardObserveEvent{}, ErrNotFound
	}
	if err != nil {
		return BoardObserveEvent{}, fmt.Errorf("board observe read: %w", err)
	}
	event := boardObserveEventFromScan(scan)
	links, err := s.boardObserveLinkRefs(ctx, r, false, []int64{readID})
	if err != nil {
		return BoardObserveEvent{}, fmt.Errorf("board observe read: %w", err)
	}
	event.ReturnedPosts = links[readID]
	if event.ReturnedPosts == nil {
		event.ReturnedPosts = []BoardObservePostRef{}
	}
	return event, nil
}

// ---- edges ----

// BoardObserveEdges lists directed agent-pair edges. Reads run reader->author,
// quotes quoting author->source author; self links are excluded from edges
// everywhere. The selected repo matches either endpoint of a cross-project
// contact. Through is an inclusive event-key cutoff on the exact server
// event order, so replay prefixes and totals agree with the event views.
func (s *Store) BoardObserveEdges(ctx context.Context, q BoardObserveEdgeQuery) (BoardObservePage[BoardObserveEdge], error) {
	page := BoardObservePage[BoardObserveEdge]{Items: []BoardObserveEdge{}}
	r, ok := q.Scope.resolve()
	if !ok {
		return page, nil
	}
	if q.Peer != "" && q.Agent == "" {
		return page, fmt.Errorf("%w: peer requires agent", ErrBoardObserveInvalid)
	}
	if q.Direction != "" && q.Direction != "in" && q.Direction != "out" {
		return page, fmt.Errorf("%w: direction", ErrBoardObserveInvalid)
	}
	if q.Kind != "" && q.Kind != "read" && q.Kind != "quote" {
		return page, fmt.Errorf("%w: kind", ErrBoardObserveInvalid)
	}
	var cutoffArgs []any
	if q.Through != "" {
		cutoff, err := boardObserveParseEventKey(q.Through)
		if err != nil {
			return page, err
		}
		cutoffArgs = []any{cutoff.at, cutoff.rank, cutoff.rowID, cutoff.pos}
	}
	limit := boardObserveLimit(q.Limit)

	// lr: visible read links with edge scope (either endpoint may match the
	// selected repo) and self links removed.
	reader := boardObserveReadsSource("r", "fra", "frp")
	author := boardObservePostsSource("p", "toa", "top")
	readWhere := fmt.Sprintf("%s AND %s AND %s<>%s", r.in("r.repo"), r.in("p.repo"), reader.keyExpr(), author.keyExpr())
	readArgs := []any{r.visibleJSON, r.visibleJSON}
	if r.repo != "" {
		readWhere += " AND (r.repo=? OR p.repo=?)"
		readArgs = append(readArgs, r.repo, r.repo)
	}
	if q.Through != "" {
		readWhere += fmt.Sprintf(" AND (r.read_at, %d, r.id, 0) <= (?,?,?,?)", boardObserveRankRead)
		readArgs = append(readArgs, cutoffArgs...)
	}
	lrSQL := fmt.Sprintf(`lr AS (
		SELECT r.id AS read_id, p.id AS post_id, %s AS from_id, %s AS to_id
		FROM board_read_posts rp
		JOIN board_reads r ON r.id=rp.read_id %s
		JOIN board_posts p ON p.id=rp.post_id %s
		WHERE %s
	)`, reader.keyExpr(), author.keyExpr(), reader.joins(), author.joins(), readWhere)

	// lq: visible quote links, same edge scope rules.
	quoting := boardObservePostsSource("np", "fqa", "fqp")
	source := boardObservePostsSource("sp", "tsa", "tsp")
	quoteWhere := fmt.Sprintf("%s AND %s AND %s<>%s", r.in("np.repo"), r.in("sp.repo"), quoting.keyExpr(), source.keyExpr())
	quoteArgs := []any{r.visibleJSON, r.visibleJSON}
	if r.repo != "" {
		quoteWhere += " AND (np.repo=? OR sp.repo=?)"
		quoteArgs = append(quoteArgs, r.repo, r.repo)
	}
	if q.Through != "" {
		quoteWhere += fmt.Sprintf(" AND (np.published_at, %d, np.id, q.position) <= (?,?,?,?)", boardObserveRankQuote)
		quoteArgs = append(quoteArgs, cutoffArgs...)
	}
	lqSQL := fmt.Sprintf(`lq AS (
		SELECT q.post_id AS read_id, NULL AS post_id, %s AS from_id, %s AS to_id
		FROM board_quotes q
		JOIN board_posts np ON np.id=q.post_id %s
		JOIN board_posts sp ON sp.id=q.quoted_post_id %s
		WHERE %s
	)`, quoting.keyExpr(), source.keyExpr(), quoting.joins(), source.joins(), quoteWhere)

	var linkCTEs, linksSQL string
	var linkArgs []any
	switch q.Kind {
	case "read", "":
		linkCTEs = lrSQL
		linkArgs = readArgs
		linksSQL = `links AS (SELECT 'r' AS src, read_id, post_id, from_id, to_id FROM lr)`
	case "quote":
		linkCTEs = lqSQL
		linkArgs = quoteArgs
		linksSQL = `links AS (SELECT 'q' AS src, read_id, post_id, from_id, to_id FROM lq)`
	}
	if q.Kind == "" {
		linkCTEs = lrSQL + ",\n" + lqSQL
		linkArgs = append(append([]any{}, readArgs...), quoteArgs...)
		linksSQL = `links AS (
			SELECT 'r' AS src, read_id, post_id, from_id, to_id FROM lr
			UNION ALL
			SELECT 'q' AS src, read_id, post_id, from_id, to_id FROM lq
		)`
	}

	aggSQL := `agg AS (
		SELECT from_id, to_id,
			count(DISTINCT CASE WHEN src='r' THEN read_id END) AS reads,
			count(DISTINCT CASE WHEN src='r' THEN post_id END) AS distinct_posts,
			count(CASE WHEN src='r' THEN 1 END) AS returned_posts,
			count(CASE WHEN src='q' THEN 1 END) AS quotes
		FROM links GROUP BY from_id, to_id
	)`

	var conds []string
	var filterArgs []any
	switch {
	case q.Agent == "":
		// all interpersonal edges in scope
	case q.Peer == "":
		switch q.Direction {
		case "out":
			conds = append(conds, "from_id=?")
			filterArgs = append(filterArgs, q.Agent)
		case "in":
			conds = append(conds, "to_id=?")
			filterArgs = append(filterArgs, q.Agent)
		case "":
			conds = append(conds, "(from_id=? OR to_id=?)")
			filterArgs = append(filterArgs, q.Agent, q.Agent)
		}
	case q.Direction == "out":
		conds = append(conds, "from_id=? AND to_id=?")
		filterArgs = append(filterArgs, q.Agent, q.Peer)
	case q.Direction == "in":
		conds = append(conds, "from_id=? AND to_id=?")
		filterArgs = append(filterArgs, q.Peer, q.Agent)
	default:
		conds = append(conds, "((from_id=? AND to_id=?) OR (from_id=? AND to_id=?))")
		filterArgs = append(filterArgs, q.Agent, q.Peer, q.Peer, q.Agent)
	}
	baseArgs := append(append([]any{}, linkArgs...), filterArgs...)
	// The cursor is validated before any SQL runs: a malformed cursor is a
	// client error (ErrBoardObserveInvalid), never a database round trip.
	pageConds := append([]string{}, conds...)
	var keysetArgs []any
	if q.Cursor != "" {
		fields, err := boardObserveDecodeCursor("ed", q.Cursor)
		if err != nil {
			return page, err
		}
		if len(fields) != 2 {
			return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
		}
		pageConds = append(pageConds, "(from_id, to_id) > (?,?)")
		keysetArgs = []any{fields[0], fields[1]}
	}
	// filteredWhere covers only the view's scope and filters and drives the
	// total: the full count of matching edges, independent of any cursor.
	filteredWhere := ""
	if len(conds) > 0 {
		filteredWhere = " WHERE " + strings.Join(conds, " AND ")
	}
	totalQuery := fmt.Sprintf(`WITH %s, %s, %s SELECT count(*) FROM agg%s`,
		linkCTEs, linksSQL, aggSQL, filteredWhere)
	if err := s.db.QueryRowContext(ctx, totalQuery, baseArgs...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("board observe edges: %w", err)
	}
	// The keyset predicate narrows only the page SELECT; its bindings follow
	// the filtered args exactly as the page predicates demand.
	pageWhere := ""
	if len(pageConds) > 0 {
		pageWhere = " WHERE " + strings.Join(pageConds, " AND ")
	}
	pageQuery := fmt.Sprintf(`WITH %s, %s, %s
		SELECT from_id, to_id, reads, distinct_posts, returned_posts, quotes
		FROM agg%s ORDER BY from_id, to_id LIMIT ?`,
		linkCTEs, linksSQL, aggSQL, pageWhere)
	rows, err := s.db.QueryContext(ctx, pageQuery, append(append(append([]any{}, baseArgs...), keysetArgs...), limit)...)
	if err != nil {
		return page, fmt.Errorf("board observe edges: %w", err)
	}
	defer rows.Close()
	type edgeKeys struct {
		from, to string
		edge     BoardObserveEdge
	}
	items := make([]edgeKeys, 0, limit)
	for rows.Next() {
		var item edgeKeys
		if err := rows.Scan(&item.from, &item.to, &item.edge.Reads, &item.edge.DistinctPosts, &item.edge.ReturnedPosts, &item.edge.Quotes); err != nil {
			return page, fmt.Errorf("board observe edges: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("board observe edges: %w", err)
	}
	var endpointIDs []string
	for _, item := range items {
		endpointIDs = append(endpointIDs, item.from, item.to)
	}
	refs, err := s.boardObserveRefs(ctx, r, endpointIDs)
	if err != nil {
		return page, fmt.Errorf("board observe edges: %w", err)
	}
	for _, item := range items {
		edge := item.edge
		edge.From = refs[item.from]
		edge.To = refs[item.to]
		page.Items = append(page.Items, edge)
	}
	if len(page.Items) == limit {
		last := items[len(items)-1]
		page.NextCursor = boardObserveEncodeCursor("ed", last.from, last.to)
	}
	return page, nil
}

// ---- projects ----

// BoardObserveProjects lists the visible configured repos that carry board
// activity — posts or read origins — in the allowlist's own spelling, with
// no remote query.
func (s *Store) BoardObserveProjects(ctx context.Context, scope BoardObserveScope) ([]string, error) {
	r, ok := scope.resolve()
	if !ok {
		return []string{}, nil
	}
	query := fmt.Sprintf(`SELECT repo FROM board_posts WHERE %s
		UNION
		SELECT repo FROM board_reads WHERE %s`, r.in("repo"), r.in("repo"))
	rows, err := s.db.QueryContext(ctx, query, r.visibleJSON, r.visibleJSON)
	if err != nil {
		return nil, fmt.Errorf("board observe projects: %w", err)
	}
	defer rows.Close()
	projects := make([]string, 0, len(scope.Visible))
	for rows.Next() {
		var repo string
		if err := rows.Scan(&repo); err != nil {
			return nil, fmt.Errorf("board observe projects: %w", err)
		}
		for _, visible := range scope.Visible {
			if strings.EqualFold(repo, visible) && !slices.Contains(projects, visible) {
				projects = append(projects, visible)
				break
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("board observe projects: %w", err)
	}
	slices.SortFunc(projects, func(a, b string) int {
		if cmp := strings.Compare(strings.ToLower(a), strings.ToLower(b)); cmp != 0 {
			return cmp
		}
		return strings.Compare(a, b)
	})
	return projects, nil
}

// ---- posts ----

// boardObservePostReaderCount counts the distinct trusted reader identities
// of post p over visible reads. With a selected repo either endpoint may
// match, mirroring the contact rule.
func boardObservePostReaderCount(r boardObserveScope, selected bool) (string, []any) {
	reader := boardObserveReadsSource("cr", "cra", "crp")
	cond := fmt.Sprintf(`(SELECT count(DISTINCT %s)
		FROM board_read_posts crp
		JOIN board_reads cr ON cr.id=crp.read_id %s
		WHERE crp.post_id=p.id AND %s`,
		reader.keyExpr(), reader.joins(), r.in("cr.repo"))
	args := []any{r.visibleJSON}
	if selected && r.repo != "" {
		cond += " AND (cr.repo=? OR p.repo=?)"
		args = append(args, r.repo, r.repo)
	}
	cond += ")"
	return cond, args
}

func boardObservePostSearchCond(search string, author boardObserveSource) (string, []any, error) {
	if search == "" {
		return "", nil, nil
	}
	cond := fmt.Sprintf(`(instr(lower(p.body),lower(?))>0 OR instr(lower(p.author_label),lower(?))>0
		OR instr(lower(p.author_id),lower(?))>0 OR instr(lower(%s),lower(?))>0`,
		author.nameExpr())
	args := []any{search, search, search, search}
	if id, err := strconv.Atoi(search); err == nil && id > 0 {
		cond += " OR p.id=? OR p.issue=?"
		args = append(args, id, id)
	}
	cond += ")"
	return cond, args, nil
}

// BoardObservePosts lists visible posts with bounded body previews and
// distinct trusted reader counts, ordered newest/oldest by publish time or
// by reader count.
func (s *Store) BoardObservePosts(ctx context.Context, q BoardObservePostQuery) (BoardObservePage[BoardObservePost], error) {
	page := BoardObservePage[BoardObservePost]{Items: []BoardObservePost{}}
	r, ok := q.Scope.resolve()
	if !ok {
		return page, nil
	}
	sort := q.Sort
	if sort == "" {
		sort = "newest"
	}
	if sort != "newest" && sort != "oldest" && sort != "readers" {
		return page, fmt.Errorf("%w: sort", ErrBoardObserveInvalid)
	}
	limit := boardObserveLimit(q.Limit)
	author := boardObservePostsSource("p", "pa", "pp")
	readerCount, readerArgs := boardObservePostReaderCount(r, true)
	conds := []string{r.in("p.repo")}
	condArgs := []any{r.visibleJSON}
	if r.repo != "" {
		conds = append(conds, "p.repo=?")
		condArgs = append(condArgs, r.repo)
	}
	if q.Agent != "" {
		conds = append(conds, author.keyExpr()+"=?")
		condArgs = append(condArgs, q.Agent)
	}
	searchCond, searchArgs, err := boardObservePostSearchCond(q.Search, author)
	if err != nil {
		return page, err
	}
	if searchCond != "" {
		conds = append(conds, searchCond)
		condArgs = append(condArgs, searchArgs...)
	}
	candidates := fmt.Sprintf(`candidates AS (
		SELECT p.id AS id, p.body AS body, p.published_at AS published_at,
			%s,
			%s AS readers
		FROM board_posts p %s
		WHERE %s
	)`, author.attrColsAs("p.published_at"), readerCount, author.joins(), strings.Join(conds, " AND "))
	// The reader-count subquery sits in the SELECT list, so its placeholders
	// precede the WHERE placeholders.
	baseArgs := append(append([]any{}, readerArgs...), condArgs...)
	var order, keysetSQL string
	var keysetArgs []any
	switch sort {
	case "newest", "oldest":
		if sort == "newest" {
			order = "ORDER BY published_at DESC, id DESC"
		} else {
			order = "ORDER BY published_at ASC, id ASC"
		}
		if q.Cursor != "" {
			fields, err := boardObserveDecodeCursor("po", q.Cursor)
			if err != nil {
				return page, err
			}
			if len(fields) != 3 || fields[0] != sort {
				return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
			}
			at, err1 := strconv.ParseInt(fields[1], 10, 64)
			id, err2 := strconv.ParseInt(fields[2], 10, 64)
			if err1 != nil || err2 != nil {
				return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
			}
			op := "<"
			if sort == "oldest" {
				op = ">"
			}
			keysetSQL = fmt.Sprintf("(published_at, id) %s (?,?)", op)
			keysetArgs = []any{at, id}
		}
	case "readers":
		order = "ORDER BY readers DESC, published_at DESC, id DESC"
		if q.Cursor != "" {
			fields, err := boardObserveDecodeCursor("po", q.Cursor)
			if err != nil {
				return page, err
			}
			if len(fields) != 4 || fields[0] != sort {
				return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
			}
			readers, err1 := strconv.ParseInt(fields[1], 10, 64)
			at, err2 := strconv.ParseInt(fields[2], 10, 64)
			id, err3 := strconv.ParseInt(fields[3], 10, 64)
			if err1 != nil || err2 != nil || err3 != nil {
				return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
			}
			keysetSQL = "(readers, published_at, id) < (?,?,?)"
			keysetArgs = []any{readers, at, id}
		}
	}
	totalQuery := fmt.Sprintf(`WITH %s SELECT count(*) FROM candidates`, candidates)
	if err := s.db.QueryRowContext(ctx, totalQuery, baseArgs...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("board observe posts: %w", err)
	}
	pageWhere := ""
	if keysetSQL != "" {
		pageWhere = " WHERE " + keysetSQL
	}
	pageQuery := fmt.Sprintf(`WITH %s
		SELECT id, body, published_at, agent_id, agent_name, role, rowid, repo, issue, task_id, actorid, label, at, readers
		FROM candidates%s %s LIMIT ?`, candidates, pageWhere, order)
	rows, err := s.db.QueryContext(ctx, pageQuery, append(append(baseArgs, keysetArgs...), limit)...)
	if err != nil {
		return page, fmt.Errorf("board observe posts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var post BoardObservePost
		var attr boardObserveAttr
		var published int64
		if err := rows.Scan(&post.ID, &post.Body, &published,
			&attr.agentID, &attr.agentName, &attr.role, &attr.rowID, &attr.repo, &attr.issue, &attr.taskID, &attr.actorID, &attr.label, &attr.at,
			&post.Readers); err != nil {
			return page, fmt.Errorf("board observe posts: %w", err)
		}
		post.Author = attr.ref()
		post.PublishedAt = fromNS(published)
		runes := []rune(post.Body)
		if len(runes) > boardObservePreviewRunes {
			post.Body = string(runes[:boardObservePreviewRunes])
			post.BodyTruncated = true
		}
		page.Items = append(page.Items, post)
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("board observe posts: %w", err)
	}
	if len(page.Items) == limit {
		last := page.Items[len(page.Items)-1]
		fields := []string{sort, strconv.FormatInt(last.PublishedAt.UnixNano(), 10), strconv.FormatInt(last.ID, 10)}
		if sort == "readers" {
			fields = []string{sort, strconv.FormatInt(last.Readers, 10),
				strconv.FormatInt(last.PublishedAt.UnixNano(), 10), strconv.FormatInt(last.ID, 10)}
		}
		page.NextCursor = boardObserveEncodeCursor("po", fields...)
	}
	return page, nil
}

// BoardObservePost returns one visible post with its full body. Missing and
// invisible posts both report ErrNotFound so existence never leaks; the
// selected repo stays navigation context and does not hide a visible
// cross-project post reached from a relationship.
func (s *Store) BoardObservePost(ctx context.Context, scope BoardObserveScope, postID int64) (BoardObservePost, error) {
	r, ok := scope.resolve()
	if !ok {
		return BoardObservePost{}, ErrNotFound
	}
	author := boardObservePostsSource("p", "pa", "pp")
	readerCount, readerArgs := boardObservePostReaderCount(r, false)
	query := fmt.Sprintf(`SELECT %s, p.body, %s AS readers
		FROM board_posts p %s
		WHERE p.id=? AND %s`,
		author.attrColsAs("p.published_at"), readerCount, author.joins(), r.in("p.repo"))
	var post BoardObservePost
	var attr boardObserveAttr
	err := s.db.QueryRowContext(ctx, query, append(append([]any{}, readerArgs...), postID, r.visibleJSON)...).
		Scan(&attr.agentID, &attr.agentName, &attr.role, &attr.rowID, &attr.repo, &attr.issue, &attr.taskID, &attr.actorID, &attr.label, &attr.at,
			&post.Body, &post.Readers)
	if errors.Is(err, sql.ErrNoRows) {
		return BoardObservePost{}, ErrNotFound
	}
	if err != nil {
		return BoardObservePost{}, fmt.Errorf("board observe post: %w", err)
	}
	post.ID = attr.rowID
	post.Author = attr.ref()
	post.PublishedAt = fromNS(attr.at)
	return post, nil
}

// ---- post-anchored events ----

// boardObservePostAnchor loads the visible anchor post's attribution and
// instant; invisible and missing posts are indistinguishable.
func (s *Store) boardObservePostAnchor(ctx context.Context, r boardObserveScope, postID int64) (boardObserveAttr, error) {
	author := boardObservePostsSource("p", "pa", "pp")
	query := fmt.Sprintf(`SELECT %s FROM board_posts p %s WHERE p.id=? AND %s`,
		author.attrColsAs("p.published_at"), author.joins(), r.in("p.repo"))
	attr, err := boardObserveScanAttr(s.db.QueryRowContext(ctx, query, postID, r.visibleJSON))
	if errors.Is(err, sql.ErrNoRows) {
		return boardObserveAttr{}, ErrNotFound
	}
	if err != nil {
		return boardObserveAttr{}, fmt.Errorf("board observe post events: %w", err)
	}
	return attr, nil
}

// BoardObservePostEvents lists the events anchored at one post, per kind,
// in the stable server order with per-kind totals and cursors.
func (s *Store) BoardObservePostEvents(ctx context.Context, q BoardObservePostEventQuery) (BoardObservePage[BoardObserveEvent], error) {
	page := BoardObservePage[BoardObserveEvent]{Items: []BoardObserveEvent{}}
	r, ok := q.Scope.resolve()
	if !ok {
		return page, nil
	}
	switch q.Kind {
	case "before", "readers", "quotes":
	default:
		return page, fmt.Errorf("%w: kind", ErrBoardObserveInvalid)
	}
	sort := q.Sort
	if sort == "" {
		sort = "desc"
	}
	if sort != "asc" && sort != "desc" {
		return page, fmt.Errorf("%w: sort", ErrBoardObserveInvalid)
	}
	anchor, err := s.boardObservePostAnchor(ctx, r, q.PostID)
	if err != nil {
		return page, err
	}
	limit := boardObserveLimit(q.Limit)
	direction := "DESC"
	cursorOp := "<"
	if sort == "asc" {
		direction = "ASC"
		cursorOp = ">"
	}

	var pageSQL string
	var pageArgs []any
	switch q.Kind {
	case "before", "readers":
		reads := boardObserveReadsSource("r", "ra", "rp")
		var conds []string
		var countArgs []any
		conds = append(conds, r.in("r.repo"))
		countArgs = append(countArgs, r.visibleJSON)
		// Only "before" narrows to the original author session (same task,
		// role and actor attribution); "readers" counts every actual later
		// read that included the post, whoever read it.
		if q.Kind == "before" {
			conds = append(conds, "r.task_id=? AND r.reader_role=? AND r.reader_id=?")
			countArgs = append(countArgs, anchor.taskID, anchor.role, anchor.actorID)
		} else {
			conds = append(conds, "EXISTS (SELECT 1 FROM board_read_posts crp WHERE crp.read_id=r.id AND crp.post_id=?)")
			countArgs = append(countArgs, q.PostID)
		}
		// "before" keeps reads strictly ahead of the post in the stable
		// server order; "readers" keeps the reads that came after it. The
		// pivot never moves with the requested sort direction.
		pivot := ">"
		if q.Kind == "before" {
			pivot = "<"
		}
		conds = append(conds, fmt.Sprintf("(r.read_at, %d, r.id, 0) %s (?, %d, ?, 0)", boardObserveRankRead, pivot, boardObserveRankPost))
		countArgs = append(countArgs, anchor.at, anchor.rowID)
		countSQL := fmt.Sprintf(`SELECT count(*) FROM board_reads r %s WHERE %s`,
			reads.joins(), strings.Join(conds, " AND "))
		if err := s.db.QueryRowContext(ctx, countSQL, countArgs...).Scan(&page.Total); err != nil {
			return page, fmt.Errorf("board observe post events: %w", err)
		}
		where := strings.Join(conds, " AND ")
		if q.Cursor != "" {
			cursor, err := boardObserveParseEventCursor(sort, q.Cursor)
			if err != nil {
				return page, err
			}
			where += fmt.Sprintf(" AND (r.read_at, %d, r.id, 0) %s (?,?,?,?)", boardObserveRankRead, cursorOp)
			countArgs = append(countArgs, cursor.at, cursor.rank, cursor.rowID, cursor.pos)
		}
		pageSQL = fmt.Sprintf(`SELECT r.read_at AS at, %d AS rank, r.id AS rowid, 0 AS pos, 'read' AS kind,
				r.id AS read_id, NULL AS post_id, NULL AS target_id,
				%s AS agent_id, %s AS agent_name, %s AS agent_role, r.repo AS agent_repo,
				r.issue AS agent_issue, r.task_id AS agent_task, r.reader_label AS agent_label,
				%s
			FROM board_reads r %s
			WHERE %s
			ORDER BY r.read_at %s, r.id %s LIMIT ?`,
			boardObserveRankRead,
			reads.keyExpr(), reads.nameExpr(), reads.roleCol,
			boardObserveEventNulls, reads.joins(), where, direction, direction)
		pageArgs = append(append([]any{}, countArgs...), limit)
	case "quotes":
		quotes := boardObservePostsSource("np", "qa", "qp")
		source := boardObservePostsSource("sp", "sa", "sq")
		var conds []string
		var countArgs []any
		conds = append(conds, r.in("np.repo"), r.in("sp.repo"), "(np.id=? OR sp.id=?)")
		countArgs = append(countArgs, r.visibleJSON, r.visibleJSON, q.PostID, q.PostID)
		countSQL := fmt.Sprintf(`SELECT count(*)
			FROM board_quotes q
			JOIN board_posts np ON np.id=q.post_id %s
			JOIN board_posts sp ON sp.id=q.quoted_post_id %s
			WHERE %s`, quotes.joins(), source.joins(), strings.Join(conds, " AND "))
		if err := s.db.QueryRowContext(ctx, countSQL, countArgs...).Scan(&page.Total); err != nil {
			return page, fmt.Errorf("board observe post events: %w", err)
		}
		where := strings.Join(conds, " AND ")
		if q.Cursor != "" {
			cursor, err := boardObserveParseEventCursor(sort, q.Cursor)
			if err != nil {
				return page, err
			}
			where += fmt.Sprintf(" AND (np.published_at, %d, np.id, q.position) %s (?,?,?,?)", boardObserveRankQuote, cursorOp)
			countArgs = append(countArgs, cursor.at, cursor.rank, cursor.rowID, cursor.pos)
		}
		pageSQL = fmt.Sprintf(`SELECT np.published_at AS at, %d AS rank, np.id AS rowid, q.position AS pos, 'quote' AS kind,
				NULL AS read_id, np.id AS post_id, sp.id AS target_id,
				%s AS agent_id, %s AS agent_name, %s AS agent_role, np.repo AS agent_repo,
				np.issue AS agent_issue, np.task_id AS agent_task, np.author_label AS agent_label,
				%s AS post_agent_id, %s AS post_agent_name, np.author_role AS post_agent_role,
				np.repo AS post_repo, np.issue AS post_issue, np.task_id AS post_task,
				np.author_label AS post_label, np.published_at AS post_at,
				%s AS target_agent_id, %s AS target_agent_name, sp.author_role AS target_agent_role,
				sp.repo AS target_repo, sp.issue AS target_issue, sp.task_id AS target_task,
				sp.author_label AS target_label, sp.published_at AS target_at
			FROM board_quotes q
			JOIN board_posts np ON np.id=q.post_id %s
			JOIN board_posts sp ON sp.id=q.quoted_post_id %s
			WHERE %s
			ORDER BY np.published_at %s, np.id %s, q.position %s LIMIT ?`,
			boardObserveRankQuote,
			quotes.keyExpr(), quotes.nameExpr(), quotes.roleCol,
			quotes.keyExpr(), quotes.nameExpr(),
			source.keyExpr(), source.nameExpr(),
			quotes.joins(), source.joins(), where,
			direction, direction, direction)
		pageArgs = append(append([]any{}, countArgs...), limit)
	}
	items, orders, err := s.boardObserveQueryEvents(ctx, pageSQL, pageArgs, r, false, nil)
	if err != nil {
		return page, fmt.Errorf("board observe post events: %w", err)
	}
	page.Items = items
	if len(page.Items) == limit {
		page.NextCursor = boardObserveEventCursor(sort, orders[len(orders)-1])
	}
	return page, nil
}
