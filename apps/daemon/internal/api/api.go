// Package api implements the local control HTTP API and SSE stream for the
// clickvibe daemon. Control routes accept a bearer token (constant-time
// comparison) or a web session cookie, the /api/v1/auth endpoints manage web
// setup, login and sessions without bearer credentials, and mutating
// endpoints support durable idempotency keys.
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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/codehost"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intake"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/webauth"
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

	// Now optionally overrides the wall clock used for web session expiry,
	// renewal and login rate limiting. Nil means time.Now.
	Now func() time.Time

	// Wake signals the scheduler after relevant control API mutations commit.
	// It must never block.
	Wake func()
	// ActiveRunners optionally overrides the node-info runner count; callers
	// fall back to the database slot count when unset.
	ActiveRunners   func(context.Context) (int, error)
	RequestShutdown func()

	Backends            func() map[string]bool
	Repos               func(context.Context) ([]config.Repo, error)
	Repo                func(context.Context, string) (config.Repo, string, error)
	UpdateRepo          func(context.Context, *store.Tx, string, string, []byte) (config.Repo, string, error)
	RequestScan         func(repo string)
	CreateIssue         func(context.Context, config.Repo, string, string) (codehost.CreatedIssue, error)
	CheckReviewTakeover func(context.Context, store.Task, store.ReviewBinding) (store.ReviewObservation, error)
	ApplyAction         func(context.Context, *store.Tx, string, string, []byte) (store.Task, error)
	Stats               func(context.Context, time.Duration) (any, error)
	// Intake serves the conversation intake domain; nil disables intake.
	Intake *intake.Service

	// BoardObserveRepos returns the currently configured managed repos —
	// the visibility allowlist of the read-only board observation views.
	// It must be local-only (the live committed baseline, equivalent to the
	// board service's case-insensitive membership): no remote calls, no
	// database override reads, no scheduling or discovery I/O. The store
	// compares case-insensitively; nil wiring or an empty list hides every
	// board observation.
	BoardObserveRepos func() []string
}

type server struct {
	opts        Options
	store       *store.Store
	loginLimits loginLimiter
}

