package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestDiscussionNativeChildEnv(t *testing.T) {
	const (
		importedID   = "123e4567-e89b-42d3-a456-426614174000"
		unimportedID = "223e4567-e89b-42d3-a456-426614174000"
	)
	sessionDir := t.TempDir()
	workDir := t.TempDir()

	now := time.Now()
	rollout := filepath.Join(
		sessionDir, "codex", "sessions",
		now.Format("2006"), now.Format("01"), now.Format("02"),
		"rollout-"+now.Format("2006-01-02T15-04-05")+"-"+importedID+".jsonl",
	)
	if err := os.MkdirAll(filepath.Dir(rollout), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rollout, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	newReq := func(sessionID string) AgentRequest {
		return AgentRequest{
			Role:          config.Role{Backend: "codex"},
			SessionDir:    sessionDir,
			SessionID:     sessionID,
			WorkDir:       workDir,
			Env:           map[string]string{"CODEX_HOME": "original"},
			credentialEnv: map[string]string{"ONE_ROUTE_TOKEN": "fixture"},
		}
	}

	countKey := func(env []string, key string) (int, string) {
		count := 0
		value := ""
		prefix := key + "="
		for _, entry := range env {
			if strings.HasPrefix(entry, prefix) {
				count++
				value = strings.TrimPrefix(entry, prefix)
			}
		}
		return count, value
	}

	t.Run("imported codex home", func(t *testing.T) {
		req := newReq(importedID)
		env, err := (CLI{}).childEnv(req)
		if err != nil {
			t.Fatal(err)
		}

		wantHome := filepath.Join(sessionDir, "codex")
		if !filepath.IsAbs(wantHome) {
			t.Fatalf("expected absolute codex home, got %q", wantHome)
		}
		count, gotHome := countKey(env, "CODEX_HOME")
		if count != 1 {
			t.Fatalf("CODEX_HOME entries = %d, want 1", count)
		}
		if gotHome != wantHome {
			t.Fatalf("CODEX_HOME = %q, want %q", gotHome, wantHome)
		}
		if req.Env["CODEX_HOME"] != "original" {
			t.Fatalf("req.Env mutated: CODEX_HOME = %q, want original", req.Env["CODEX_HOME"])
		}
		if count, got := countKey(env, "ONE_ROUTE_TOKEN"); count != 1 || got != "fixture" {
			t.Fatalf("ONE_ROUTE_TOKEN = (%d, %q), want (1, fixture)", count, got)
		}
	})

	t.Run("unimported session keeps original env", func(t *testing.T) {
		req := newReq(unimportedID)
		env, err := (CLI{}).childEnv(req)
		if err != nil {
			t.Fatal(err)
		}
		if count, got := countKey(env, "CODEX_HOME"); count != 1 || got != "original" {
			t.Fatalf("CODEX_HOME = (%d, %q), want (1, original)", count, got)
		}
		if count, got := countKey(env, "ONE_ROUTE_TOKEN"); count != 1 || got != "fixture" {
			t.Fatalf("ONE_ROUTE_TOKEN = (%d, %q), want (1, fixture)", count, got)
		}
	})
}
