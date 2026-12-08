package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRepoBaseBranchPUTProjection(t *testing.T) {
	const repo, inherited, target = "example/project", "dev", "release/next"
	const path = "/api/v1/repos/" + repo + "/config"
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "state.sqlite")
	open := func() *store.Store {
		t.Helper()
		db, err := store.Open(dbPath, 20)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	task := insertTask(t, db)
	if _, err := db.BindBaseBranch(ctx, task.ID, inherited); err != nil {
		t.Fatal(err)
	}
	events, cursor, _, err := db.Events(ctx, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("expected discovery and binding events, got %v, %v", events, err)
	}
	legacy := []byte(`{"required_label":"legacy"}`)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.PutOverride(repo, "", store.Override{Payload: legacy, ETag: `"legacy"`})
	}); err != nil {
		t.Fatal(err)
	}

	updates, wakes := 0, 0
	newHandler := func(db *store.Store, branch string) http.Handler {
		t.Helper()
		cfg, err := config.Parse(fmt.Appendf(nil, `{"node_id":"api-test","state_dir":"state",
			"repos":[{"repo":%q,"base_branch":%q,"gh_config_dir":"/fixture/credentials"}]}`, repo, branch))
		if err != nil {
			t.Fatal(err)
		}
		repos := service.NewRepos(cfg, db)
		return New(Options{Store: db, Token: "test-token", Repo: repos.Get,
			Wake: func() { wakes++ },
			UpdateRepo: func(ctx context.Context, tx *store.Tx, name, tag string, payload []byte) (config.Repo, string, error) {
				updates++
				out, next, err := repos.Update(ctx, tx, name, tag, payload)
				if errors.Is(err, service.ErrInvalidConfig) {
					err = fmt.Errorf("%w: %v", ErrInvalid, err)
				}
				return out, next, err
			},
		})
	}
	h := newHandler(db, inherited)
	auth := map[string]string{"Authorization": authHeader}
	put := func(tag, key, body string) *httptest.ResponseRecorder {
		return request(h, http.MethodPut, path, body, map[string]string{
			"Authorization": authHeader, "If-Match": tag, "Idempotency-Key": key,
		})
	}
	checkConfig := func(rec *httptest.ResponseRecorder, branch, label string) string {
		t.Helper()
		requireCode(t, rec, http.StatusOK)
		var envelope struct {
			ETag   string      `json:"etag"`
			Config config.Repo `json:"config"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil ||
			envelope.Config.BaseBranch != branch || envelope.Config.RequiredLabel != label ||
			envelope.ETag != rec.Header().Get("ETag") || !config.IsStrongRepoETag(envelope.ETag) ||
			strings.Contains(rec.Body.String(), "gh_config_dir") || strings.Contains(rec.Body.String(), "/fixture/credentials") {
			t.Fatalf("repo config = %s, headers = %v, error = %v", rec.Body, rec.Header(), err)
		}
		return envelope.ETag
	}
	get := func(branch, label string) string {
		t.Helper()
		return checkConfig(request(h, http.MethodGet, path, "", auth), branch, label)
	}

	tag := get(inherited, "legacy")
	sparseTag := checkConfig(put(tag, "inherited-sparse", `{"required_label":"ready"}`), inherited, "ready")
	h = newHandler(db, "integration")
	tag = get("integration", "ready")
	const body = `{"base_branch":"release/next"}`
	requireCode(t, request(h, http.MethodPut, path, body, map[string]string{
		"If-Match": tag, "Idempotency-Key": "set-branch",
	}), http.StatusUnauthorized)
	before, err := db.Override(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{
		`""`, `null`, `"@"`, `"HEAD"`, `"@{1}"`, `"-main"`,
		`"refs/heads/main"`, `"ReFs/heads/main"`, `"bad..branch"`, `"bad\nfixture-secret"`,
		`"bad\u0085branch"`, `"bad\u009fbranch"`, `"bad\u200dbranch"`, `"bad\u202Ebranch"`,
		`"bad\u00a0branch"`, `"bad\u007fbranch"`, `"bad//branch"`, `"bad/"`,
		`"bad/.branch"`, `"bad.lock/branch"`, `"bad/branch."`, `"bad/branch?"`,
		"\"bad\xffbranch\"",
	} {
		rejected := put(tag, "set-branch", `{"base_branch":`+branch+`}`)
		requireAPIError(t, rejected, http.StatusBadRequest, "invalid_request", "invalid request")
	}
	if got := get("integration", "ready"); got != tag {
		t.Fatal("rejected write changed ETag")
	}
	after, err := db.Override(ctx, repo)
	if err != nil || after.ETag != before.ETag || string(after.Payload) != string(before.Payload) || wakes != 1 {
		t.Fatalf("rejected PUT changed override or woke scheduler: row=%+v wakes=%d error=%v", after, wakes, err)
	}

	first := put(tag, "set-branch", body)
	updated := checkConfig(first, target, "ready")
	if tag == sparseTag {
		t.Fatal("inherited branch changed without changing ETag")
	}
	if updated == tag || get(target, "ready") != updated {
		t.Fatal("successful PUT did not advance GET ETag")
	}
	requireCode(t, put(tag, "stale-write", body), http.StatusConflict)
	requireCode(t, put(tag, "set-branch", `{"base_branch":"another"}`), http.StatusConflict)
	afterSparse := checkConfig(put(updated, "explicit-sparse", `{"required_label":"ship"}`), target, "ship")

	want := taskBranchFields{effective: inherited, repoDefault: target}
	list := request(h, http.MethodGet, "/api/v1/tasks?repo="+repo, "", auth)
	requireCode(t, list, http.StatusOK)
	var snap struct{ Tasks []json.RawMessage }
	if err := json.Unmarshal(list.Body.Bytes(), &snap); err != nil || len(snap.Tasks) != 1 {
		t.Fatalf("task list = %s, error = %v", list.Body, err)
	}
	requireTaskBranchFields(t, snap.Tasks[0], want)
	detail := request(h, http.MethodGet, "/api/v1/tasks/"+task.ID, "", auth)
	requireCode(t, detail, http.StatusOK)
	requireTaskBranchFields(t, detail.Body.Bytes(), want)

	requireTaskBranchFields(t, readBranchEventsAfter(t, h, 1, "task.updated", events[0].ID, nil)[0], want)
	live := readBranchEventsAfter(t, h, 1, "task.updated", cursor, func() {
		bound, err := db.Task(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Change(ctx, func(tx *store.Tx) error {
			return tx.Event("task.updated", task.ID, bound)
		}); err != nil {
			t.Fatal(err)
		}
	})
	requireTaskBranchFields(t, live[0], want)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	h = newHandler(db, "changed-file-default")
	calls, schedulerWakes := updates, wakes
	replay := put(tag, "set-branch", body)
	if replay.Code != http.StatusOK || replay.Header().Get("Idempotent-Replay") != "true" ||
		replay.Header().Get("ETag") != updated || replay.Body.String() != first.Body.String() ||
		updates != calls || wakes != schedulerWakes || schedulerWakes != 3 {
		t.Fatalf("unexpected replay: status = %d, headers = %v, update calls = %d (was %d), wakes = %d", replay.Code, replay.Header(), updates, calls, wakes)
	}
	if get(target, "ship") != afterSparse {
		t.Fatal("restart or replay changed the explicit override ETag")
	}

	// The previous writer could store @. Read it with its original ETag so
	// an administrator can replace it through the normal authenticated CAS.
	current, err := db.Override(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		return tx.PutOverride(repo, current.ETag, store.Override{
			Payload: []byte(`{"base_branch":"@","required_label":"ship"}`), ETag: `"old-writer"`,
		})
	}); err != nil {
		t.Fatal(err)
	}
	oldTag := get("@", "ship")
	if oldTag != `"old-writer"` {
		t.Fatalf("legacy override ETag = %q", oldTag)
	}
	const repairedBranch = "release/日本語@next.LOCK"
	const repair = `{"base_branch":"release/日本語@next.LOCK"}`
	requireCode(t, put(afterSparse, "repair-branch", repair), http.StatusConflict)
	repairedTag := checkConfig(put(oldTag, "repair-branch", repair), repairedBranch, "ship")
	if repairedTag == oldTag || get(repairedBranch, "ship") != repairedTag {
		t.Fatal("repair did not replace the legacy override")
	}
}
