package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// max_consecutive_design_trips must survive the persisted hot-config
// round-trip: an explicit zero stays zero across a fresh read and unrelated
// later PATCHes, and legacy payloads predating the field still inherit the
// configured default.
func TestRepoHotOverrideMaxConsecutiveDesignTripsPersists(t *testing.T) {
	ctx := context.Background()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"node_id":"test","state_dir":%q,"skills_dir":"skills",
		"defaults":{"max_consecutive_design_trips":3},
		"repos":[{"repo":"acme/example"}]
	}`, t.TempDir())))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(cfg.Database, 10)
	if err != nil {
		t.Fatal(err)
	}
	repos := Repos{Config: cfg, Store: db}
	_, tag, err := repos.Get(ctx, "acme/example")
	if err != nil {
		t.Fatal(err)
	}
	// PATCH an explicit zero (valid opt-out that disables early escalation).
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, _, err := repos.Update(ctx, tx, "acme/example", tag, []byte(`{"max_consecutive_design_trips":0}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(cfg.Database, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repos.Store = db
	if got, _, err := repos.Get(ctx, "acme/example"); err != nil || got.MaxConsecutiveDesignTrips != 0 {
		t.Fatalf("explicit zero lost after fresh Get: %+v err=%v", got, err)
	}
	if got, err := repos.Resolve(ctx, "acme/example"); err != nil || got.MaxConsecutiveDesignTrips != 0 {
		t.Fatalf("explicit zero lost after fresh Resolve: %+v err=%v", got, err)
	}

	// A later PATCH that does not mention the field must not resurrect the
	// inherited default: the persisted zero is reapplied.
	_, tag, err = repos.Get(ctx, "acme/example")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, _, err := repos.Update(ctx, tx, "acme/example", tag, []byte(`{"merge_policy":"auto-if-green"}`))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := repos.Get(ctx, "acme/example"); err != nil || got.MaxConsecutiveDesignTrips != 0 || got.MergePolicy != "auto-if-green" {
		t.Fatalf("unrelated PATCH lost explicit zero: %+v err=%v", got, err)
	}

	// A payload persisted before the field existed (no key present) still
	// inherits the configured default of 3.
	legacy := []byte(`{"required_label":"ship-it"}`)
	legacyTag := fmt.Sprintf("\"%x\"", sha256.Sum256(legacy))
	if err := db.Change(ctx, func(tx *store.Tx) error {
		current, err := tx.Override("acme/example")
		if err != nil {
			return err
		}
		return tx.PutOverride("acme/example", current.ETag, store.Override{Payload: legacy, ETag: legacyTag})
	}); err != nil {
		t.Fatal(err)
	}
	if got, _, err := repos.Get(ctx, "acme/example"); err != nil || got.MaxConsecutiveDesignTrips != 3 || got.RequiredLabel != "ship-it" {
		t.Fatalf("legacy override payload must inherit configured default: %+v err=%v", got, err)
	}
}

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
