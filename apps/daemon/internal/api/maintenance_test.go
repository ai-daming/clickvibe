package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func maintenanceRouteFixture(t *testing.T) Options {
	t.Helper()
	db := openStore(t, 100)
	startMaintenanceDiscovery(t, db, time.Now().Add(-time.Minute))
	return maintenanceRouteOptions(db)
}

func startMaintenanceDiscovery(t *testing.T, db *store.Store, floor time.Time) {
	t.Helper()
	if _, err := db.GetOrStartCursor(t.Context(), "Acme/Project", floor); err != nil {
		t.Fatal(err)
	}
}

func maintenanceRouteOptions(db *store.Store) Options {
	cfg := config.Repo{Repo: "Acme/Project", GHConfigDir: "/fixture/credentials", Enabled: true, RequiredLabel: "queue-ready"}
	return Options{
		Store: db,
		Token: "test-token",
		Repo: func(_ context.Context, slug string) (config.Repo, string, error) {
			if !strings.EqualFold(slug, cfg.Repo) {
				return config.Repo{}, "", store.ErrNotFound
			}
			return cfg, "fixture-etag", nil
		},
	}
}

const (
	maintenanceCatalogURL = "/api/v1/maintenance/playbooks"
	maintenancePreviewURL = maintenanceCatalogURL + "/preview"
	maintenanceCreateURL  = "/api/v1/maintenance/issues"
	maintenanceValidJSON  = `{"repo":"acme/project","playbook_id":"prune-code","target_scope":"internal/cache","non_goals":["changing the API"],"extra_constraints":["Use existing tests."]}`
)

func maintenanceRouteRequest(h http.Handler, method, path, body string, keys ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Content-Type", "application/json")
	for _, key := range keys {
		req.Header.Add("Idempotency-Key", key)
	}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, req)
	return response
}

func expectMaintenanceCode(t *testing.T, response *httptest.ResponseRecorder, want int, code string) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("HTTP status = %d, want %d. Body: %s", response.Code, want, response.Body)
	}
	if code != "" {
		var info struct {
			Error struct{ Code string }
		}
		if err := json.Unmarshal(response.Body.Bytes(), &info); err != nil || info.Error.Code != code {
			t.Fatalf("want error %q, got %s", code, response.Body)
		}
	}
}

func TestMaintenanceCatalogPreviewAndAuth(t *testing.T) {
	options := maintenanceRouteFixture(t)
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		t.Fatal("list or preview called GitHub")
		return github.CreatedIssue{}, nil
	}
	options.RequestScan = func(string) { t.Fatal("list or preview requested discovery") }
	h := New(options)
	for _, endpoint := range []struct{ method, path string }{
		{http.MethodGet, maintenanceCatalogURL}, {http.MethodPost, maintenancePreviewURL}, {http.MethodPost, maintenanceCreateURL},
	} {
		response := authHTTP(h, endpoint.method, endpoint.path, "", nil)
		expectMaintenanceCode(t, response, 401, "unauthorized")
		if response.Header().Get("WWW-Authenticate") != "Bearer" {
			t.Fatal("missing Bearer challenge")
		}
	}
	response := maintenanceRouteRequest(h, http.MethodGet, maintenanceCatalogURL, "")
	expectMaintenanceCode(t, response, 200, "")
	var catalog struct {
		Playbooks []struct{ ID, Title, Description string }
	}
	ids := []string{"prune-code", "bugs-to-proptests", "invariants-audit", "rules-audit"}
	if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil || len(catalog.Playbooks) != len(ids) {
		t.Fatalf("unexpected playbook catalog: %s", response.Body)
	}
	for i, playbook := range catalog.Playbooks {
		if playbook.ID != ids[i] || playbook.Title == "" || playbook.Description == "" {
			t.Fatalf("unexpected catalog entry at %d: %+v", i, playbook)
		}
		request := strings.Replace(maintenanceValidJSON, "prune-code", playbook.ID, 1)
		response := maintenanceRouteRequest(h, http.MethodPost, maintenancePreviewURL, request)
		expectMaintenanceCode(t, response, 200, "")
		var draft struct{ Title, Body string }
		if err := json.Unmarshal(response.Body.Bytes(), &draft); err != nil ||
			!strings.Contains(draft.Title, "internal/cache") {
			t.Fatalf("unexpected preview for %s: %s", playbook.ID, response.Body)
		}
		for _, text := range []string{"## Problem & Evidence", "## Acceptance Criteria", "## Dependencies\n- None", "changing the API", "Use existing tests."} {
			if !strings.Contains(draft.Body, text) {
				t.Errorf("preview for %s missing %q", playbook.ID, text)
			}
		}
	}

	setup := authHTTP(h, http.MethodPost, "setup", authLoginBody, nil)
	expectMaintenanceCode(t, setup, 201, "")
	cookies := setup.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("setup did not create a web session")
	}
	cookie := cookies[0]
	expectMaintenanceCode(t, authHTTP(h, http.MethodGet, maintenanceCatalogURL, "", cookie), 200, "")
	expectMaintenanceCode(t, authHTTP(h, http.MethodPost, maintenancePreviewURL, maintenanceValidJSON, cookie), 403, "csrf_rejected")
	expectMaintenanceCode(t, authHTTP(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, cookie,
		"Idempotency-Key", "cookie:fixture"), 403, "csrf_rejected")
	expectMaintenanceCode(t, authHTTP(h, http.MethodPost, maintenancePreviewURL, maintenanceValidJSON, cookie,
		"Sec-Fetch-Site", "same-origin"), 200, "")
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		return github.CreatedIssue{Number: 5, URL: "https://github.com/Acme/Project/issues/5", Title: "Fixture"}, nil
	}
	options.RequestScan = nil
	expectMaintenanceCode(t, authHTTP(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, cookie,
		"Sec-Fetch-Site", "same-origin", "Idempotency-Key", "cookie:fixture"), 201, "")
}

