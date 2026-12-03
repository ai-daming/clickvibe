package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRepoHotOverridesPreserveEmptyLabelAndCredentialIdentity(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"node_id":"test","state_dir":%q,"skills_dir":"skills",
		"defaults":{"gh_config_dir":"/test/company","github_comment_feedback":true,"required_label":"ready"},
		"repos":[{"repo":"acme/example"}]
	}`, t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	path := cfg.Database
	db, err := store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	repos := Repos{Config: cfg, Store: db}
	_, initialTag, err := repos.Get(ctx, "ACME/EXAMPLE")
	if err != nil {
		t.Fatal(err)
	}
	update := func(expected string, payload string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			_, _, err := repos.Update(ctx, tx, "ACME/EXAMPLE", expected, []byte(payload))
			return err
		})
	}
	if err := update(initialTag, `{"required_label":"","enabled":false,"github_comment_feedback":false}`); err != nil {
		t.Fatal(err)
	}
	if err := update(initialTag, `{"merge_policy":"auto-if-green"}`); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("stale ETag should conflict: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repos.Store = db
	got, newTag, err := repos.Get(ctx, "acme/example")
	if err != nil || got.Enabled || got.GHConfigDir != "/test/company" || got.GitHubCommentFeedback ||
		got.RequiredLabel != "" || newTag == initialTag {
		t.Fatalf("unexpected effective config after reopening: %+v tag=%v err=%v", got, newTag, err)
	}
}
