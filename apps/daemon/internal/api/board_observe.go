package api

// Read-only board observation over the existing Control API (issue #484).
//
// The handlers below expose the committed BoardObserve read models to the
// Web Console and ordinary control callers. They reuse the existing
// authentication — machine bearer or console session cookie, explicit
// bearer first — and never recognize Agent board session credentials:
// those stay valid only on the separate Agent channel /api/v1/board/posts,
// which this file does not touch and whose routing is unchanged.
//
// Visibility is the injected managed-repo allowlist (the live committed
// baseline, the same case-insensitive membership the board service
// enforces), applied by the store before any projection. Observation never
// writes: no board mutation, no retries, no reconciliation, and no
// scheduling or discovery I/O. It observes persisted history unchanged
// while board collection (board_enabled) is off.
//
// Inputs are bounded here before the store sees them. Every failure answers
// with the plain error envelope naming the phase plus a safe, bounded,
// single-line cause — never the raw query, SQL, secrets, paths or any echo
// of the offending value. Missing and invisible resources are the same 404,
// so existence never leaks. The /api/v1/board/observe/ prefix is served
// no-store: observation payloads are authorized, per-caller private reads
// with no caching semantics.

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// Boundary budgets for observation query parameters. They bound absurd
// inputs before the store runs; ordinary values are far smaller.
const (
	boardObserveMaxRepoBytes   = 256
	boardObserveMaxSearchBytes = 512
	boardObserveMaxAgentBytes  = 512
	boardObserveMaxCursorBytes = 2048
	boardObserveMaxCutoffBytes = 256
)

// boardObserveList carries the shared bounded list parameters of one view.
type boardObserveList struct {
	scope  store.BoardObserveScope
	cursor string
	limit  int
}

// boardObserveScope resolves the visible allowlist for one request. The
// injected allowlist is read per request, so a hot reload moves observation
// visibility with the committed baseline. Nil wiring or an empty list
// yields an empty allowlist: the store answers every view with empty
// results and every detail with ErrNotFound.
func (s *server) boardObserveScope(repo string) store.BoardObserveScope {
	var visible []string
	if s.opts.BoardObserveRepos != nil {
		visible = s.opts.BoardObserveRepos()
	}
	return store.BoardObserveScope{Visible: visible, Repo: repo}
}

// boardObserveInvalid writes the view-named 400 for one specific cause. The
// cause is a fixed single line that never echoes the offending input.
func boardObserveInvalid(w http.ResponseWriter, view, cause string) {
	writeError(w, http.StatusBadRequest, "invalid_request", "board observe "+view+": "+cause)
}

// boardObserveBounded rejects a text parameter over the boundary budget.
func boardObserveBounded(w http.ResponseWriter, view, name, value string, max int) (string, bool) {
	if len(value) > max {
		boardObserveInvalid(w, view, name+" is too long")
		return "", false
	}
	return value, true
}

// boardObserveOneOf validates an enum query parameter at the boundary; the
// empty value means the documented default. The store re-validates.
func boardObserveOneOf(w http.ResponseWriter, view, name, value string, allowed ...string) (string, bool) {
	if value == "" {
		return "", true
	}
	for _, candidate := range allowed {
		if value == candidate {
			return value, true
		}
	}
	boardObserveInvalid(w, view, "invalid "+name)
	return "", false
}

// boardObserveBegin bounds the shared list parameters before the store: the
// repo stays a plain allowlist key, the cursor an opaque token and the limit
// must parse as an integer (the store applies the 30 default and 100 cap).
func (s *server) boardObserveBegin(w http.ResponseWriter, r *http.Request, view string) (boardObserveList, bool) {
	query := r.URL.Query()
	repo, ok := boardObserveBounded(w, view, "repo parameter", query.Get("repo"), boardObserveMaxRepoBytes)
	if !ok {
		return boardObserveList{}, false
	}
	cursor, ok := boardObserveBounded(w, view, "cursor", query.Get("cursor"), boardObserveMaxCursorBytes)
	if !ok {
		return boardObserveList{}, false
	}
	limit := 0
	if raw := query.Get("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil {
			boardObserveInvalid(w, view, "limit must be an integer")
			return boardObserveList{}, false
		}
		limit = parsed
	}
	return boardObserveList{scope: s.boardObserveScope(repo), cursor: cursor, limit: limit}, true
}

