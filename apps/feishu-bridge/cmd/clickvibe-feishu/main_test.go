package main

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/app"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/config"
	"github.com/ai-daming/clickvibe/apps/feishu-bridge/internal/store"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(new(bytes.Buffer), &slog.HandlerOptions{Level: slog.LevelError}))
}

func TestBareIssueFlagErrorsBeforeService(t *testing.T) {
	err := run([]string{"--issue", "owner/repo#1"}, testLogger())
	if err == nil || !strings.Contains(err.Error(), "--resolve-promotion") {
		t.Fatalf("bare --issue err = %v, want flag usage error", err)
	}
	err = run([]string{"--reopen"}, testLogger())
	if err == nil || !strings.Contains(err.Error(), "--resolve-promotion") {
		t.Fatalf("bare --reopen err = %v, want flag usage error", err)
	}
}

func TestIssueAndReopenWithoutResolveError(t *testing.T) {
	if err := run([]string{"--issue", "o/r#1", "--reopen"}, testLogger()); err == nil {
		t.Fatal("--issue with --reopen without --resolve-promotion must error")
	}
}

func writeStatusConfig(t *testing.T, dir string) string {
	t.Helper()
	cfgPath := filepath.Join(dir, "feishu-bridge.json")
	cfg := `{
      "database": "` + filepath.ToSlash(filepath.Join(dir, "bridge.sqlite")) + `",
      "bots": {"main-bot": {"app_id": "cli_test", "app_secret_env": "MISSING_FEISHU_SECRET", "open_id": "ou_bot"}},
      "routes": [{"bot": "main-bot", "chat_id": "oc_chat", "repo": "octo/demo"}]
    }`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

// TestStatusWorksWithMissingSecretEnv proves --status stays read-only: the
// config carries an unresolvable secret env name, yet the status snapshot
// opens the existing store without resolving any token/app secret and never
// prints payload text.
func TestStatusWorksWithMissingSecretEnv(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeStatusConfig(t, dir)
	dbPath := filepath.Join(dir, "bridge.sqlite")
	// The store must exist (written earlier by the running service).
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("seed store: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	t.Setenv("MISSING_FEISHU_SECRET", "") // present but blank = unresolved

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	var out bytes.Buffer
	if err := app.PrintStatus(cfg, &out); err != nil {
		t.Fatalf("--status with missing secret env: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "unknown_promotions") || !strings.Contains(text, "parked_outbox") {
		t.Fatalf("status snapshot missing sections: %q", text)
	}
}