func TestMaintenanceRejectsInvalidInputBeforeGitHub(t *testing.T) {
	options := maintenanceRouteFixture(t)
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		t.Fatal("invalid request called GitHub")
		return github.CreatedIssue{}, nil
	}
	options.RequestScan = func(string) { t.Fatal("invalid request requested discovery") }
	h := New(options)
	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"empty", "", "invalid_json", 400},
		{"malformed", "{", "invalid_json", 400},
		{"multiple JSON values", maintenanceValidJSON + " {}", "invalid_json", 400},
		{"non UTF-8", string([]byte{0xff}), "invalid_json", 400},
		{"null", "null", "invalid_request", 400},
		{"wrong type", `{"repo":17}`, "invalid_request", 400},
		{"bad repo", strings.Replace(maintenanceValidJSON, "acme/project", "not-a-repo", 1), "invalid_request", 400},
		{"unmanaged repo", strings.Replace(maintenanceValidJSON, "acme/project", "other/project", 1), "repo_not_found", 404},
		{"bad playbook", strings.Replace(maintenanceValidJSON, "prune-code", "made-up", 1), "invalid_request", 400},
		{"empty scope", strings.Replace(maintenanceValidJSON, "internal/cache", " ", 1), "invalid_request", 400},
		{"multiline scope", strings.Replace(maintenanceValidJSON, "internal/cache", `one\ntwo`, 1), "invalid_request", 400},
		{"long UTF-8 scope", strings.Replace(maintenanceValidJSON, "internal/cache", strings.Repeat("界", 67), 1), "invalid_request", 400},
		{"multiline scope", strings.Replace(maintenanceValidJSON, "internal/cache", "internal/cache\\nsecond line", 1), "invalid_request", 400},
		{"non-string option", strings.Replace(maintenanceValidJSON, `["changing the API"]`, "[1]", 1), "invalid_request", 400},
		{"null option", strings.Replace(maintenanceValidJSON, `["changing the API"]`, "null", 1), "invalid_request", 400},
		{"unknown field", strings.Replace(maintenanceValidJSON, "non_goals", "non_goal", 1), "invalid_request", 400},
		{"oversize JSON", maintenanceValidJSON + strings.Repeat(" ", maxBodyBytes), "body_too_large", 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, endpoint := range []string{maintenancePreviewURL, maintenanceCreateURL} {
				expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, endpoint, tc.body, "valid:key"), tc.status, tc.code)
			}
		})
	}
	for _, keys := range [][]string{
		nil, {""}, {" "}, {"prefix", "prefix"}, {"prefix,other"}, {"prefix other"}, {"prefix/other"},
		{"pér"}, {strings.Repeat("a", 129)},
	} {
		expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, keys...),
			400, "invalid_idempotency_key")
	}
	if err := options.Store.Change(t.Context(), func(tx *store.Tx) error {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM idempotency_keys").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Errorf("invalid inputs occupied %d journal keys", count)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceCreateReplayAndKeyConflicts(t *testing.T) {
	options := maintenanceRouteFixture(t)
	resolve := options.Repo
	posts, scans := 0, 0
	options.Repo = func(ctx context.Context, slug string) (config.Repo, string, error) {
		if posts > 0 {
			t.Fatal("replay resolved current repository configuration")
		}
		return resolve(ctx, slug)
	}
	options.CreateIssue = func(_ context.Context, repo config.Repo, title, body string) (github.CreatedIssue, error) {
		posts++
		if repo.Repo != "Acme/Project" || repo.GHConfigDir != "/fixture/credentials" || repo.RequiredLabel != "queue-ready" {
			t.Fatal("create did not receive the resolved configuration")
		}
		if !strings.Contains(title, "internal/cache") || !strings.Contains(body, "## Non-goals") {
			t.Fatal("create did not receive the rendered draft")
		}
		return github.CreatedIssue{
			Number: 42, URL: "https://github.com/Acme/Project/issues/42", Title: "Confirmed title", Labels: []string{"Queue-Ready"},
		}, nil
	}
	options.RequestScan = func(repo string) {
		scans++
		if repo != "Acme/Project" {
			t.Fatalf("scan got repo %q", repo)
		}
	}
	h := New(options)
	const prefix = "valid:KEY._-"
	key := prefix + strings.Repeat("1", 128-len(prefix))
	first := maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, key)
	expectMaintenanceCode(t, first, 201, "")
	if got, want := first.Body.String(), `{"issue_number":42,"issue_url":"https://github.com/Acme/Project/issues/42","title":"Confirmed title"}`; got != want {
		t.Fatalf("created response = %s, want %s", got, want)
	}
	replay := maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, key)
	expectMaintenanceCode(t, replay, 201, "")
	if replay.Header().Get("Idempotent-Replay") != "true" || first.Header().Get("Idempotent-Replay") != "" || first.Body.String() != replay.Body.String() {
		t.Fatal("replay did not return the saved result")
	}
	for _, body := range []string{maintenanceValidJSON + "\n", strings.Replace(maintenanceValidJSON, "internal/cache", "internal/api", 1)} {
		expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, body, key), 409, "idempotency_key_conflict")
	}
	expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, "/api/v1/discovery/scan", "", key), 409, "idempotency_key_conflict")
	if posts != 1 || scans != 1 {
		t.Fatalf("create sent %d posts and %d scans", posts, scans)
	}

	options.RequestScan = nil
	h = New(options)
	expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, "/api/v1/discovery/scan", "", "existing"), 202, "")
	expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "existing"), 409, "idempotency_key_conflict")
	// The original endpoints still permit legacy keys.
	expectMaintenanceCode(t, maintenanceRouteRequest(h, http.MethodPost, "/api/v1/discovery/scan", "", "legacy,key"), 202, "")
}

