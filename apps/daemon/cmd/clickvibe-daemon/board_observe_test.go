package main

// Board observation daemon routing tests (issue #484). They verify, at the
// daemon wiring level, that the read-only /api/v1/board/observe Control
// views stay independent of the Agent board channel: the Agent
// /api/v1/board/posts routing is unchanged, works only with Agent session
// credentials and keeps recording reads, while observation runs over the
// same persisted history through the control handler — with board
// collection (board_enabled) on or off — under the injected managed-repo
// allowlist, and never accepts an Agent token.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/board"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestBoardObserveControlRoutingIndependentOfBoardCollection(t *testing.T) {
	ctx := t.Context()
	database, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	actor := boardTestActor(t, database, "acme/y", 1, "board-observe-fixture")
	if _, err := database.InsertBoardPost(ctx, store.BoardPost{
		Body: "observe me", Repo: "acme/y", Issue: 1, TaskID: actor.TaskID,
		AuthorRole: actor.Role, AuthorID: actor.ActorID, AuthorLabel: "board-observe-fixture",
	}); err != nil {
		t.Fatalf("seed post: %v", err)
	}

	// The daemon configuration manages two repos; the board service and the
	// observation allowlist follow the same case-insensitive membership.
	cfg := config.Config{ControlToken: "control-token", Repos: []config.Repo{{Repo: "acme/x"}, {Repo: "acme/y"}}}
	boardService, stopHistory := board.NewWithReadHistory(database, func(repo string) bool {
		_, managed := cfg.FindRepo(repo)
		return managed
	})
	defer stopHistory()
	agentToken, release, err := boardService.Register(ctx, board.Identity{TaskID: actor.TaskID, Role: actor.Role, ActorID: actor.ActorID})
	if err != nil {
		t.Fatalf("register agent session: %v", err)
	}
	defer release()

	repos := service.Repos{Config: cfg, Store: database}
	control := newControlHandler(cfg, repos, &service.Runtime{}, nil, nil, func() {})
	enabled := withBoardHTTP(control, boardService) // board_enabled = true
	disabled := withBoardHTTP(control, nil)         // board_enabled = false

	observe := func(handler http.Handler, method, path, credential string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		if credential != "" {
			req.Header.Set("Authorization", credential)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// With collection switched off, observation still reads the persisted
	// history under the configured allowlist; the Agent channel stays closed.
	rec := observe(disabled, http.MethodGet, "/api/v1/board/observe/projects", "Bearer control-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled observe projects = %d: %s", rec.Code, rec.Body)
	}
	var projects []string
	if err := json.Unmarshal(rec.Body.Bytes(), &projects); err != nil || len(projects) != 1 || projects[0] != "acme/y" {
		t.Fatalf("disabled observe projects = %s (%v), want [acme/y]", rec.Body, err)
	}
	rec = observe(disabled, http.MethodGet, "/api/v1/board/observe/agents?repo=ACME/Y", "Bearer control-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled observe agents = %d: %s", rec.Code, rec.Body)
	}
	var agents struct {
		Total int `json:"total"`
		Items []struct {
			ID     string `json:"id"`
			Issue  *int   `json:"issue"`
			Posts  int    `json:"posts"`
			Labels string `json:"label"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &agents); err != nil || agents.Total != 1 ||
		len(agents.Items) != 1 || agents.Items[0].Posts != 1 || agents.Items[0].Issue == nil || *agents.Items[0].Issue != 1 {
		t.Fatalf("disabled observe agents (case-insensitive repo) = %s (%v)", rec.Body, err)
	}
	rec = observe(disabled, http.MethodGet, "/api/v1/board/posts", "Bearer control-token")
	requireAPIErrorEnvelope(t, rec, http.StatusNotFound, "not_found", "resource not found")

	// With collection on, the Agent channel routes unchanged: the agent
	// session token reads the board and the response keeps the Agent shape.
	rec = observe(enabled, http.MethodGet, "/api/v1/board/posts?repo=acme/y", "Bearer "+agentToken)
	if rec.Code != http.StatusOK {
		t.Fatalf("agent read = %d: %s", rec.Code, rec.Body)
	}
	var page struct {
		Posts []struct {
			Body string `json:"body"`
		} `json:"posts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || len(page.Posts) != 1 || page.Posts[0].Body != "observe me" {
		t.Fatalf("agent read body = %s (%v)", rec.Body, err)
	}
	// The Agent read is recorded through the existing read history; draining
	// the recorder queue persists it, and observation sees exactly one read.
	stopHistory()
	rec = observe(enabled, http.MethodGet, "/api/v1/board/observe/events", "Bearer control-token")
	if rec.Code != http.StatusOK {
		t.Fatalf("observe events = %d: %s", rec.Code, rec.Body)
	}
	var events struct {
		Total int `json:"total"`
		Items []struct {
			Kind          string `json:"kind"`
			ReadID        int    `json:"read_id"`
			ReturnedPosts []struct {
				ID int `json:"id"`
			} `json:"returned_posts"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil || events.Total != 2 || len(events.Items) != 2 {
		t.Fatalf("observe events = %s (%v), want the post and the agent read", rec.Body, err)
	}
	var reads int
	for _, event := range events.Items {
		if event.Kind == "read" {
			reads++
			if len(event.ReturnedPosts) != 1 {
				t.Fatalf("read event returned %+v, want the single visible post", event.ReturnedPosts)
			}
		}
	}
	if reads != 1 {
		t.Fatalf("observe events saw %d reads, want 1", reads)
	}

	// The Agent session token never opens the Control observation views, on
	// the observe prefix or anywhere else: the control handler answers with
	// its own bearer challenge, proving the board service did not swallow
	// the request.
	for _, path := range []string{
		"/api/v1/board/observe/projects",
		"/api/v1/board/observe/agents",
		"/api/v1/board/observe/posts",
	} {
		rec := observe(enabled, http.MethodGet, path, "Bearer "+agentToken)
		requireAPIErrorEnvelope(t, rec, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token")
		if rec.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("%s without control credentials answered without the bearer challenge: %v", path, rec.Header())
		}
	}

	// HEAD follows the GET rules; unsupported mutations stay 405 on the
	// registered observe paths.
	rec = observe(enabled, http.MethodHead, "/api/v1/board/observe/projects", "Bearer control-token")
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("HEAD observe projects = %d (%v)", rec.Code, rec.Header())
	}
	rec = observe(enabled, http.MethodPost, "/api/v1/board/observe/projects", "Bearer control-token")
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST observe projects = %d (Allow %q)", rec.Code, rec.Header().Get("Allow"))
	}
}

// requireAPIErrorEnvelope asserts the daemon's plain JSON error envelope.
func requireAPIErrorEnvelope(t *testing.T, rec *httptest.ResponseRecorder, status int, code, message string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d, body = %s", rec.Code, status, rec.Body)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", rec.Header().Get("Content-Type"))
	}
	want := `{"error":{"code":"` + code + `","message":"` + message + `"}}`
	if got := strings.TrimSpace(rec.Body.String()); got != want {
		t.Fatalf("error body = %s, want %s", got, want)
	}
}
