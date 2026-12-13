// Package board implements the coordination board: verified daemon actors
// publish and read plain-text posts. Credentials are in-memory only; the
// service is stateless across restarts and re-authenticates every call
// against trusted store state.
package board

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	maxBodyBytes = 65536
	defaultLimit = 20
	maxLimit     = 100
	maxQuotes    = 20
)

// Identity names the verified source of a board session. Role is "lead",
// "worker" or "reviewer"; RunID applies to reviewer sessions.
type Identity struct {
	TaskID  string
	Role    string
	ActorID string
	RunID   int64
}

// Page is one read result. NextBefore is the exclusive cursor for the next,
// older page; zero when exhausted.
type Page struct {
	Posts      []readPost `json:"posts"`
	NextBefore int64      `json:"next_before,omitempty"`

	deliver func()
}

func (page Page) Delivered() {
	if page.deliver != nil {
		page.deliver()
	}
}

type readPost struct {
	AuthorDisplay string             `json:"author_display"`
	Quotes        []store.BoardQuote `json:"quotes,omitempty"`
	store.BoardPost
}

// Bounded, phase-specific errors. Underlying database or internal causes are
// never exposed; raw inputs and credentials must not appear in messages.
var (
	ErrInvalidToken  = errors.New("board: credential invalid or released")
	ErrIdentityGone  = errors.New("board: identity no longer active")
	ErrBadRequest    = errors.New("board: malformed request")
	ErrBadBody       = errors.New("board: post body must be 1..65536 UTF-8 bytes")
	ErrRepoForbidden = errors.New("board: repo is not managed by this daemon")
	ErrInternal      = errors.New("board: internal error")
)

type request struct {
	Op       string  `json:"op"`
	Mine     bool    `json:"mine"`
	Worker   string  `json:"worker"`
	Body     string  `json:"body"`
	QuoteIDs []int64 `json:"quote_ids"`
	Repo     string  `json:"repo"`
	Issue    int     `json:"issue"`
	Query    string  `json:"query"`
	Limit    int     `json:"limit"`
	Before   int64   `json:"before"`
}

// Service holds board sessions and shared store access.
type Service struct {
	db      *store.Store
	managed func(string) bool

	onRead func(Identity, store.BoardOrigin, string, int, string, []int64)

	mu     sync.Mutex
	tokens map[string]Identity
}

// New builds a board service over the store. managed decides which repos may
// be read explicitly.
func New(db *store.Store, managed func(string) bool) *Service {
	if managed == nil {
		managed = func(string) bool { return false }
	}
	return &Service{db: db, managed: managed, tokens: make(map[string]Identity)}
}

// Register records a structurally valid, trusted server-provided session
// identity in memory without store I/O, returning a bearer credential;
// release revokes the credential.
func (s *Service) Register(ctx context.Context, id Identity) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	switch id.Role {
	case "lead", "worker":
		if id.TaskID == "" || id.ActorID == "" || id.RunID != 0 {
			return "", nil, ErrIdentityGone
		}
	case "reviewer":
		if id.TaskID == "" || id.ActorID != "" || id.RunID <= 0 {
			return "", nil, ErrIdentityGone
		}
	default:
		return "", nil, ErrIdentityGone
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, ErrInternal
	}
	token := hex.EncodeToString(raw)
	s.mu.Lock()
	s.tokens[token] = id
	s.mu.Unlock()
	release := func() {
		s.mu.Lock()
		delete(s.tokens, token)
		s.mu.Unlock()
	}
	return token, release, nil
}

// authenticated resolves a token to a still-valid identity plus the
// trusted origin of its task, via a single projected lookup.
func (s *Service) authenticated(ctx context.Context, token string) (Identity, store.BoardOrigin, error) {
	s.mu.Lock()
	id, ok := s.tokens[token]
	s.mu.Unlock()
	if !ok {
		return Identity{}, store.BoardOrigin{}, ErrInvalidToken
	}
	origin, err := s.db.BoardOrigin(ctx, id.TaskID, id.Role, id.ActorID, id.RunID)
	if err != nil {
		return Identity{}, store.BoardOrigin{}, ErrIdentityGone
	}
	return id, origin, nil
}

// postResult carries only the assigned post ID, matching the HTTP response.
type postResult struct {
	ID int64 `json:"id"`
}

// Handle authenticates the token, then dispatches the shared read/post logic.
// The raw payload is a JSON-encoded request.
func (s *Service) Handle(ctx context.Context, token string, raw json.RawMessage) (any, error) {
	id, origin, err := s.authenticated(ctx, token)
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(raw) {
		return nil, fmt.Errorf("%w: payload", ErrBadRequest)
	}
	var req request
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, fmt.Errorf("%w: payload", ErrBadRequest)
	}
	switch req.Op {
	case "post":
		return s.post(ctx, id, origin, req.Body, req.QuoteIDs)
	case "read":
		return s.read(ctx, id, origin, req)
	default:
		return nil, fmt.Errorf("%w: operation", ErrBadRequest)
	}
}

func (id Identity) boardID() string {
	if id.Role == "reviewer" {
		return strconv.FormatInt(id.RunID, 10)
	}
	return id.ActorID
}