func TestMaintenanceGitHubFailureIsRedactedAndReplayed(t *testing.T) {
	options := maintenanceRouteFixture(t)
	posts := 0
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		posts++
		return github.CreatedIssue{}, errors.New("upstream HTTP 503\nGH_TOKEN=ghp_SECRETEXAMPLE\t" +
			options.Token + " " + "/fixture/credentials" + " " + "internal/cache" + " changing the API " + strings.Repeat("x", 600))
	}
	options.RequestScan = func(string) { t.Fatal("GitHub failure requested discovery") }
	h := New(options)
	first := maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "fixture-failure")
	expectMaintenanceCode(t, first, 502, "github_create_failed")
	var failure struct {
		Error struct{ Message string }
	}
	if err := json.Unmarshal(first.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	message := failure.Error.Message
	for _, text := range []string{"GitHub issue creation", "upstream HTTP 503", "not retried", "uncertain", "Check GitHub"} {
		if !strings.Contains(message, text) {
			t.Errorf("diagnostic missing %q", text)
		}
	}
	for _, excerpt := range []string{"SECRETEXAMPLE", options.Token, "/fixture/credentials", "internal/cache", "changing the API", "\n", "\t"} {
		if strings.Contains(message, excerpt) {
			t.Errorf("diagnostic leaked protected content")
		}
	}
	if len(message) > 450 {
		t.Errorf("diagnostic too long: %d bytes", len(message))
	}
	replay := maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "fixture-failure")
	expectMaintenanceCode(t, replay, 502, "github_create_failed")
	if replay.Header().Get("Idempotent-Replay") != "true" || replay.Body.String() != first.Body.String() || posts != 1 {
		t.Fatal("failed create did not replay its exact result without retry")
	}
}