// boardObservePathID parses a positive integer path identifier. The raw
// value is never echoed back.
func boardObservePathID(w http.ResponseWriter, view, raw string) (int64, bool) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		boardObserveInvalid(w, view, view+" ID must be a positive integer")
		return 0, false
	}
	return id, true
}

// writeBoardObserveError maps store failures onto the plain error envelope.
// Invalid queries and invisible or missing resources are fixed responses
// that never echo input or leak existence; anything else keeps the store's
// phase plus its redacted, bounded, single-line cause.
func (s *server) writeBoardObserveError(w http.ResponseWriter, view string, err error) {
	switch {
	case errors.Is(err, store.ErrBoardObserveInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", "board observe "+view+": invalid parameters or cursor")
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", github.SummarizeDiagnostic(err.Error()))
	}
}

// ---- wire projection ----
//
// The store wire types mirror the API shapes except for one detail: the
// Console parser defines issue as a positive integer or null, while Go's
// committed int serializes an absent issue as 0. The projections below move
// that boundary concern out of the store.

// boardObserveIssue projects the wire issue field: zero and negative stored
// values serialize as null.
func boardObserveIssue(issue int) any {
	if issue > 0 {
		return issue
	}
	return nil
}

type boardObserveWireRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Role   string `json:"role"`
	Repo   string `json:"repo"`
	Issue  any    `json:"issue"`
	TaskID string `json:"task_id"`
	Label  string `json:"label"`
}

type boardObserveWireAgent struct {
	boardObserveWireRef
	Posts  int64 `json:"posts"`
	Reads  int64 `json:"reads"`
	Quotes int64 `json:"quotes"`
}

type boardObserveWirePostRef struct {
	ID          int64               `json:"id"`
	Author      boardObserveWireRef `json:"author"`
	PublishedAt time.Time           `json:"published_at"`
}

type boardObserveWirePost struct {
	ID            int64               `json:"id"`
	Author        boardObserveWireRef `json:"author"`
	PublishedAt   time.Time           `json:"published_at"`
	Body          string              `json:"body"`
	BodyTruncated bool                `json:"body_truncated"`
	Readers       int64               `json:"readers"`
}

type boardObserveWireEdge struct {
	From          boardObserveWireRef `json:"from"`
	To            boardObserveWireRef `json:"to"`
	Reads         int64               `json:"reads"`
	DistinctPosts int64               `json:"distinct_posts"`
	ReturnedPosts int64               `json:"returned_posts"`
	Quotes        int64               `json:"quotes"`
}

type boardObserveWireEvent struct {
	EventKey      string                    `json:"event_key"`
	Kind          string                    `json:"kind"`
	At            time.Time                 `json:"at"`
	Actor         boardObserveWireRef       `json:"actor"`
	Post          *boardObserveWirePostRef  `json:"post,omitempty"`
	ReadID        int64                     `json:"read_id,omitempty"`
	ReturnedPosts []boardObserveWirePostRef `json:"returned_posts"`
	Target        *boardObserveWirePostRef  `json:"target,omitempty"`
}

type boardObserveWirePage[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
	Total      int64  `json:"total"`
}

func boardObserveRefOf(ref store.BoardObserveAgentRef) boardObserveWireRef {
	return boardObserveWireRef{
		ID: ref.ID, Name: ref.Name, Role: ref.Role, Repo: ref.Repo,
		Issue: boardObserveIssue(ref.Issue), TaskID: ref.TaskID, Label: ref.Label,
	}
}

