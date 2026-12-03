package service

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

func TestRepoHotOverridesPreserveEmptyRulesAndCredentialIdentity(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"node_id":"test","state_dir":%q,"skills_dir":"skills",
		"control_api":{"enabled":false},
		"defaults":{"gh_config_dir":"/test/company","github_comment_feedback":true},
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
	if err := update(initialTag, `{"admission":{"ignore_labels":[],"ignore_title_prefixes":[],"ignore_body_marker":""},"enabled":false,"max_task_duration_hours":0,"github_comment_feedback":false}`); err != nil {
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
	if err != nil || got.Enabled || got.GHConfigDir != "/test/company" || got.MaxTaskDurationHours != 0 || got.GitHubCommentFeedback ||
		len(got.Admission.IgnoreLabels) != 0 || len(got.Admission.IgnoreTitlePrefixes) != 0 ||
		got.Admission.IgnoreBodyMarker != "" || newTag == initialTag {
		t.Fatalf("unexpected effective config after reopening: %+v tag=%v err=%v", got, newTag, err)
	}
}