func TestMaintenanceShortFieldsPreserveGitHubFailureCause(t *testing.T) {
	options := maintenanceRouteFixture(t)
	options.CreateIssue = func(_ context.Context, _ config.Repo, title, body string) (github.CreatedIssue, error) {
		return github.CreatedIssue{}, errors.New("connection reset (HTTP 503)\n" +
			"session fixture: " + options.Token + "\nconfig: /fixture/credentials\nGH_TOKEN=ghp_SECRETEXAMPLE\n" +
			"title: " + title + "\nbody: " + body + "\nconstraint: private caller constraint\nend of diagnostic")
	}
	const input = `{"repo":"acme/project","playbook_id":"prune-code","target_scope":"e","non_goals":["T","redacted","private caller"],"extra_constraints":["private caller constraint"]}`
	response := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, input, "short-fields")
	expectMaintenanceCode(t, response, 502, "github_create_failed")
	var failure struct {
		Error struct{ Message string }
	}
	if err := json.Unmarshal(response.Body.Bytes(), &failure); err != nil {
		t.Fatal(err)
	}
	message := failure.Error.Message
	for _, expected := range []string{
		"connection reset (HTTP 503)", "config: [redacted]", "title: [redacted]", "body: [redacted]",
		"constraint: [redacted] end of diagnostic",
	} {
		if !strings.Contains(message, expected) {
			t.Errorf("diagnostic missing %q: %s", expected, message)
		}
	}
	for _, protected := range []string{options.Token, "/fixture/credentials", "SECRETEXAMPLE", "Prune redundant code", "private caller constraint"} {
		if strings.Contains(message, protected) {
			t.Error("diagnostic leaked protected content")
		}
	}
}

func TestMaintenanceImmediateScanWarnings(t *testing.T) {
	for i, tc := range []struct {
		name, warning string
		trigger       bool
		labels        []string
		wantScans     int
	}{
		{"missing configured label", "Admission is gated", true, nil, 1},
		{"trigger unavailable", "trigger is unavailable", false, []string{"queue-ready"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := maintenanceRouteFixture(t)
			options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
				return github.CreatedIssue{Number: 42, URL: "https://github.com/Acme/Project/issues/42", Title: "Fixture", Labels: tc.labels}, nil
			}
			scans := 0
			if tc.trigger {
				options.RequestScan = func(string) { scans++ }
			}
			response := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "fixture-warning-"+strconv.Itoa(i))
			expectMaintenanceCode(t, response, 201, "")
			var issue maintenanceIssue
			if err := json.Unmarshal(response.Body.Bytes(), &issue); err != nil || issue.Number != 42 ||
				issue.URL != "https://github.com/Acme/Project/issues/42" || !strings.Contains(issue.ScanWarning, tc.warning) || scans != tc.wantScans {
				t.Fatalf("unexpected create result %s with %d scans", response.Body, scans)
			}
		})
	}
}

func TestMaintenancePendingDoesNotHoldDatabase(t *testing.T) {
	options := maintenanceRouteFixture(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	options.CreateIssue = func(ctx context.Context, _ config.Repo, _, _ string) (github.CreatedIssue, error) {
		if calls.Add(1) != 1 {
			return github.CreatedIssue{}, errors.New("duplicate GitHub write")
		}
		close(started)
		select {
		case <-release:
			return github.CreatedIssue{Number: 7, URL: "https://github.com/Acme/Project/issues/7", Title: "Fixture"}, nil
		case <-ctx.Done():
			return github.CreatedIssue{}, ctx.Err()
		}
	}
	h := New(options)
	send := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
		req.Header.Set("Authorization", authHeader)
		req.Header.Set("Idempotency-Key", "pending:fixture")
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		return response
	}
	ctx, done := context.WithTimeout(t.Context(), 15*time.Second)
	defer done()
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- send(ctx, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON) }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("GitHub write did not start")
	}

	checkCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	expectMaintenanceCode(t, send(checkCtx, http.MethodGet, "/api/v1/node/info", ""), 200, "")
	pending := send(checkCtx, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON)
	expectMaintenanceCode(t, pending, 409, "idempotency_key_pending")
	if !strings.Contains(pending.Body.String(), "Check GitHub") || pending.Header().Get("Idempotent-Replay") != "" {
		t.Fatal("pending response omitted reconciliation guidance or indicated a replay")
	}
	expectMaintenanceCode(t, send(checkCtx, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON+" "), 409, "idempotency_key_conflict")
	close(release)
	select {
	case response := <-first:
		expectMaintenanceCode(t, response, 201, "")
	case <-ctx.Done():
		t.Fatal("first create did not finish")
	}
	if calls.Load() != 1 {
		t.Fatal("concurrent request called GitHub")
	}
}