func boardObserveAgentOf(agent store.BoardObserveAgent) boardObserveWireAgent {
	return boardObserveWireAgent{
		boardObserveWireRef: boardObserveRefOf(agent.BoardObserveAgentRef),
		Posts:               agent.Posts, Reads: agent.Reads, Quotes: agent.Quotes,
	}
}

func boardObservePostRefOf(ref store.BoardObservePostRef) boardObserveWirePostRef {
	return boardObserveWirePostRef{ID: ref.ID, Author: boardObserveRefOf(ref.Author), PublishedAt: ref.PublishedAt}
}

func boardObservePostOf(post store.BoardObservePost) boardObserveWirePost {
	return boardObserveWirePost{
		ID: post.ID, Author: boardObserveRefOf(post.Author), PublishedAt: post.PublishedAt,
		Body: post.Body, BodyTruncated: post.BodyTruncated, Readers: post.Readers,
	}
}

func boardObserveEdgeOf(edge store.BoardObserveEdge) boardObserveWireEdge {
	return boardObserveWireEdge{
		From: boardObserveRefOf(edge.From), To: boardObserveRefOf(edge.To),
		Reads: edge.Reads, DistinctPosts: edge.DistinctPosts, ReturnedPosts: edge.ReturnedPosts, Quotes: edge.Quotes,
	}
}

func boardObserveEventOf(event store.BoardObserveEvent) boardObserveWireEvent {
	// Arrays are always non-nil on the wire: post and quote events carry no
	// returned posts at all.
	wire := boardObserveWireEvent{
		EventKey: event.EventKey, Kind: event.Kind, At: event.At, ReadID: event.ReadID,
		Actor:         boardObserveRefOf(event.Actor),
		ReturnedPosts: make([]boardObserveWirePostRef, 0, len(event.ReturnedPosts)),
	}
	for _, ref := range event.ReturnedPosts {
		wire.ReturnedPosts = append(wire.ReturnedPosts, boardObservePostRefOf(ref))
	}
	if event.Post != nil {
		post := boardObservePostRefOf(*event.Post)
		wire.Post = &post
	}
	if event.Target != nil {
		target := boardObservePostRefOf(*event.Target)
		wire.Target = &target
	}
	return wire
}

func boardObservePageOf[T any, W any](page store.BoardObservePage[T], item func(T) W) boardObserveWirePage[W] {
	wire := boardObserveWirePage[W]{Items: make([]W, 0, len(page.Items)), NextCursor: page.NextCursor, Total: page.Total}
	for _, value := range page.Items {
		wire.Items = append(wire.Items, item(value))
	}
	return wire
}

// ---- handlers ----

// handleBoardObserveProjects lists the visible repos that carry board
// activity, as a plain JSON array of repo name strings in the allowlist's
// own spelling, without any remote query.
func (s *server) handleBoardObserveProjects(w http.ResponseWriter, r *http.Request) {
	projects, err := s.store.BoardObserveProjects(r.Context(), s.boardObserveScope(""))
	if err != nil {
		s.writeBoardObserveError(w, "projects", err)
		return
	}
	writeJSON(w, http.StatusOK, projects)
}