// New builds the control API http.Handler.
func New(opts Options) http.Handler {
	s := &server{opts: opts, store: opts.Store}

	mux := http.NewServeMux()
	paths := http.NewServeMux()
	registeredPaths := make(map[string]struct{})
	register := func(pattern string, handler http.HandlerFunc) {
		mux.HandleFunc(pattern, handler)
		_, path, _ := strings.Cut(pattern, " ")
		if _, exists := registeredPaths[path]; !exists {
			paths.HandleFunc(path, http.NotFound)
			registeredPaths[path] = struct{}{}
		}
	}
	registerControl := func(pattern string, handler http.HandlerFunc) {
		register(pattern, s.auth(handler))
	}
	registerControl("GET /api/v1/node/info", s.handleNodeInfo)
	registerControl("PUT /api/v1/node/config", s.handlePutNodeConfig)
	registerControl("POST /api/v1/node/drain", s.handleNodeDrain)
	registerControl("POST /api/v1/node/undrain", s.handleNodeUndrain)
	registerControl("POST /api/v1/node/shutdown", s.handleNodeShutdown)
	registerControl("GET /api/v1/repos/{owner}/{repo}/config", s.handleGetRepoConfig)
	registerControl("PUT /api/v1/repos/{owner}/{repo}/config", s.handlePutRepoConfig)
	registerControl("POST /api/v1/discovery/scan", s.handleDiscoveryScan)
	registerControl("GET /api/v1/maintenance/playbooks", s.handleMaintenancePlaybooks)
	registerControl("POST /api/v1/maintenance/playbooks/preview", s.handleMaintenancePreview)
	registerControl("POST /api/v1/maintenance/issues", s.handleMaintenanceCreate)
	registerControl("GET /api/v1/tasks", s.handleListTasks)
	registerControl("GET /api/v1/worker-recommendations", s.handleWorkerRecommendations)
	registerControl("GET /api/v1/worker-recommendations/{id}/history", s.handleWorkerRecommendations)
	registerControl("POST /api/v1/worker-recommendations/{id}/{decision}", s.handleWorkerDecision)
	registerControl("GET /api/v1/tasks/{id}", s.handleGetTask)
	registerControl("GET /api/v1/tasks/{id}/approval-paths/{revision}", s.handleApprovalPaths)
	registerControl("GET /api/v1/tasks/{id}/actors", s.handleTaskActors)
	registerControl("GET /api/v1/tasks/{id}/talk-log", s.handleTaskTalkLog)
	registerControl("GET /api/v1/tasks/{id}/runs", s.handleGetTaskRuns)
	registerControl("GET /api/v1/tasks/{id}/runs/{run_id}/logs", s.handleRunLogs)
	registerControl("POST /api/v1/tasks/{id}/reply", s.taskAction("reply"))
	registerControl("POST /api/v1/tasks/{id}/steer", s.taskAction("steer"))
	registerControl("POST /api/v1/tasks/{id}/actions/{action}", s.handleTaskAction)
	registerControl("GET /api/v1/events/stream", s.handleEventsStream)
	registerControl("GET /api/v1/stats", s.handleStats)
	registerControl("POST /api/v1/intakes", s.handleCreateIntake)
	registerControl("GET /api/v1/intakes", s.handleListIntakes)
	registerControl("GET /api/v1/intakes/{id}", s.handleGetIntake)
	registerControl("POST /api/v1/intakes/{id}/inputs", s.handleAddIntakeInput)
	registerControl("POST /api/v1/intakes/{id}/reconcile", s.handleReconcileIntake)
	registerControl("GET /api/v1/intakes/pending", s.handleIntakePending)
	registerControl("POST /api/v1/intake-materials", s.handleUploadIntakeMaterial)
	registerControl("GET /api/v1/intake-materials", s.handleIntakeMaterialOperation)
	registerControl("POST /api/v1/intakes/{id}/materials", s.handleUploadSessionMaterial)
	registerControl("GET /api/v1/intakes/{id}/materials", s.handleListSessionMaterials)
	registerControl("GET /api/v1/intakes/{id}/materials/{mid}", s.handleGetSessionMaterial)
	registerControl("GET /api/v1/intakes/{id}/materials/{mid}/content", s.handleGetSessionMaterialContent)
	// Board observation (issue #484): read-only views over the persisted
	// board history for the Web Console. Separate from the Agent channel
	// /api/v1/board/posts, which the daemon routing serves from the board
	// service before the control handler ever sees the request.
	registerControl("GET /api/v1/board/observe/projects", s.handleBoardObserveProjects)
	registerControl("GET /api/v1/board/observe/agents", s.handleBoardObserveAgents)
	registerControl("GET /api/v1/board/observe/agents/{id}", s.handleBoardObserveAgent)
	registerControl("GET /api/v1/board/observe/edges", s.handleBoardObserveEdges)
	registerControl("GET /api/v1/board/observe/events", s.handleBoardObserveEvents)
	registerControl("GET /api/v1/board/observe/reads/{id}", s.handleBoardObserveRead)
	registerControl("GET /api/v1/board/observe/posts", s.handleBoardObservePosts)
	registerControl("GET /api/v1/board/observe/posts/{id}", s.handleBoardObservePost)
	registerControl("GET /api/v1/board/observe/posts/{id}/events", s.handleBoardObservePostEvents)

	register("GET /api/v1/auth/status", s.handleAuthStatus)
	register("POST /api/v1/auth/setup", s.handleAuthSetup)
	register("POST /api/v1/auth/login", s.handleAuthLogin)
	register("POST /api/v1/auth/logout", s.handleAuthLogout)
	register("POST /api/v1/auth/password", s.handleAuthPassword)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The path-only lookup distinguishes unknown paths from method
		// mismatches. The main mux still owns dispatch, Allow headers and HEAD.
		_, pattern := paths.Handler(r)
		if pattern == "" {
			writeError(w, http.StatusNotFound, "not_found", "resource not found")
			return
		}
		// Auth responses (including mux-generated 405s on these paths) must
		// never be cached, and neither must board observation: its payloads
		// are authorized, per-caller private reads.
		if strings.HasPrefix(pattern, "/api/v1/auth/") || strings.HasPrefix(pattern, "/api/v1/board/observe/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	})
}

// auth gives explicit bearer credentials precedence over web session cookies.
func (s *server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token, explicit := bearerAuth(r); explicit {
			if !constantTimeEqual(token, s.opts.Token) {
				writeBearerChallenge(w)
				return
			}
			next(w, r)
			return
		}
		now := s.now()
		session, err := s.lookupSession(r, now)
		if err != nil {
			writeControlAuthError(w, err)
			return
		}
		if isCookieWrite(r.Method) && !csrfAllowed(r, false) {
			writeCSRFRejected(w)
			return
		}
		if err := s.renewSession(w, r, &session, now); err != nil {
			writeControlAuthError(w, err)
			return
		}
		// Only an authenticated active admin cookie session — past CSRF
		// validation and renewal — carries the verified admin identity.
		// Bearer-token callers returned above and never receive it.
		if session.data.User.Role != "admin" {
			next(w, r)
			return
		}
		next(w, r.WithContext(webauth.WithVerifiedAdmin(r.Context(), session.data.User.ID)))
	}
}

