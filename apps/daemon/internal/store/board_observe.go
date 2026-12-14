package store

// Read-only observation read models over the coordination board (issue #484).
// Every method here is a pure SELECT over board_posts, board_reads,
// board_read_posts and board_quotes plus the trusted identity tables; none of
// them writes, retries or reconciles, and observing never changes the board.
//
// Visibility is the caller-provided configured repo allowlist (the same
// case-insensitive membership the board service enforces), applied to every
// event origin and every post/link endpoint before any count or projection.
// The optional selected repo is a scope filter on top of visibility, never a
// visibility grant: a repo outside the allowlist yields empty results and
// never leaks existence. Counts count scope-visible events; links (returned
// posts, edges) additionally require both endpoints to be visible, and the
// selected repo matches either endpoint of a cross-project contact. A read
// from outside the selected project only contributes the posts returned from
// that project.
//
// Agents are trusted identities, never label guesses: a worker whose actor
// row carries a worker_identity merges across dispatches into one agent and
// is named from its verified worker_profiles entry, falling back to the
// stable namespaced agent ID. Historical attribution (role, task, label,
// repo, issue) is kept per event row. A read is one event per actual
// interface response, empty reads included; only explicit board_quotes rows
// form quote links — nothing is inferred from time, text or authorship.

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ErrBoardObserveInvalid reports a malformed observation query — a cursor,
// cutoff or enum value that fails validation. The raw input is never echoed
// back; the API layer maps this to a client error.
var ErrBoardObserveInvalid = errors.New("board observe: invalid query")

const (
	boardObserveDefaultLimit = 30
	boardObserveMaxLimit     = 100
	// boardObservePreviewRunes bounds list bodies; detail returns the full
	// text untouched.
	boardObservePreviewRunes = 200
	// Stable cross-kind event rank: a post precedes its own quotes (recorded
	// in the same transaction), and both precede reads at the same instant.
	boardObserveRankPost  = 0
	boardObserveRankQuote = 1
	boardObserveRankRead  = 2
)

// BoardObserveScope bounds every observation read. Visible is the configured
// repo allowlist (case-insensitive membership, as the board service applies);
// Repo optionally selects one allowlisted repo, where the default "all"
// means every configured visible project.
type BoardObserveScope struct {
	Visible []string
	Repo    string
}

// BoardObserveAgentRef mirrors the wire AgentRef shape.
type BoardObserveAgentRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Repo   string `json:"repo"`
	Issue  int    `json:"issue"`
	TaskID string `json:"task_id"`
	Label  string `json:"label"`
}

// BoardObserveAgent mirrors the wire Agent shape: a representative snapshot
// of the agent in the selected range plus its event counts.
type BoardObserveAgent struct {
	BoardObserveAgentRef
	Posts  int64 `json:"posts"`
	Reads  int64 `json:"reads"`
	Quotes int64 `json:"quotes"`
}

// BoardObservePostRef mirrors the wire PostRef shape.
type BoardObservePostRef struct {
	ID          int64                `json:"id"`
	Author      BoardObserveAgentRef `json:"author"`
	PublishedAt time.Time            `json:"published_at"`
}

// BoardObservePost mirrors the wire Post shape. List bodies are bounded
// previews flagged by BodyTruncated; detail carries the full body.
type BoardObservePost struct {
	ID            int64                `json:"id"`
	Author        BoardObserveAgentRef `json:"author"`
	PublishedAt   time.Time            `json:"published_at"`
	Body          string               `json:"body"`
	BodyTruncated bool                 `json:"body_truncated"`
	Readers       int64                `json:"readers"`
}

// BoardObserveEdge mirrors the wire Edge shape. Direction is reader->author
// for reads and quoting author->source author for quotes; the two sides of an
// interpersonal edge are never the same agent.
type BoardObserveEdge struct {
	From          BoardObserveAgentRef `json:"from"`
	To            BoardObserveAgentRef `json:"to"`
	Reads         int64                `json:"reads"`
	DistinctPosts int64                `json:"distinct_posts"`
	ReturnedPosts int64                `json:"returned_posts"`
	Quotes        int64                `json:"quotes"`
}