func TestMaintenanceFinalizesAfterRequestCancel(t *testing.T) {
	options := maintenanceRouteFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	options.CreateIssue = func(ctx context.Context, _ config.Repo, _, _ string) (github.CreatedIssue, error) {
		calls++
		cancel()
		return github.CreatedIssue{}, ctx.Err()
	}
	h := New(options)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, maintenanceCreateURL, strings.NewReader(maintenanceValidJSON))
	req.Header.Set("Authorization", authHeader)
	req.Header.Set("Idempotency-Key", "cancel:fixture")
	first := httptest.NewRecorder()
	h.ServeHTTP(first, req)
	expectMaintenanceCode(t, first, 502, "github_create_failed")
	replay := maintenanceRouteRequest(h, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "cancel:fixture")
	expectMaintenanceCode(t, replay, 502, "github_create_failed")
	if replay.Header().Get("Idempotent-Replay") != "true" || first.Body.String() != replay.Body.String() || calls != 1 {
		t.Fatal("request cancellation prevented detached finalization")
	}
}

func TestMaintenanceCreateRequiresCommittedReservation(t *testing.T) {
	options := maintenanceRouteFixture(t)
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		t.Fatal("GitHub call started without a committed reservation")
		return github.CreatedIssue{}, nil
	}
	options.RequestScan = func(string) { t.Fatal("reservation failure requested discovery") }
	err := options.Store.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER fail_reservation BEFORE INSERT ON idempotency_keys
			BEGIN SELECT RAISE(ABORT, 'private fixture reservation error'); END`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	response := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "reserve:fixture")
	expectMaintenanceCode(t, response, 500, "idempotency_journal_unavailable")
	if strings.Contains(response.Body.String(), "private fixture") {
		t.Fatal("journal failure exposed internal details")
	}
}

func TestMaintenancePendingSurvivesFailedFinalizationAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "journal.sqlite")
	open := func() *store.Store {
		t.Helper()
		db, err := store.Open(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	startMaintenanceDiscovery(t, db, time.Now().Add(-time.Minute))
	options := maintenanceRouteOptions(db)
	err := db.Change(t.Context(), func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER fail_finalize BEFORE UPDATE ON idempotency_keys
			BEGIN SELECT RAISE(ABORT, 'fixture finalization unavailable'); END`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	posts, scans := 0, 0
	options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
		posts++
		return github.CreatedIssue{Number: 12, URL: "https://github.com/Acme/Project/issues/12", Title: "Fixture"}, nil
	}
	options.RequestScan = func(string) { scans++ }
	first := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "reopen:fixture")
	expectMaintenanceCode(t, first, 201, "")
	if first.Header().Get("Idempotency-Status") != "unconfirmed" || !strings.Contains(first.Body.String(), `"issue_number":12`) {
		t.Fatal("journal failure lost confirmed GitHub result or omitted uncertainty")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	options.Store = open()
	options.Repo = func(context.Context, string) (config.Repo, string, error) {
		t.Fatal("pending replay resolved current repository configuration")
		return config.Repo{}, "", store.ErrNotFound
	}
	next := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "reopen:fixture")
	expectMaintenanceCode(t, next, 409, "idempotency_key_pending")
	if !strings.Contains(next.Body.String(), "Check GitHub") || posts != 1 || scans != 1 {
		t.Fatal("reopened journal did not prevent replay of external effects")
	}
}

