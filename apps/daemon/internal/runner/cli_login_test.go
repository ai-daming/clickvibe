package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestImportedLeadKeepsNativeLogin(t *testing.T) {
	for _, backend := range []string{"codex", "claude"} {
		t.Run(backend, func(t *testing.T) {
			source := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			t.Setenv("CODEX_HOME", source)
			t.Setenv("CLAUDE_CONFIG_DIR", source)
			t.Setenv("CLAUDE_SECURESTORAGE_CONFIG_DIR", "")
			t.Setenv("OPENAI_API_KEY", "")
			t.Setenv("CODEX_API_KEY", "")
			cfg := AgentRequest{
				Role: config.Role{Backend: backend}, SessionID: dnTestID,
				SessionDir: t.TempDir(), WorkDir: t.TempDir(),
			}
			topic := t.TempDir()
			if backend == "codex" {
				dnWriteCodexSource(t, topic, "2026/12/17", "rollout-x-"+dnTestID+".jsonl", dnTestID)
				dnWrite(t, filepath.Join(source, "auth.json"), []byte("fixture"), 0600)
				dnWrite(t, filepath.Join(source, "config.toml"), []byte("model = 'configured'"), 0600)
			} else {
				dnWrite(t, filepath.Join(source, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://provider.example"}}`), 0600)
				dnWrite(t, filepath.Join(topic, "claude", "projects", "p", dnTestID+".jsonl"), []byte("{}\n"), 0600)
			}
			if err := adoptDiscussionNative(backend, topic, cfg.SessionDir, cfg.WorkDir, cfg.SessionID); err != nil {
				t.Fatal(err)
			}
			sessionHome := filepath.Join(cfg.SessionDir, backend)
			for range 2 { // cold start, then a fresh process after takeover
				env, err := (CLI{}).childEnv(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if backend == "claude" {
					if !slices.Contains(env, "CLAUDE_CONFIG_DIR="+sessionHome) || !slices.Contains(env, "CLAUDE_SECURESTORAGE_CONFIG_DIR="+source) {
						t.Fatal("Claude lost its transcript or native login")
					}
					if link, err := os.Readlink(filepath.Join(sessionHome, "settings.json")); err != nil || link != filepath.Join(source, "settings.json") {
						t.Fatalf("Claude lost its native connection settings: %v", err)
					}
					continue
				}
				if !slices.Contains(env, "CODEX_HOME="+sessionHome) {
					t.Fatal("Codex lost the imported transcript")
				}
				for _, name := range []string{"config.toml", "auth.json", "auth.lock"} {
					link, err := os.Readlink(filepath.Join(sessionHome, name))
					if err != nil || link != filepath.Join(source, name) {
						t.Fatalf("missing native reference to %q: %v", name, err)
					}
				}
			}
			if backend == "codex" {
				// Never overwrite a different file in a persistent session.
				path := filepath.Join(sessionHome, "auth.json")
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				dnWrite(t, path, []byte("other user"), 0600)
				if _, err := (CLI{}).childEnv(cfg); err == nil || strings.Contains(err.Error(), "other user") {
					t.Fatalf("expected safe error on conflicting login, got %v", err)
				}
				if b, err := os.ReadFile(filepath.Join(source, "auth.json")); err != nil || string(b) != "fixture" {
					t.Fatal("source credential was changed")
				}
			}
		})
	}
}

func TestExecutionProviderIsolatesAmbientLogin(t *testing.T) {
	for _, backend := range []string{"pi", "claude", "codex"} {
		t.Run(backend, func(t *testing.T) {
			all := map[string][]string{
				"pi":     {"PI_CODING_AGENT_DIR", "OPENAI_API_KEY", "GEMINI_API_KEY", "DEEPSEEK_API_KEY", "ZAI_API_KEY"},
				"claude": {"CLAUDE_SECURESTORAGE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_AUTH_TOKEN"},
				"codex":  {"CODEX_ACCESS_TOKEN", "OPENAI_API_KEY", "OPENAI_BASE_URL"},
			}
			for _, key := range all[backend] {
				t.Setenv(key, "ambient-value")
			}
			cfg := SessionConfig{Role: config.Role{Backend: backend, Model: "m", Provider: "svc"}, SessionDir: t.TempDir()}
			cli := CLI{}
			conn := config.ModelConnection{BaseURL: "https://svc.example", CredentialEnv: "SVC_KEY"}
			var err error
			cfg.credentialEnv, err = cli.applyConnection(&cfg, "svc", conn, "selected")
			if err != nil {
				t.Fatal(err)
			}
			env, err := cli.childEnv(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, key := range all[backend] {
				if slices.Contains(env, key+"=ambient-value") {
					t.Errorf("competing %s reached %s", key, backend)
				}
			}
			cfg.Env = map[string]string{all[backend][1]: "competing"}
			if _, err = cli.childEnv(cfg); err == nil || !strings.Contains(err.Error(), "competing") {
				t.Fatalf("competing override was accepted: %v", err)
			}
		})
	}
}

func TestCodexExecutionCredentials(t *testing.T) {
	for _, mode := range []string{"openai", "codex", "configured", "explicit", "reserved", "invalid base"} {
		t.Run(mode, func(t *testing.T) {
			home, bin := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("CODEX_HOME", "")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("OPENAI_API_KEY", "fixture-first")
			t.Setenv("CODEX_API_KEY", "fixture-second")
			t.Setenv("CODEX_ACCESS_TOKEN", "fixture-access")
			t.Setenv("OPENAI_BASE_URL", "https://carried.example/v1")
			t.Setenv("TEAM_KEY", "fixture-team")
			t.Setenv("CV_DRIVER_BACKEND", "codex")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CV_DRIVER_FIXTURE", exe)
			cli := CLI{}
			req := AgentRequest{Role: config.Role{Backend: "codex", Model: "default"}, ReadOnly: true, SessionDir: t.TempDir(), WorkDir: t.TempDir()}
			check := `case "$*" in *'base_url="https://carried.example/v1"'*'env_key="OPENAI_API_KEY"'*) ;; *) exit 81;; esac
[ "$OPENAI_API_KEY" = fixture-first ] && [ -z "$CODEX_API_KEY$CODEX_ACCESS_TOKEN" ] || exit 82`
			switch mode {
			case "codex":
				t.Setenv("OPENAI_API_KEY", "")
				t.Setenv("OPENAI_BASE_URL", "")
				check = `case "$*" in *'base_url="https://api.openai.com/v1"'*'env_key="CODEX_API_KEY"'*) ;; *) exit 83;; esac
[ "$CODEX_API_KEY" = fixture-second ] || exit 84`
			case "configured":
				dnWrite(t, filepath.Join(home, ".codex", "config.toml"), []byte("model_provider='local'\n[model_providers.local]\nenv_key='TEAM_KEY'\n"), 0600)
				check = `case "$*" in *'model_provider='*) exit 85;; esac
[ "$TEAM_KEY" = fixture-team ] || exit 86`
			case "explicit":
				cli.ModelConnections = map[string]config.ModelConnection{"team": {Protocol: "openai-responses", BaseURL: "http://team.example/v1", CredentialEnv: "TEAM_KEY"}}
				req.Role.Provider, req.Role.Model = "team", "m"
				check = `case "$*" in *'base_url="http://team.example/v1"'*'env_key="TEAM_KEY"'*) ;; *) exit 87;; esac
[ "$TEAM_KEY" = fixture-team ] && [ -z "$OPENAI_API_KEY$CODEX_API_KEY$OPENAI_BASE_URL$CODEX_ACCESS_TOKEN" ] || exit 88`
			case "reserved":
				cli.ControlTokenEnv = "OPENAI_API_KEY"
				cli.ModelConnections = map[string]config.ModelConnection{"other": {CredentialEnv: "CODEX_API_KEY"}}
				check = `case "$*" in *'model_provider='*) exit 89;; esac
[ -z "$OPENAI_API_KEY$CODEX_API_KEY" ] || exit 90`
			case "invalid base":
				t.Setenv("OPENAI_BASE_URL", "https://fixture-secret@carried.example/v1")
			}
			writeScript(t, bin, "codex", `#!/bin/sh
[ "$1" = app-server ] || exit 78
case "$*" in *fixture-*) exit 79;; esac
`+check+`
exec "$CV_DRIVER_FIXTURE" -test.run '^TestSessionDriverHelper$'
`)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			d := NewSessionDriverWithCLI(cli)
			defer d.Close()
			err = d.Start(ctx, req)
			if mode == "invalid base" {
				if err == nil || strings.Contains(err.Error(), "fixture-secret") || !strings.Contains(err.Error(), "OPENAI_BASE_URL") {
					t.Fatalf("unsafe base URL error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if mode == "openai" && strings.Contains(d.(*stdioDriver).redactSecrets("fixture-first"), "fixture-first") {
				t.Fatal("key not redacted")
			}
			if _, e := os.Stat(filepath.Join(req.SessionDir, "codex", "auth.json")); !os.IsNotExist(e) {
				t.Fatal("persisted a service key")
			}
		})
	}
}