// BoardObserveEvent mirrors the wire Event shape: one post, one read (once
// per actual response, empty reads included) or one explicit quote. Post is
// set for post and quote events, Target for quote events, ReadID for read
// events. ReturnedPosts carries only the links selected by the current view,
// in original position order.
type BoardObserveEvent struct {
	EventKey      string                `json:"event_key"`
	Kind          string                `json:"kind"`
	At            time.Time             `json:"at"`
	Actor         BoardObserveAgentRef  `json:"actor"`
	Post          *BoardObservePostRef  `json:"post,omitempty"`
	ReadID        int64                 `json:"read_id,omitempty"`
	ReturnedPosts []BoardObservePostRef `json:"returned_posts"`
	Target        *BoardObservePostRef  `json:"target,omitempty"`
}

// BoardObservePage is the wire list envelope: items plus an opaque,
// view-bound cursor and the total within the current scope and filters
// (through the inclusive cutoff when one is given).
type BoardObservePage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Total      int64  `json:"total"`
}

// BoardObserveAgentQuery selects the observable agent directory.
type BoardObserveAgentQuery struct {
	Scope  BoardObserveScope
	Search string // substring over verified name, stable ID and historical label
	Cursor string
	Limit  int
}

// BoardObserveEdgeQuery selects directed agent-pair edges. Peer requires
// Agent and isolates the exact directed pair for replay counters; Through is
// an inclusive Event.event_key cutoff that ignores future events.
type BoardObserveEdgeQuery struct {
	Scope     BoardObserveScope
	Agent     string
	Peer      string
	Direction string // "", "in" (edges into Agent), "out" (edges from Agent)
	Kind      string // "", "read", "quote"
	Through   string
	Cursor    string
	Limit     int
}

// BoardObserveEventQuery selects events in stable server order. Peer requires
// Agent and selects the pair scope, which keeps only counterpart links.
// Direction is personal-only: "own" events are the agent's own actions,
// "incoming" events are other actors' reads and quotes touching the agent's
// posts; in pair scope the peer's own posts count as incoming context.
type BoardObserveEventQuery struct {
	Scope     BoardObserveScope
	Agent     string
	Peer      string
	Kind      string // "", "post", "read", "quote"
	Direction string // "", "own", "incoming"
	Sort      string // "asc", "desc" (default "desc")
	Cursor    string
	Limit     int
}

// BoardObservePostQuery selects posts. Search matches body, trusted author
// ID/name/label and — as whole numbers — Issue and post ID.
type BoardObservePostQuery struct {
	Scope  BoardObserveScope
	Agent  string
	Search string
	Sort   string // "newest" (default), "oldest", "readers"
	Cursor string
	Limit  int
}

// BoardObservePostEventQuery selects the events anchored at one post:
// "before" (the author's prior reads in the original author session, without
// any claim of causation), "readers" (actual later reads that included the
// post) and "quotes" (outgoing and incoming explicit links, self included).
// The post anchors the view: the selected repo stays navigation context and
// does not filter these events beyond allowlist visibility.
type BoardObservePostEventQuery struct {
	Scope  BoardObserveScope
	PostID int64
	Kind   string // "before", "readers", "quotes"
	Sort   string // "asc", "desc" (default "desc")
	Cursor string
	Limit  int
}

// ---- scope resolution ----

type boardObserveScope struct {
	visibleJSON string
	repo        string
}

