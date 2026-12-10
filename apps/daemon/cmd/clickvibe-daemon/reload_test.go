package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestReloadOnSignalValidatesBeforePersisting drives one synchronous reload
// per closed channel, so a plain local slice records the ordered Pi cap,
// queue notify and wake effects: the cap may only move after a successful
// apply, the queue waiters may only wake on the committed publication, and
// the scheduler wake comes last.
func TestReloadOnSignalValidatesBeforePersisting(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	db, err := store.Open(filepath.Join(dir, "state.db"), 100)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	repos := service.NewRepos(config.Config{Repos: []config.Repo{
		{Repo: "Acme/Managed", BaseBranch: "main", MergePolicy: "manual",
			MaxWorkersPerTask: 2, MaxReviewRounds: 2, WorkerTurnTimeoutMinutes: 120, MaxActiveTasks: 2,
			Roles: config.Roles{Lead: config.Role{Backend: "pi"}, Worker: config.Role{Backend: "pi"}, Reviewer: config.Role{Backend: "pi"}}},
	}}, db)
	reader := repos
	var effects []string
	setPiLimit := func(limit int) { effects = append(effects, fmt.Sprintf("pi=%d", limit)) }
	notifyQueue := func() { effects = append(effects, "notify") }
	wake := func() { effects = append(effects, "wake") }
	run := func(body string, want ...string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		hup := make(chan os.Signal, 1)
		hup <- syscall.SIGHUP
		close(hup)
		before := len(effects)
		reloadOnSignal(ctx, hup, path, repos, setPiLimit, notifyQueue, wake)
		if got := effects[before:]; !slices.Equal(got, want) {
			t.Fatalf("reload effects = %v, want %v", got, want)
		}
	}
	check := func(wantNode, wantRepo int, wantVersion string) string {
		t.Helper()
		settings, err := db.NodeSettings(ctx, 3)
		if err != nil || settings.Capacity != wantNode || (wantVersion != "" && settings.ETag != wantVersion) {
			t.Fatalf("node settings = %+v, err = %v; want capacity %d, version %q", settings, err, wantNode, wantVersion)
		}
		all, err := reader.All(ctx)
		if err != nil || len(all) != 1 || all[0].Repo != "Acme/Managed" || all[0].MaxActiveTasks != wantRepo {
			t.Fatalf("effective repos = %+v, err = %v; want startup repo with cap %d", all, err, wantRepo)
		}
		return settings.ETag
	}

	run(`{"max_concurrent_tasks":0,"repos":[{"repo":"acme/managed","max_active_tasks":4}]}`)
	check(3, 2, "")
	run(`{"max_concurrent_tasks":6,"max_concurrent_pi_turns":2,"repos":[{"repo":"acme/managed","max_active_tasks":4},
		{"repo":"acme/new","max_active_tasks":7}]}`, "pi=2", "notify", "wake")
	version := check(6, 4, "")
	if version == "" {
		t.Fatal("valid reload did not persist node settings")
	}
	// The invalid repo cap keeps a valid Pi value, so the repo rule alone
	// must block the cap move and the wake.
	run(`{"max_concurrent_tasks":9,"max_concurrent_pi_turns":2,"repos":[{"repo":"acme/managed","max_active_tasks":7},
		{"repo":"acme/new","max_active_tasks":-1}]}`)
	check(6, 4, version)
	// An invalid Pi value blocks otherwise valid node and repo updates too.
	run(`{"max_concurrent_tasks":9,"max_concurrent_pi_turns":0,"repos":[{"repo":"acme/managed","max_active_tasks":7},
		{"repo":"acme/new","max_active_tasks":7}]}`)
	check(6, 4, version)

	// Force a write failure while both the old node settings and repo caps remain readable.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER block_capacity BEFORE UPDATE ON node_overrides
			BEGIN SELECT RAISE(ABORT, 'test capacity write failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	run(`{"max_concurrent_tasks":9,"repos":[{"repo":"acme/managed","max_active_tasks":7}]}`)
	check(6, 4, version)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TRIGGER block_capacity")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// Omitting the Pi field reloads the documented default.
	run(`{"max_concurrent_tasks":9,"repos":[{"repo":"acme/managed","enabled":true}]}`, "pi=4", "notify", "wake")
	check(9, 0, "")
	run(`{"node_id":"ignored"}`, "pi=4", "notify", "wake")
	check(3, 0, "")
}