// handleBoardObserveAgents lists the observable agent directory with counts
// and representative snapshots, optional free-text search and keyset
// pagination.
func (s *server) handleBoardObserveAgents(w http.ResponseWriter, r *http.Request) {
	params, ok := s.boardObserveBegin(w, r, "agents")
	if !ok {
		return
	}
	search, ok := boardObserveBounded(w, "agents", "search text", r.URL.Query().Get("q"), boardObserveMaxSearchBytes)
	if !ok {
		return
	}
	page, err := s.store.BoardObserveAgents(r.Context(), store.BoardObserveAgentQuery{
		Scope: params.scope, Search: search, Cursor: params.cursor, Limit: params.limit,
	})
	if err != nil {
		s.writeBoardObserveError(w, "agents", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePageOf(page, boardObserveAgentOf))
}

// handleBoardObserveAgent returns one agent with counts in scope. Agents
// without visible activity report the same 404 as unknown IDs.
func (s *server) handleBoardObserveAgent(w http.ResponseWriter, r *http.Request) {
	repo, ok := boardObserveBounded(w, "agent", "repo parameter", r.URL.Query().Get("repo"), boardObserveMaxRepoBytes)
	if !ok {
		return
	}
	agentID, ok := boardObserveBounded(w, "agent", "agent ID", r.PathValue("id"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	agent, err := s.store.BoardObserveAgent(r.Context(), s.boardObserveScope(repo), agentID)
	if err != nil {
		s.writeBoardObserveError(w, "agent", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObserveAgentOf(agent))
}

// handleBoardObserveEdges lists directed agent-pair edges with optional
// agent/peer/direction/kind filters and the inclusive event-key cutoff for
// replay.
func (s *server) handleBoardObserveEdges(w http.ResponseWriter, r *http.Request) {
	params, ok := s.boardObserveBegin(w, r, "edges")
	if !ok {
		return
	}
	query := r.URL.Query()
	agent, ok := boardObserveBounded(w, "edges", "agent parameter", query.Get("agent"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	peer, ok := boardObserveBounded(w, "edges", "peer parameter", query.Get("peer"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	if peer != "" && agent == "" {
		boardObserveInvalid(w, "edges", "peer requires agent")
		return
	}
	kind, ok := boardObserveOneOf(w, "edges", "kind", query.Get("kind"), "read", "quote")
	if !ok {
		return
	}
	direction, ok := boardObserveOneOf(w, "edges", "direction", query.Get("direction"), "in", "out")
	if !ok {
		return
	}
	through, ok := boardObserveBounded(w, "edges", "cutoff", query.Get("through"), boardObserveMaxCutoffBytes)
	if !ok {
		return
	}
	page, err := s.store.BoardObserveEdges(r.Context(), store.BoardObserveEdgeQuery{
		Scope: params.scope, Agent: agent, Peer: peer, Direction: direction, Kind: kind, Through: through,
		Cursor: params.cursor, Limit: params.limit,
	})
	if err != nil {
		s.writeBoardObserveError(w, "edges", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePageOf(page, boardObserveEdgeOf))
}

// handleBoardObserveEvents lists events in the stable server order with
// optional agent/peer/kind/direction filters and asc|desc time order.
func (s *server) handleBoardObserveEvents(w http.ResponseWriter, r *http.Request) {
	params, ok := s.boardObserveBegin(w, r, "events")
	if !ok {
		return
	}
	query := r.URL.Query()
	agent, ok := boardObserveBounded(w, "events", "agent parameter", query.Get("agent"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	peer, ok := boardObserveBounded(w, "events", "peer parameter", query.Get("peer"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	if peer != "" && agent == "" {
		boardObserveInvalid(w, "events", "peer requires agent")
		return
	}
	kind, ok := boardObserveOneOf(w, "events", "kind", query.Get("kind"), "post", "read", "quote")
	if !ok {
		return
	}
	direction, ok := boardObserveOneOf(w, "events", "direction", query.Get("direction"), "own", "incoming")
	if !ok {
		return
	}
	if direction != "" && agent == "" {
		boardObserveInvalid(w, "events", "direction requires agent")
		return
	}
	sort, ok := boardObserveOneOf(w, "events", "sort", query.Get("sort"), "asc", "desc")
	if !ok {
		return
	}
	page, err := s.store.BoardObserveEvents(r.Context(), store.BoardObserveEventQuery{
		Scope: params.scope, Agent: agent, Peer: peer, Kind: kind, Direction: direction, Sort: sort,
		Cursor: params.cursor, Limit: params.limit,
	})
	if err != nil {
		s.writeBoardObserveError(w, "events", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePageOf(page, boardObserveEventOf))
}

// handleBoardObserveRead returns one read as an event with every visible
// returned post in the actual position order — the explicit original
// detail, without the selected-project filter. Missing and invisible reads
// are the same 404.
func (s *server) handleBoardObserveRead(w http.ResponseWriter, r *http.Request) {
	readID, ok := boardObservePathID(w, "read", r.PathValue("id"))
	if !ok {
		return
	}
	event, err := s.store.BoardObserveRead(r.Context(), s.boardObserveScope(""), readID)
	if err != nil {
		s.writeBoardObserveError(w, "read", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObserveEventOf(event))
}

// handleBoardObservePosts lists visible posts with bounded body previews,
// trusted-identity search and newest|oldest|readers ordering.
func (s *server) handleBoardObservePosts(w http.ResponseWriter, r *http.Request) {
	params, ok := s.boardObserveBegin(w, r, "posts")
	if !ok {
		return
	}
	query := r.URL.Query()
	agent, ok := boardObserveBounded(w, "posts", "agent parameter", query.Get("agent"), boardObserveMaxAgentBytes)
	if !ok {
		return
	}
	search, ok := boardObserveBounded(w, "posts", "search text", query.Get("q"), boardObserveMaxSearchBytes)
	if !ok {
		return
	}
	sort, ok := boardObserveOneOf(w, "posts", "sort", query.Get("sort"), "newest", "oldest", "readers")
	if !ok {
		return
	}
	page, err := s.store.BoardObservePosts(r.Context(), store.BoardObservePostQuery{
		Scope: params.scope, Agent: agent, Search: search, Sort: sort, Cursor: params.cursor, Limit: params.limit,
	})
	if err != nil {
		s.writeBoardObserveError(w, "posts", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePageOf(page, boardObservePostOf))
}

// handleBoardObservePost returns one visible post with its full body. The
// selected repo stays navigation context; missing and invisible posts are
// the same 404.
func (s *server) handleBoardObservePost(w http.ResponseWriter, r *http.Request) {
	repo, ok := boardObserveBounded(w, "post", "repo parameter", r.URL.Query().Get("repo"), boardObserveMaxRepoBytes)
	if !ok {
		return
	}
	postID, ok := boardObservePathID(w, "post", r.PathValue("id"))
	if !ok {
		return
	}
	post, err := s.store.BoardObservePost(r.Context(), s.boardObserveScope(repo), postID)
	if err != nil {
		s.writeBoardObserveError(w, "post", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePostOf(post))
}

// handleBoardObservePostEvents lists the events anchored at one post per
// kind: before (the author session's prior reads), readers (actual later
// reads that included the post) and quotes (explicit links, self included).
func (s *server) handleBoardObservePostEvents(w http.ResponseWriter, r *http.Request) {
	params, ok := s.boardObserveBegin(w, r, "post events")
	if !ok {
		return
	}
	kind := r.URL.Query().Get("kind")
	switch kind {
	case "before", "readers", "quotes":
	default:
		boardObserveInvalid(w, "post events", "kind must be before, readers, or quotes")
		return
	}
	sort, ok := boardObserveOneOf(w, "post events", "sort", r.URL.Query().Get("sort"), "asc", "desc")
	if !ok {
		return
	}
	postID, ok := boardObservePathID(w, "post", r.PathValue("id"))
	if !ok {
		return
	}
	page, err := s.store.BoardObservePostEvents(r.Context(), store.BoardObservePostEventQuery{
		Scope: params.scope, PostID: postID, Kind: kind, Sort: sort, Cursor: params.cursor, Limit: params.limit,
	})
	if err != nil {
		s.writeBoardObserveError(w, "post events", err)
		return
	}
	writeJSON(w, http.StatusOK, boardObservePageOf(page, boardObserveEventOf))
}