// resolve validates the caller scope. ok=false means "nothing is visible":
// the allowlist is empty or the selected repo is not on it. Callers answer
// such scopes with empty results and never reach the database, so nothing
// about inaccessible repos — including existence — can leak.
func (scope BoardObserveScope) resolve() (boardObserveScope, bool) {
	if len(scope.Visible) == 0 {
		return boardObserveScope{}, false
	}
	seen := make(map[string]bool, len(scope.Visible))
	visible := make([]string, 0, len(scope.Visible))
	for _, repo := range scope.Visible {
		key := strings.ToLower(repo)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		visible = append(visible, repo)
	}
	if len(visible) == 0 {
		return boardObserveScope{}, false
	}
	resolved := boardObserveScope{visibleJSON: boardObserveJSON(visible)}
	if scope.Repo != "" {
		if !seen[strings.ToLower(scope.Repo)] {
			return boardObserveScope{}, false
		}
		resolved.repo = scope.Repo
	}
	return resolved, true
}

// in renders the case-insensitive allowlist membership for a repo column.
// The columns declare COLLATE NOCASE, so the comparison follows the column.
func (r boardObserveScope) in(column string) string {
	return column + " IN (SELECT value FROM json_each(?))"
}

func boardObserveJSON[T int64 | string](values []T) string {
	encoded, err := json.Marshal(values)
	if err != nil { // values are plain strings; marshal cannot fail
		return "[]"
	}
	return string(encoded)
}

func boardObserveLimit(limit int) int {
	if limit <= 0 {
		return boardObserveDefaultLimit
	}
	if limit > boardObserveMaxLimit {
		return boardObserveMaxLimit
	}
	return limit
}

// ---- stable event order, keys and cursors ----

type boardObserveOrder struct {
	at    int64 // UTC Unix nanos
	rank  int
	rowID int64
	pos   int
}

func (o boardObserveOrder) key() string {
	return fmt.Sprintf("bo1ev.%d.%d.%d.%d", o.at, o.rank, o.rowID, o.pos)
}

// boardObserveParseEventKey strictly validates an Event.event_key, the
// string clients pass back as an edges `through` cutoff. Malformed input
// maps to ErrBoardObserveInvalid without echoing the value.
func boardObserveParseEventKey(key string) (boardObserveOrder, error) {
	rest, ok := strings.CutPrefix(key, "bo1ev.")
	if !ok {
		return boardObserveOrder{}, fmt.Errorf("%w: cutoff", ErrBoardObserveInvalid)
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 4 {
		return boardObserveOrder{}, fmt.Errorf("%w: cutoff", ErrBoardObserveInvalid)
	}
	values := make([]int64, 4)
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil || value < 0 {
			return boardObserveOrder{}, fmt.Errorf("%w: cutoff", ErrBoardObserveInvalid)
		}
		values[i] = value
	}
	order := boardObserveOrder{at: values[0], rank: int(values[1]), rowID: values[2], pos: int(values[3])}
	if order.rank < boardObserveRankPost || order.rank > boardObserveRankRead {
		return boardObserveOrder{}, fmt.Errorf("%w: cutoff", ErrBoardObserveInvalid)
	}
	return order, nil
}

func boardObserveEncodeCursor(view string, fields ...string) string {
	payload := strings.Join(append([]string{"bo1", view}, fields...), "\x00")
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

// boardObserveDecodeCursor validates the view tag so a cursor from one view
// can never page another. Malformed input maps to ErrBoardObserveInvalid.
func boardObserveDecodeCursor(view, cursor string) ([]string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
	}
	parts := strings.Split(string(raw), "\x00")
	if len(parts) < 3 || parts[0] != "bo1" || parts[1] != view {
		return nil, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
	}
	return parts[2:], nil
}

func boardObserveEventCursor(sort string, o boardObserveOrder) string {
	return boardObserveEncodeCursor("ev", sort,
		strconv.FormatInt(o.at, 10), strconv.Itoa(o.rank),
		strconv.FormatInt(o.rowID, 10), strconv.Itoa(o.pos))
}

