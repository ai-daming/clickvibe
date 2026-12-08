package api

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRepoConfigReadFailures(t *testing.T) {
	const repo = "example/project"
	db, err := store.Open(filepath.Join(t.TempDir(), "state.sqlite"), 20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	repos := service.NewRepos(config.Config{Repos: []config.Repo{{Repo: repo, BaseBranch: "dev"}}}, db)
	h := New(Options{Store: db, Token: "test-token", Repo: repos.Get})
	checkMissing := func(name string) {
		t.Helper()
		got := request(h, http.MethodGet, "/api/v1/repos/"+name+"/config", "", map[string]string{"Authorization": authHeader})
		requireAPIError(t, got, http.StatusNotFound, "not_found", "resource not found")
	}
	checkMissing("example/unknown")

	check := func(code, message string) {
		t.Helper()
		got := request(h, http.MethodGet, "/api/v1/repos/"+repo+"/config", "", map[string]string{"Authorization": authHeader})
		requireAPIError(t, got, http.StatusInternalServerError, code, message)
		// Emit the actual wire response for replay by the Bridge Intake test.
		t.Logf("repo config fixture: %d %q", got.Code, got.Body.String())
	}
	if err := db.Change(t.Context(), func(tx *store.Tx) error {
		return tx.PutOverride(repo, "", store.Override{
			Payload: []byte(`{"password":"private-payload-fixture","base_branch":`), ETag: `"legacy"`,
		})
	}); err != nil {
		t.Fatal(err)
	}
	check("invalid_saved_repo_override", "saved repository override is invalid")

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	check("repo_config_storage_unavailable", "repository configuration storage is unavailable")
	checkMissing("example/unknown")
}
