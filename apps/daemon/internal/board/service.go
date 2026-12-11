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
	Posts      []store.BoardPost `json:"posts"`
	NextBefore int64             `json:"next_before,omitempty"`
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
	Op     string `json:"op"`
	Body   string `json:"body"`
	Repo   string `json:"repo"`
	Issue  int    `json:"issue"`
	Query  string `json:"query"`
	Limit  int    `json:"limit"`
	Before int64  `json:"before"`
}

// Service holds board sessions and shared store access.
type Service struct {
	db      *store.Store
	managed func(string) bool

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

// Register verifies the identity against trusted store state and returns an
// in-memory bearer credential. The returned release deletes the credential.
func (s *Service) Register(ctx context.Context, id Identity) (string, func(), error) {
	if err := s.verify(ctx, id); err != nil {
		return "", nil, err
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

// verify re-confirms the identity from the store, so permissions track the
// current task/actor/run state rather than registration-time state.
func (s *Service) verify(ctx context.Context, id Identity) error {
	switch id.Role {
	case "lead", "worker":
		actor, err := s.db.Actor(ctx, id.TaskID, id.ActorID)
		if err != nil || actor.TaskID != id.TaskID || actor.Role != id.Role {
			return ErrIdentityGone
		}
		if actor.State != store.ActorIdle && actor.State != store.ActorRunning {
			return ErrIdentityGone
		}
	case "reviewer":
		run, err := s.db.Run(ctx, id.TaskID, id.RunID)
		if err != nil || run.TaskID != id.TaskID || run.Role != "reviewer" {
			return ErrIdentityGone
		}
		if run.Status != "starting" && run.Status != "running" {
			return ErrIdentityGone
		}
	default:
		return ErrIdentityGone
	}
	return nil
}

// authenticated resolves a token to a still-valid identity.
func (s *Service) authenticated(ctx context.Context, token string) (Identity, error) {
	s.mu.Lock()
	id, ok := s.tokens[token]
	s.mu.Unlock()
	if !ok {
		return Identity{}, ErrInvalidToken
	}
	if err := s.verify(ctx, id); err != nil {
		return Identity{}, err
	}
	return id, nil
}

// attribution derives trusted post fields from the task; authentication has
// already verified the actor/run.
func (s *Service) attribution(ctx context.Context, id Identity) (repo string, issue int, err error) {
	task, err := s.db.Task(ctx, id.TaskID)
	if err != nil {
		return "", 0, ErrIdentityGone
	}
	return task.Repo, task.IssueNumber, nil
}

// postResult carries only the assigned post ID, matching the HTTP response.
type postResult struct {
	ID int64 `json:"id"`
}

// Handle authenticates the token, then dispatches the shared read/post logic.
// The raw payload is a JSON-encoded request.
func (s *Service) Handle(ctx context.Context, token string, raw json.RawMessage) (any, error) {
	id, err := s.authenticated(ctx, token)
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
	repo, issue, err := s.attribution(ctx, id)
	if err != nil {
		return nil, err
	}
	switch req.Op {
	case "post":
		return s.post(ctx, id, repo, issue, req.Body)
	case "read":
		return s.read(ctx, repo, req)
	default:
		return nil, fmt.Errorf("%w: operation", ErrBadRequest)
	}
}

func (s *Service) post(ctx context.Context, id Identity, repo string, issue int, body string) (postResult, error) {
	if len(body) == 0 || len(body) > maxBodyBytes || !utf8.ValidString(body) {
		return postResult{}, ErrBadBody
	}
	authorID := id.ActorID
	if id.Role == "reviewer" {
		authorID = strconv.FormatInt(id.RunID, 10)
	}
	post, err := s.db.InsertBoardPost(ctx, store.BoardPost{
		Body:       body,
		Repo:       repo,
		Issue:      issue,
		TaskID:     id.TaskID,
		AuthorRole: id.Role,
		AuthorID:   authorID,
	})
	if err != nil {
		return postResult{}, fmt.Errorf("%w: SQLite write failed", ErrInternal)
	}
	return postResult{ID: post.ID}, nil
}

func (s *Service) read(ctx context.Context, defaultRepo string, req request) (Page, error) {
	repo := req.Repo
	if repo == "" {
		repo = defaultRepo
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
	posts, err := s.db.BoardPosts(ctx, store.BoardQuery{
		Repo:   repo,
		Issue:  req.Issue,
		Query:  req.Query,
		Limit:  limit + 1,
		Before: req.Before,
	})
	if err != nil {
		return Page{}, fmt.Errorf("%w: SQLite read failed", ErrInternal)
	}
	page := Page{Posts: posts}
	if len(posts) > limit {
		page.Posts = posts[:limit]
		page.NextBefore = posts[limit-1].ID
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
	id, err := s.authenticated(ctx, token)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	repo, issue, err := s.attribution(ctx, id)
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
		page, err := s.read(ctx, repo, req)
		s.serveResult(w, r, page, err)
	case http.MethodPost:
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
		res, err := s.post(ctx, id, repo, issue, string(raw))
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
	_ = json.NewEncoder(w).Encode(result)
}