func boardObserveParseEventCursor(sort, cursor string) (boardObserveOrder, error) {
	fields, err := boardObserveDecodeCursor("ev", cursor)
	if err != nil {
		return boardObserveOrder{}, err
	}
	if len(fields) != 5 || fields[0] != sort {
		return boardObserveOrder{}, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
	}
	at, err1 := strconv.ParseInt(fields[1], 10, 64)
	rank, err2 := strconv.Atoi(fields[2])
	rowID, err3 := strconv.ParseInt(fields[3], 10, 64)
	pos, err4 := strconv.Atoi(fields[4])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || at < 0 || pos < 0 ||
		rank < boardObserveRankPost || rank > boardObserveRankRead {
		return boardObserveOrder{}, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
	}
	return boardObserveOrder{at: at, rank: rank, rowID: rowID, pos: pos}, nil
}

// ---- trusted identity projections ----

// boardObserveSource names the SQL aliases projecting one attributed row:
// the board table alias, its task_actors join and its worker_profiles join.
type boardObserveSource struct {
	table    string // board_posts or board_reads alias
	roleCol  string // author_role / reader_role column
	idCol    string // author_id / reader_id column
	labelCol string // author_label / reader_label column
	actor    string
	profile  string
}

func boardObservePostsSource(table, actor, profile string) boardObserveSource {
	return boardObserveSource{table: table, roleCol: table + ".author_role", idCol: table + ".author_id",
		labelCol: table + ".author_label", actor: actor, profile: profile}
}

func boardObserveReadsSource(table, actor, profile string) boardObserveSource {
	return boardObserveSource{table: table, roleCol: table + ".reader_role", idCol: table + ".reader_id",
		labelCol: table + ".reader_label", actor: actor, profile: profile}
}

// keyExpr is the trusted, namespaced agent ID of an attributed row. Workers
// with a trusted worker_identity merge across dispatches; everything else
// stays on its original role/task/actor or role/task/run identity. Labels
// never decide identity.
func (src boardObserveSource) keyExpr() string {
	task := src.table + ".task_id"
	return fmt.Sprintf(`CASE
		WHEN %s='worker' AND coalesce(%s.worker_identity,'')<>''
			THEN 'worker:'||%s.worker_identity
		WHEN %s='worker' THEN 'worker:'||%s||':'||%s
		ELSE %s||':'||%s||':'||%s
	END`, src.roleCol, src.actor, src.actor, src.roleCol, task, src.idCol, src.roleCol, task, src.idCol)
}

// nameExpr uses the verified profile name, falling back to the stable ID.
func (src boardObserveSource) nameExpr() string {
	return fmt.Sprintf("coalesce(nullif(%s.name,''), %s)", src.profile, src.keyExpr())
}

func (src boardObserveSource) joins() string {
	task := src.table + ".task_id"
	return fmt.Sprintf(`LEFT JOIN task_actors %s ON %s.id=%s AND %s.role=%s AND %s.task_id=%s
		LEFT JOIN worker_profiles %s ON %s.identity=%s.worker_identity`,
		src.actor, src.actor, src.idCol, src.actor, src.roleCol, src.actor, task,
		src.profile, src.profile, src.actor)
}

// attrCols projects an attributed row: resolved agent key and name, the
// historical attribution snapshot, and the row instant.
func (src boardObserveSource) attrCols(atExpr string) string {
	t := src.table
	return fmt.Sprintf(`%s, %s, %s, %s.id, %s.repo, %s.issue, %s.task_id, %s, %s, %s`,
		src.keyExpr(), src.nameExpr(), src.roleCol, t, t, t, t, src.idCol, src.labelCol, atExpr)
}

// attrColsAs is attrCols with stable column names for outer SELECTs.
func (src boardObserveSource) attrColsAs(atExpr string) string {
	t := src.table
	return fmt.Sprintf(`%s AS agent_id, %s AS agent_name, %s AS role, %s.id AS rowid, %s.repo AS repo,
		%s.issue AS issue, %s.task_id AS task_id, %s AS actorid, %s AS label, %s AS at`,
		src.keyExpr(), src.nameExpr(), src.roleCol, t, t, t, t, src.idCol, src.labelCol, atExpr)
}

type boardObserveAttr struct {
	agentID   string
	agentName string
	role      string
	rowID     int64
	repo      string
	issue     int
	taskID    string
	actorID   string
	label     string
	at        int64
}