func writeControlAuthError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeBearerChallenge(w)
	} else {
		writeAuthInternal(w)
	}
}

func writeBearerChallenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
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
	var continueUnavailable *store.ContinueUnavailableError
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "resource not found")
	case errors.Is(err, errIdempotencyMismatch):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", "key was already used for a different request")
	case errors.Is(err, store.ErrReviewForbidden):
		writeError(w, http.StatusForbidden, "review_forbidden", store.ErrReviewForbidden.Error())
	case errors.Is(err, store.ErrReviewStale):
		writeError(w, http.StatusConflict, "review_stale", "Refresh task details and verify the live PR, target base and Issue before resubmitting.")
	case errors.Is(err, store.ErrReviewPayload):
		writeError(w, http.StatusBadRequest, "invalid_review", "Provide the current attention ID, revision, candidate binding and a supported verdict.")
	case errors.Is(err, store.ErrReviewChecksNotGreen):
		writeError(w, http.StatusConflict, "review_checks_not_green", "Wait for the required hosted CI checks on this candidate to pass before submitting approval. You can submit change requests while checks are still running.")
	case errors.As(err, &continueUnavailable):
		// Issue #478: the refusal names the task's phase in its own 409 body,
		// ahead of the generic conflict case.
		writeError(w, http.StatusConflict, "continue_unavailable", continueUnavailable.Error())
	case errors.Is(err, store.ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "state or configuration changed")
	case errors.Is(err, ErrInvalid):
		message := "invalid request"
		if errors.Is(err, config.ErrInvalidMaxActiveTasks) {
			message = config.ErrInvalidMaxActiveTasks.Error()
		}
		writeError(w, http.StatusBadRequest, "invalid_request", message)
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}

// bearerAuth distinguishes an absent bearer credential from a malformed one.
func bearerAuth(r *http.Request) (string, bool) {
	const prefix = "Bearer "
	values := r.Header.Values("Authorization")
	for _, value := range values {
		scheme := strings.TrimLeft(value, " \t")
		if end := strings.IndexAny(scheme, " \t,"); end >= 0 {
			scheme = scheme[:end]
		}
		if !strings.EqualFold(scheme, "Bearer") {
			continue
		}
		if len(values) != 1 || len(value) <= len(prefix) || !strings.EqualFold(value[:len(prefix)], prefix) {
			return "", true
		}
		return strings.TrimSpace(value[len(prefix):]), true
	}
	return "", false
}

func hashPayload(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
