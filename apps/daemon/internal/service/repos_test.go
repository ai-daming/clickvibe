package service

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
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

func TestRepoOverrideETagStrongTokenLifecycle(t *testing.T) {
	ctx := t.Context()
	const repo = "acme/example"
	payload := []byte(`{"required_label":"ship-it"}`)
	fallback := fmt.Sprintf("\"%x\"", sha256.Sum256(payload))
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"node_id":"test","state_dir":%q,"repos":[{"repo":%q}]
	}`, t.TempDir(), repo)))
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, stored, exposed string
	}{
		{"strong", `"legacy-v1"`, `"legacy-v1"`},
		{"quoted empty opaque tag", `""`, `""`},
		{"quoted non-ASCII above U+00FF", `"旧版本"`, fallback},
		{"quoted café (non-ASCII)", `"café-v1"`, fallback},
		{"missing", "", fallback},
		{"unquoted", "legacy", fallback},
		{"wildcard", "*", fallback},
		{"weak", `W/"legacy"`, fallback},
		{"newline", "\"line\nbreak\"", fallback},
		{"obs-text (invalid UTF-8)", "\"\xff\"", fallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 10)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			repos := Repos{Config: cfg, Store: db}
			if err := db.Change(ctx, func(tx *store.Tx) error {
				return tx.PutOverride(repo, "", store.Override{Payload: payload, ETag: tc.stored})
			}); err != nil {
				t.Fatal(err)
			}

			got, exposed, err := repos.Get(ctx, repo)
			if err != nil || exposed != tc.exposed || got.RequiredLabel != "ship-it" {
				t.Fatalf("GET label = %q, ETag = %q, err = %v; want ship-it and %q", got.RequiredLabel, exposed, err, tc.exposed)
			}

			update := func(match string) (string, error) {
				var next string
				err := db.Change(ctx, func(tx *store.Tx) error {
					_, etag, err := repos.Update(ctx, tx, repo, match, []byte(`{"required_label":"ship-it-v2"}`))
					next = etag
					return err
				})
				return next, err
			}
			mismatches := []string{`"stale"`}
			if tc.stored != tc.exposed {
				mismatches = append(mismatches, tc.stored)
			}
			for _, match := range mismatches {
				if _, err := update(match); !errors.Is(err, store.ErrConflict) {
					t.Fatalf("update with %q returned %v, want conflict", match, err)
				}
			}
			unchanged, err := db.Override(ctx, repo)
			if err != nil || unchanged.ETag != tc.stored || string(unchanged.Payload) != string(payload) {
				t.Fatalf("override changed before successful update: %+v, err = %v", unchanged, err)
			}

			next, err := update(exposed)
			if err != nil {
				t.Fatal(err)
			}
			saved, err := db.Override(ctx, repo)
			want := fmt.Sprintf("\"%x\"", sha256.Sum256(saved.Payload))
			if err != nil || saved.ETag != want || next != want || next == exposed {
				t.Fatalf("stored ETag = %q, update ETag = %q, err = %v; want fresh %q", saved.ETag, next, err, want)
			}
			got, etag, err := repos.Get(ctx, repo)
			if err != nil || etag != next || got.RequiredLabel != "ship-it-v2" {
				t.Fatalf("GET after update label = %q, ETag = %q, err = %v", got.RequiredLabel, etag, err)
			}
		})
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

func TestRepoHotOverridesPreserveProtectedPathsFileConfig(t *testing.T) {
	ctx := t.Context()
	const name = "acme/example"
	load := func(pattern string) config.Config {
		t.Helper()
		cfg, err := config.Parse(fmt.Appendf(nil, `{
			"node_id":"test", "state_dir":"/tmp/clickvibe",
			"repos":[{"repo":%q,"protected_paths":[%q]}]
		}`, name, pattern))
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "daemon.sqlite"), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	repos := Repos{Config: load("core/**"), Store: db}
	_, tag, err := repos.Get(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	update := func(etag, payload string) error {
		return db.Change(ctx, func(tx *store.Tx) error {
			_, _, err := repos.Update(ctx, tx, name, etag, []byte(payload))
			return err
		})
	}
	if err := update(tag, `{"merge_policy":"auto-if-green"}`); err != nil {
		t.Fatal(err)
	}
	got, next, err := repos.Get(ctx, name)
	if err != nil || !slices.Equal(got.ProtectedPaths, []string{"core/**"}) || got.MergePolicy != "auto-if-green" {
		t.Fatalf("hot patch lost effective policy: %+v, %v", got, err)
	}
	if err := update(next, `{"protected_paths":[]}`); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("unexpected hot patch result: %v", err)
	}
	persisted, err := db.Override(ctx, name)
	if err != nil || strings.Contains(string(persisted.Payload), "protected_paths") {
		t.Fatalf("protected paths reached the persisted hot payload: %+v, %v", persisted, err)
	}
	// A restart sees the new file setting alongside the persisted override.
	restarted := Repos{Config: load("release/**"), Store: db}
	got, readTag, err := restarted.Get(ctx, name)
	if err != nil || !slices.Equal(got.ProtectedPaths, []string{"release/**"}) ||
		got.MergePolicy != "auto-if-green" || readTag != next {
		t.Fatalf("restart did not preserve the applied settings: %+v, %v", got, err)
	}
}