func (a boardObserveAttr) ref() BoardObserveAgentRef {
	return BoardObserveAgentRef{ID: a.agentID, Name: a.agentName, Role: a.role, Repo: a.repo, Issue: a.issue, TaskID: a.taskID, Label: a.label}
}

type boardObserveRowScanner interface {
	Scan(dest ...any) error
}

func boardObserveScanAttr(row boardObserveRowScanner) (boardObserveAttr, error) {
	var attr boardObserveAttr
	err := row.Scan(&attr.agentID, &attr.agentName, &attr.role, &attr.rowID, &attr.repo, &attr.issue, &attr.taskID, &attr.actorID, &attr.label, &attr.at)
	return attr, err
}

// ---- activity projection (agents directory, snapshots) ----

// boardObserveActivityCTE projects every visible in-scope attribution row
// (posts, reads as origins, visible quote events) as agent activity rows.
// The selected repo matches either endpoint of a cross-project contact: a
// read outside the selected project counts when it returned posts from it.
func boardObserveActivityCTE(r boardObserveScope) (string, []any) {
	// al: the read links selected by the repo scope, for either-endpoint
	// matching of reads whose origin is elsewhere.
	alSQL, alArgs := boardObserveLinksCTE(r, true, "al")
	posts := boardObservePostsSource("p", "pa", "pp")
	reads := boardObserveReadsSource("r", "ra", "rp")
	quotes := boardObservePostsSource("np", "qa", "qp")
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
		readWhere += " AND (r.repo=? OR EXISTS (SELECT 1 FROM al WHERE al.read_id=r.id))"
		args = append(args, r.repo)
	}
	args = append(args, r.visibleJSON, r.visibleJSON)
	if r.repo != "" {
		quoteWhere += " AND (np.repo=? OR sp.repo=?)"
		args = append(args, r.repo, r.repo)
	}
	cte := fmt.Sprintf("%s,\nact AS (\n\tSELECT agent_id, agent_name, role, repo, issue, task_id, label, at, rank, rowid, pos FROM (\n\t\tSELECT %s AS agent_id, %s AS agent_name, %s AS role, p.repo AS repo, p.issue AS issue,\n\t\t\tp.task_id AS task_id, p.author_label AS label, p.published_at AS at,\n\t\t\t%d AS rank, p.id AS rowid, 0 AS pos\n\t\tFROM board_posts p %s\n\t\tWHERE %s\n\t\tUNION ALL\n\t\tSELECT %s AS agent_id, %s AS agent_name, %s AS role, r.repo AS repo, r.issue AS issue,\n\t\t\tr.task_id AS task_id, r.reader_label AS label, r.read_at AS at,\n\t\t\t%d AS rank, r.id AS rowid, 0 AS pos\n\t\tFROM board_reads r %s\n\t\tWHERE %s\n\t\tUNION ALL\n\t\tSELECT %s AS agent_id, %s AS agent_name, %s AS role, np.repo AS repo, np.issue AS issue,\n\t\t\tnp.task_id AS task_id, np.author_label AS label, np.published_at AS at,\n\t\t\t%d AS rank, np.id AS rowid, q.position AS pos\n\t\tFROM board_quotes q\n\t\tJOIN board_posts np ON np.id=q.post_id\n\t\tJOIN board_posts sp ON sp.id=q.quoted_post_id %s\n\t\tWHERE %s\n\t\t)\n\t)",
		alSQL,
		posts.keyExpr(), posts.nameExpr(), posts.roleCol, boardObserveRankPost, posts.joins(), postWhere,
		reads.keyExpr(), reads.nameExpr(), reads.roleCol, boardObserveRankRead, reads.joins(), readWhere,
		quotes.keyExpr(), quotes.nameExpr(), quotes.roleCol, boardObserveRankQuote, quotes.joins(), quoteWhere)
	return cte, append(alArgs, args...)
}

const boardObserveAgentSnapCols = `snap.agent_id, snap.agent_name, snap.role, snap.repo, snap.issue, snap.task_id, snap.label`

