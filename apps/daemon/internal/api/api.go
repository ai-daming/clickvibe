// Package api implements the local control HTTP API and SSE stream for the
// clickvibe daemon. All routes require bearer-token auth (constant-time
// comparison), and mutating endpoints support durable idempotency keys.
package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// ErrInvalid signals malformed client input; it maps to HTTP 400.
var ErrInvalid = errors.New("invalid request")

// Options configures the control API. All function fields are injected by the
// daemon wiring so this package stays free of business logic.
type Options struct {
	Store *store.Store

	Token              string
	NodeID             string
	Version            string
	MaxConcurrentTasks int
	LogRoot            string

	// Wake is invoked after a successful node-level mutation commits so the
	// scheduler performs an immediate admission pass. It must never block.
	Wake func()
	// ActiveRunners optionally overrides the node-info runner count; callers
	// fall back to the database slot count when unset.
	ActiveRunners   func(context.Context) (int, error)
	RequestShutdown func()

	Backends    func() map[string]bool
	Repos       func(context.Context) ([]config.Repo, error)
	Repo        func(context.Context, string) (config.Repo, string, error)
	UpdateRepo  func(context.Context, *store.Tx, string, string, []byte) (config.Repo, string, error)
	RequestScan func(repo string)
	ApplyAction func(context.Context, *store.Tx, string, string, []byte) (store.Task, error)
	Stats       func(context.Context, time.Duration) (any, error)
}

type server struct {
	opts  Options
	store *store.Store
}

// New builds the control API http.Handler.
func New(opts Options) http.Handler {
	s := &server{opts: opts, store: opts.Store}

	mux := http.NewServeMux()
	paths := http.NewServeMux()
	registeredPaths := make(map[string]struct{})
	register := func(pattern string, handler http.HandlerFunc) {
		mux.HandleFunc(pattern, s.auth(handler))
		_, path, _ := strings.Cut(pattern, " ")
		if _, exists := registeredPaths[path]; !exists {
			paths.HandleFunc(path, http.NotFound)
			registeredPaths[path] = struct{}{}
		}
	}
	register("GET /api/v1/node/info", s.handleNodeInfo)
	register("PUT /api/v1/node/config", s.handlePutNodeConfig)
	register("POST /api/v1/node/drain", s.handleNodeDrain)
	register("POST /api/v1/node/undrain", s.handleNodeUndrain)
	register("POST /api/v1/node/shutdown", s.handleNodeShutdown)
	register("GET /api/v1/repos/{owner}/{repo}/config", s.handleGetRepoConfig)
	register("PUT /api/v1/repos/{owner}/{repo}/config", s.handlePutRepoConfig)
	register("POST /api/v1/discovery/scan", s.handleDiscoveryScan)
	register("GET /api/v1/tasks", s.handleListTasks)
	register("GET /api/v1/tasks/{id}", s.handleGetTask)
	register("GET /api/v1/tasks/{id}/actors", s.handleTaskActors)
	register("GET /api/v1/tasks/{id}/runs", s.handleGetTaskRuns)
	register("GET /api/v1/tasks/{id}/runs/{run_id}/logs", s.handleRunLogs)
	register("POST /api/v1/tasks/{id}/reply", s.taskAction("reply"))
	register("POST /api/v1/tasks/{id}/steer", s.taskAction("steer"))
	register("POST /api/v1/tasks/{id}/actions/{action}", s.handleTaskAction)
	register("GET /api/v1/events/stream", s.handleEventsStream)
	register("GET /api/v1/stats", s.handleStats)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The path-only lookup distinguishes unknown paths from method
		// mismatches. The main mux still owns dispatch, Allow headers and HEAD.
		if _, pattern := paths.Handler(r); pattern == "" {
			writeError(w, http.StatusNotFound, "not_found", "resource not found")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// auth enforces bearer-token authentication with constant-time comparison.
func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		tok := bearerToken(r)
		if !constantTimeEqual(tok, s.opts.Token) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
			return
		}
		next(w, r)
	}
}

// constantTimeEqual compares secrets by hashing both sides first, so the
// comparison time does not leak prefix matches.
func constantTimeEqual(provided, expected string) bool {
	if provided == "" || expected == "" {
		return false
	}
	hp := sha256.Sum256([]byte(provided))
	he := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(hp[:], he[:]) == 1
}

// mapError converts domain errors into HTTP responses. Internal details are
// never echoed to the client.
func (s *server) mapError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	case errors.Is(err, errIdempotencyMismatch):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", "key was already used for a different request")
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "state or configuration changed")
	case errors.Is(err, ErrInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid request")
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) {
		return strings.TrimSpace(h[len(prefix):])
	}
	return ""
}

func hashPayload(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
