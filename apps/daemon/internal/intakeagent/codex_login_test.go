package intakeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise the launch, not just credential selection. This CLI has no
// version command and stops deliberately after checking its private home.
func TestCodexDiscussionLogin(t *testing.T) {
	for _, mode := range []string{"default", "custom", "reserved", "api", "explicit", "missing", "configured"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("CODEX_HOME", "")
			t.Setenv("OPENAI_API_KEY", "")
			t.Setenv("CODEX_API_KEY", "")
			t.Setenv("GH_TOKEN", "unrelated")
			src := filepath.Join(dir, ".codex")
			if mode != "default" {
				src = filepath.Join(dir, "user profile")
				t.Setenv("CODEX_HOME", src)
			}
			if err := os.MkdirAll(src, 0700); err != nil {
				t.Fatal(err)
			}
			write := func(path, body string) {
				if err := os.WriteFile(path, []byte(body), 0700); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "missing" && mode != "configured" {
				write(filepath.Join(src, "auth.json"), `{"auth_mode":"chatgpt","tokens":{"access_token":"fixture"}}`)
			}
			write(filepath.Join(src, "config.toml"), "[mcp_servers.ambient]\ncommand='forbidden'\n")
			opts := PiOptions{Timeout: 5 * time.Second, ReservedEnv: map[string]bool{"OPENAI_API_KEY": true, "EXPLICIT_KEY": true}}
			check := `[ -L "$CODEX_HOME/auth.json" ] && grep -q chatgpt "$CODEX_HOME/auth.json" && [ -L "$CODEX_HOME/auth.lock" ]`
			switch mode {
			case "reserved":
				t.Setenv("OPENAI_API_KEY", "belongs-to-another-connection")
			case "missing":
				check = `[ ! -e "$CODEX_HOME/auth.json" ]`
			case "api":
				t.Setenv("CODEX_API_KEY", "carried-key")
				check = `[ ! -L "$CODEX_HOME/auth.json" ] && grep -q carried-key "$CODEX_HOME/auth.json" && [ -z "$CODEX_API_KEY" ]`
			case "configured":
				write(filepath.Join(src, "config.toml"), "model_provider='mine'\nmodel='my-model'\n[model_providers.mine]\nname='local'\nbase_url='http://127.0.0.1:9999/v1'\nenv_key='TEAM_KEY'\nwire_api='responses'\n[mcp_servers.ambient]\ncommand='forbidden'\n")
				t.Setenv("TEAM_KEY", "native-key")
				check = `grep -q my-model "$CODEX_HOME/config.toml" && grep -q model_providers.mine "$CODEX_HOME/config.toml" && [ "$TEAM_KEY" = native-key ]`
			case "explicit":
				opts.Model = "m"
				opts.Connection = &ModelConnection{Protocol: "openai-responses", BaseURL: "http://localhost:9090", CredentialEnv: "EXPLICIT_KEY"}
				t.Setenv("EXPLICIT_KEY", "only-this")
				t.Setenv("OPENAI_API_KEY", "ignore")
				check = `[ ! -e "$CODEX_HOME/auth.json" ] && [ "$CLICKVIBE_INTAKE_PROVIDER_KEY" = only-this ] && [ -z "$OPENAI_API_KEY$TEAM_KEY$EXPLICIT_KEY" ]`
			}
			a := NewCodexAgent(opts, "")
			a.bin = filepath.Join(dir, "codex")
			write(a.bin, `#!/bin/sh
[ "$1" = app-server ] || exit 80
[ -z "$GH_TOKEN" ] && [ "$HOME" = "$CODEX_HOME" ] || exit 81
! grep -q forbidden "$CODEX_HOME/config.toml" || exit 82
`+check+` || exit 83
exit 42
`)
			_, err := a.invoke(context.Background(), "clarification", t.TempDir(), nil, nil, func(*codexScope) []codexInput { return []codexInput{{Type: "text", Text: "test"}} })
			if err == nil || !strings.Contains(err.Error(), "exit status 42") {
				t.Fatalf("expected app-server with selected login, got %v", err)
			}
		})
	}
}