// boardObserveAgentsCTE derives per-agent counts and the representative
// snapshot (latest in-scope activity; at exact instants the read record
// wins) from the activity projection.
func boardObserveAgentsCTE(actSQL string) string {
	return fmt.Sprintf(`%s,
		counts AS (
			SELECT agent_id,
				count(CASE WHEN rank=0 THEN 1 END) AS posts,
				count(CASE WHEN rank=2 THEN 1 END) AS reads,
				count(CASE WHEN rank=1 THEN 1 END) AS quotes
			FROM act GROUP BY agent_id
		),
		top AS (
			SELECT act.*, row_number() OVER (
				PARTITION BY agent_id ORDER BY at DESC, rank DESC, rowid DESC, pos DESC
			) AS rn FROM act
		),
		snap AS (SELECT agent_id, agent_name, role, repo, issue, task_id, label FROM top WHERE rn=1)`,
		actSQL)
}

func boardObserveScanAgent(row boardObserveRowScanner) (BoardObserveAgent, error) {
	var agent BoardObserveAgent
	err := row.Scan(&agent.ID, &agent.Name, &agent.Role, &agent.Repo, &agent.Issue, &agent.TaskID, &agent.Label,
		&agent.Posts, &agent.Reads, &agent.Quotes)
	return agent, err
}

func boardObserveAgentSearchCond(search string) (string, []any) {
	if search == "" {
		return "", nil
	}
	cond := `(instr(lower(snap.agent_name),lower(?))>0 OR instr(lower(snap.agent_id),lower(?))>0 OR instr(lower(snap.label),lower(?))>0)`
	return cond, []any{search, search, search}
}