func TestMaintenanceStoreFailureDiagnostics(t *testing.T) {
	const key = "operator-secret-key"
	for _, tc := range []struct {
		phase, setup, cause, code string
		status, posts             int
	}{
		{
			phase: "idempotency journal lookup",
			setup: "DROP TABLE idempotency_keys",
			cause: "SQLITE_ERROR", code: "idempotency_journal_unavailable",
			status: http.StatusInternalServerError,
		},
		{
			phase: "discovery start floor lookup",
			setup: "UPDATE discovery_cursors SET started_at='PRIVATE'",
			cause: "database operation failed", code: "discovery_cursor_unavailable",
			status: http.StatusInternalServerError,
		},
		{
			phase: "idempotency journal reservation",
			setup: "CREATE TRIGGER fail_reservation BEFORE INSERT ON idempotency_keys BEGIN SELECT RAISE(ABORT, 'PRIVATE'); END",
			cause: "SQLITE_CONSTRAINT", code: "idempotency_journal_unavailable",
			status: http.StatusInternalServerError,
		},
		{
			phase: "idempotency journal finalization",
			setup: "CREATE TRIGGER fail_finalize BEFORE UPDATE ON idempotency_keys BEGIN SELECT RAISE(ABORT, 'PRIVATE'); END",
			cause: "SQLITE_CONSTRAINT", status: http.StatusCreated, posts: 1,
		},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			options := maintenanceRouteFixture(t)
			private := strings.Join([]string{"private caller content", options.Token, key, "/fixture/credentials",
				"ghp_SECRETEXAMPLE", maintenanceValidJSON, strings.Repeat("x", 600)}, "\n\t")
			if err := options.Store.Change(t.Context(), func(tx *store.Tx) error {
				_, err := tx.Exec(strings.ReplaceAll(tc.setup, "PRIVATE", private))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			posts := 0
			options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
				posts++
				return github.CreatedIssue{Number: 23, Title: "Fixture"}, nil
			}
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previous) })
			response := maintenanceRouteRequest(New(options), http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, key)
			expectMaintenanceCode(t, response, tc.status, tc.code)
			if posts != tc.posts {
				t.Errorf("GitHub POST count = %d, want %d", posts, tc.posts)
			}
			wantStatus := ""
			if tc.posts != 0 {
				wantStatus = "unconfirmed"
			}
			if got := response.Header().Get("Idempotency-Status"); got != wantStatus {
				t.Errorf("Idempotency-Status = %q, want %q", got, wantStatus)
			}
			line := strings.TrimSuffix(logs.String(), "\n")
			if !strings.Contains(line, "maintenance issue "+tc.phase) || !strings.Contains(line, tc.cause) ||
				len(line) > 350 || strings.ContainsAny(line, "\r\n\t") {
				t.Errorf("expected a bounded single-line diagnostic with phase and cause for %s", tc.phase)
			}
			for _, protected := range []string{"private caller content", options.Token, key,
				"/fixture/credentials", "SECRETEXAMPLE", "internal/cache", "changing the API"} {
				if strings.Contains(line, protected) || strings.Contains(response.Body.String(), protected) {
					t.Error("maintenance diagnostic disclosed protected content")
				}
			}
		})
	}
}

func TestMaintenanceDiscoveryWholeSecondBoundary(t *testing.T) {
	for _, offset := range []time.Duration{0, 500 * time.Millisecond} {
		t.Run(offset.String(), func(t *testing.T) {
			db := openStore(t, 100)
			second := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
			floor := second.Add(offset)
			startMaintenanceDiscovery(t, db, floor)
			// The mutable cursor must play no part in creation readiness.
			if err := db.CommitDiscovery(t.Context(), "Acme/Project", floor.Add(time.Minute), nil, nil); err != nil {
				t.Fatal(err)
			}
			now := floor.Add(-time.Nanosecond)
			ready := second
			if offset != 0 {
				now = second.Add(time.Second - time.Nanosecond)
				ready = second.Add(time.Second)
			}
			options := maintenanceRouteOptions(db)
			options.Now = func() time.Time { return now }
			posts := 0
			options.CreateIssue = func(context.Context, config.Repo, string, string) (github.CreatedIssue, error) {
				posts++
				return github.CreatedIssue{Number: 23, Title: "Fixture"}, nil
			}
			handler := New(options)
			create := func() *httptest.ResponseRecorder {
				return maintenanceRouteRequest(handler, http.MethodPost, maintenanceCreateURL, maintenanceValidJSON, "boundary:fixture")
			}
			refused := create()
			expectMaintenanceCode(t, refused, http.StatusConflict, "discovery_start_floor_not_reached")
			if posts != 0 || !strings.Contains(refused.Body.String(), "same Idempotency-Key") {
				t.Fatal("floor conflict sent a POST or omitted same-key recovery")
			}
			now = ready
			expectMaintenanceCode(t, create(), http.StatusCreated, "")
			if posts != 1 {
				t.Fatalf("retry at %s sent %d POSTs, want 1", now, posts)
			}
		})
	}
}
