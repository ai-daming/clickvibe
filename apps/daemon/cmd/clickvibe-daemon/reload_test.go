package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/service"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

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
		{Repo: "Acme/Managed", MaxActiveTasks: 2},
	}}, db)
	reader := repos
	run := func(body string, wantWake bool) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		hup := make(chan os.Signal, 1)
		hup <- syscall.SIGHUP
		close(hup)
		wakes := 0
		reloadOnSignal(ctx, hup, path, repos, func() { wakes++ })
		if wakes > 1 || (wakes == 1) != wantWake {
			t.Fatalf("wake count = %d, want wake = %v", wakes, wantWake)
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

	run(`{"max_concurrent_tasks":0,"repos":[{"repo":"acme/managed","max_active_tasks":4}]}`, false)
	check(3, 2, "")
	run(`{"max_concurrent_tasks":6,"repos":[{"repo":"acme/managed","max_active_tasks":4},
		{"repo":"acme/new","max_active_tasks":7}]}`, true)
	version := check(6, 4, "")
	if version == "" {
		t.Fatal("valid reload did not persist node settings")
	}
	run(`{"max_concurrent_tasks":9,"repos":[{"repo":"acme/managed","max_active_tasks":7},
		{"repo":"acme/new","max_active_tasks":-1}]}`, false)
	check(6, 4, version)

	// Force a write failure while both the old node settings and repo caps remain readable.
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec(`CREATE TRIGGER block_capacity BEFORE UPDATE ON node_overrides
			BEGIN SELECT RAISE(ABORT, 'test capacity write failure'); END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	run(`{"max_concurrent_tasks":9,"repos":[{"repo":"acme/managed","max_active_tasks":7}]}`, false)
	check(6, 4, version)
	if err := db.Change(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("DROP TRIGGER block_capacity")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	run(`{"max_concurrent_tasks":9,"repos":[{"repo":"acme/managed","enabled":true}]}`, true)
	check(9, 0, "")
	run(`{"node_id":"ignored"}`, true)
	check(3, 0, "")
}