// BoardObserveAgents lists every visible agent in scope — read-only agents
// included — with counts in the selected range and a representative
// snapshot, ordered by name then stable ID.
func (s *Store) BoardObserveAgents(ctx context.Context, q BoardObserveAgentQuery) (BoardObservePage[BoardObserveAgent], error) {
	page := BoardObservePage[BoardObserveAgent]{Items: []BoardObserveAgent{}}
	r, ok := q.Scope.resolve()
	if !ok {
		return page, nil
	}
	limit := boardObserveLimit(q.Limit)
	actSQL, actArgs := boardObserveActivityCTE(r)
	searchCond, searchArgs := boardObserveAgentSearchCond(q.Search)
	var conds []string
	if searchCond != "" {
		conds = append(conds, searchCond)
	}
	baseArgs := append([]any{}, actArgs...)
	baseArgs = append(baseArgs, searchArgs...)
	// The cursor is validated before any SQL runs: a malformed cursor is a
	// client error (ErrBoardObserveInvalid), never a database round trip.
	pageConds := append([]string{}, conds...)
	var keysetArgs []any
	if q.Cursor != "" {
		fields, err := boardObserveDecodeCursor("ag", q.Cursor)
		if err != nil {
			return page, err
		}
		if len(fields) != 2 {
			return page, fmt.Errorf("%w: cursor", ErrBoardObserveInvalid)
		}
		pageConds = append(pageConds, "(snap.agent_name, snap.agent_id) > (?,?)")
		keysetArgs = []any{fields[0], fields[1]}
	}
	// filteredWhere covers only the view's scope and filters and drives the
	// total: the full count of matching rows, independent of any cursor.
	filteredWhere := ""
	if len(conds) > 0 {
		filteredWhere = " WHERE " + strings.Join(conds, " AND ")
	}
	totalQuery := fmt.Sprintf(`WITH %s SELECT count(*) FROM snap%s`, boardObserveAgentsCTE(actSQL), filteredWhere)
	if err := s.db.QueryRowContext(ctx, totalQuery, baseArgs...).Scan(&page.Total); err != nil {
		return page, fmt.Errorf("board observe agents: %w", err)
	}
	// The keyset predicate narrows only the page SELECT; its bindings follow
	// the filtered args exactly as the page predicates demand.
	pageWhere := ""
	if len(pageConds) > 0 {
		pageWhere = " WHERE " + strings.Join(pageConds, " AND ")
	}
	query := fmt.Sprintf(`WITH %s
		SELECT %s, coalesce(counts.posts,0), coalesce(counts.reads,0), coalesce(counts.quotes,0)
		FROM snap JOIN counts ON counts.agent_id=snap.agent_id%s
		ORDER BY snap.agent_name, snap.agent_id LIMIT ?`,
		boardObserveAgentsCTE(actSQL), boardObserveAgentSnapCols, pageWhere)
	rows, err := s.db.QueryContext(ctx, query, append(append(baseArgs, keysetArgs...), limit)...)
	if err != nil {
		return page, fmt.Errorf("board observe agents: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		agent, err := boardObserveScanAgent(rows)
		if err != nil {
			return page, fmt.Errorf("board observe agents: %w", err)
		}
		page.Items = append(page.Items, agent)
	}
	if err := rows.Err(); err != nil {
		return page, fmt.Errorf("board observe agents: %w", err)
	}
	if len(page.Items) == limit {
		last := page.Items[len(page.Items)-1]
		page.NextCursor = boardObserveEncodeCursor("ag", last.Name, last.ID)
	}
	return page, nil
}

// BoardObserveAgent returns one agent with counts in scope, or ErrNotFound
// when the agent has no visible activity in scope.
func (s *Store) BoardObserveAgent(ctx context.Context, scope BoardObserveScope, agentID string) (BoardObserveAgent, error) {
	r, ok := scope.resolve()
	if !ok {
		return BoardObserveAgent{}, ErrNotFound
	}
	actSQL, actArgs := boardObserveActivityCTE(r)
	query := fmt.Sprintf(`WITH %s
		SELECT %s, coalesce(counts.posts,0), coalesce(counts.reads,0), coalesce(counts.quotes,0)
		FROM snap JOIN counts ON counts.agent_id=snap.agent_id
		WHERE snap.agent_id=?`, boardObserveAgentsCTE(actSQL), boardObserveAgentSnapCols)
	agent, err := boardObserveScanAgent(s.db.QueryRowContext(ctx, query, append(actArgs, agentID)...))
	if errors.Is(err, sql.ErrNoRows) {
		return BoardObserveAgent{}, ErrNotFound
	}
	if err != nil {
		return BoardObserveAgent{}, fmt.Errorf("board observe agent: %w", err)
	}
	return agent, nil
}

// boardObserveRefs resolves representative snapshots for a bounded set of
// agent IDs (the endpoints of one page), under the same scope rules as the
// directory listing.
func (s *Store) boardObserveRefs(ctx context.Context, r boardObserveScope, agentIDs []string) (map[string]BoardObserveAgentRef, error) {
	refs := make(map[string]BoardObserveAgentRef, len(agentIDs))
	if len(agentIDs) == 0 {
		return refs, nil
	}
	actSQL, actArgs := boardObserveActivityCTE(r)
	query := fmt.Sprintf(`WITH %s,
		top AS (
			SELECT act.*, row_number() OVER (
				PARTITION BY agent_id ORDER BY at DESC, rank DESC, rowid DESC, pos DESC
			) AS rn FROM act WHERE agent_id IN (SELECT value FROM json_each(?))
		)
		SELECT agent_id, agent_name, role, repo, issue, task_id, label FROM top WHERE rn=1`, actSQL)
	rows, err := s.db.QueryContext(ctx, query, append(actArgs, boardObserveJSON(agentIDs))...)
	if err != nil {
		return nil, fmt.Errorf("board observe refs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var ref BoardObserveAgentRef
		if err := rows.Scan(&ref.ID, &ref.Name, &ref.Role, &ref.Repo, &ref.Issue, &ref.TaskID, &ref.Label); err != nil {
			return nil, fmt.Errorf("board observe refs: %w", err)
		}
		refs[ref.ID] = ref
	}
	return refs, rows.Err()
}