func (s *Service) post(ctx context.Context, id Identity, origin store.BoardOrigin, body string, quoteIDs []int64) (postResult, error) {
	if len(body) == 0 || len(body) > maxBodyBytes || !utf8.ValidString(body) {
		return postResult{}, ErrBadBody
	}
	if len(quoteIDs) > maxQuotes {
		return postResult{}, fmt.Errorf("%w: at most %d quotes per post", ErrBadRequest, maxQuotes)
	}
	for _, source := range quoteIDs {
		if source <= 0 {
			return postResult{}, fmt.Errorf("%w: quote requires a positive post ID", ErrBadRequest)
		}
	}
	post, err := s.db.InsertBoardPostWithQuotes(ctx, store.BoardPost{
		Body:        body,
		Repo:        origin.Repo,
		Issue:       origin.Issue,
		TaskID:      id.TaskID,
		AuthorRole:  id.Role,
		AuthorLabel: origin.AuthorLabel,
		AuthorID:    id.boardID(),
	}, quoteIDs, s.managed)
	if errors.Is(err, store.ErrBoardQuoteUnavailable) {
		return postResult{}, fmt.Errorf("%w: %s", ErrBadRequest, err)
	}
	if err != nil {
		return postResult{}, fmt.Errorf("%w: SQLite write failed", ErrInternal)
	}
	return postResult{ID: post.ID}, nil
}

func (s *Service) read(ctx context.Context, id Identity, origin store.BoardOrigin, req request) (Page, error) {
	repo := req.Repo
	if repo == "" {
		repo = origin.Repo
	} else if !s.managed(repo) {
		return Page{}, ErrRepoForbidden
	}
	if req.Issue < 0 || req.Limit < 0 || req.Before < 0 {
		return Page{}, fmt.Errorf("%w: query", ErrBadRequest)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	query := store.BoardQuery{
		Repo:   repo,
		Issue:  req.Issue,
		Query:  req.Query,
		Limit:  limit + 1,
		Before: req.Before,
	}
	if req.Mine {
		query.AuthorRole, query.AuthorID = id.Role, id.boardID()
	}
	if req.Worker != "" {
		if req.Mine || id.Role != "lead" || repo != origin.Repo {
			return Page{}, fmt.Errorf("%w: --worker requires a Lead in the current project and cannot combine with --mine", ErrBadRequest)
		}
		query.WorkerIdentity = req.Worker
	}
	posts, err := s.db.BoardPosts(ctx, query)
	if err != nil {
		return Page{}, fmt.Errorf("%w: SQLite read failed", ErrInternal)
	}
	var page Page
	if len(posts) > limit {
		posts = posts[:limit]
		page.NextBefore = posts[limit-1].ID
	}
	ids := make([]int64, 0, len(posts))
	for _, post := range posts {
		ids = append(ids, post.ID)
	}
	quotes, err := s.db.BoardQuotes(ctx, ids)
	if err != nil {
		return Page{}, fmt.Errorf("%w: SQLite quote read failed", ErrInternal)
	}
	page.Posts = make([]readPost, 0, len(posts))
	for _, post := range posts {
		display := post.AuthorLabel
		if display == "" {
			display = post.AuthorID
		}
		entry := readPost{AuthorDisplay: display, BoardPost: post}
		for _, quote := range quotes[post.ID] {
			if strings.EqualFold(quote.Repo, origin.Repo) || s.managed(quote.Repo) {
				entry.Quotes = append(entry.Quotes, quote)
			}
		}
		page.Posts = append(page.Posts, entry)
	}
	if s.onRead != nil {
		deliver := s.onRead
		page.deliver = func() { deliver(id, origin, repo, req.Issue, req.Query, ids) }
	}
	return page, nil
}

// ServeHTTP exposes the board over HTTP, trusting the Bearer credential.
// Errors are reported with bounded, phase-specific messages only.
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	token := strings.TrimPrefix(auth, "Bearer ")
	if token == "" || token == auth {
		http.Error(w, ErrInvalidToken.Error(), http.StatusUnauthorized)
		return
	}
	ctx := r.Context()
	id, origin, err := s.authenticated(ctx, token)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		params := r.URL.Query()
		req := request{Op: "read", Repo: params.Get("repo"), Query: params.Get("q")}
		if v := params.Get("issue"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				http.Error(w, ErrBadRequest.Error(), http.StatusBadRequest)
				return
			}
			req.Issue = n
		}
		if v := params.Get("limit"); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				http.Error(w, ErrBadRequest.Error(), http.StatusBadRequest)
				return
			}
			req.Limit = n
		}
		if v := params.Get("before"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				http.Error(w, ErrBadRequest.Error(), http.StatusBadRequest)
				return
			}
			req.Before = n
		}
		page, err := s.read(ctx, id, origin, req)
		s.serveResult(w, r, page, err)
	case http.MethodPost:
		params, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			http.Error(w, "board: malformed post query or quote", http.StatusBadRequest)
			return
		}
		var quoteIDs []int64
		for _, value := range params["quote"] {
			source, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				http.Error(w, "board: quote requires a positive post ID", http.StatusBadRequest)
				return
			}
			quoteIDs = append(quoteIDs, source)
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				http.Error(w, ErrBadBody.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, ErrBadRequest.Error(), http.StatusBadRequest)
			return
		}
		res, err := s.post(ctx, id, origin, string(raw), quoteIDs)
		s.serveResult(w, r, res, err)
	default:
		http.Error(w, "board: method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Service) serveResult(w http.ResponseWriter, r *http.Request, result any, err error) {
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrInvalidToken) || errors.Is(err, ErrIdentityGone) {
			status = http.StatusUnauthorized
		} else if errors.Is(err, ErrRepoForbidden) {
			status = http.StatusForbidden
		} else if errors.Is(err, ErrInternal) {
			status = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodPost {
		w.WriteHeader(http.StatusCreated)
	}
	if err := json.NewEncoder(w).Encode(result); err == nil {
		if page, ok := result.(Page); ok {
			page.Delivered()
		}
	}
}
