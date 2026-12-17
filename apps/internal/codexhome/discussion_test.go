package codexhome

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDiscussionProviderHeaderEnv(t *testing.T) {
	src := t.TempDir()
	const config = `model_provider = "team"
[model_providers.team]
env_key = "TEAM_TOKEN"
env_http_headers = { X-Org = "ORG_ID", X-Team = "TEAM_TOKEN", X-Unset = "UNSET" }
[model_providers.other]
env_key = "OTHER_KEY"
[model_providers.other.env_http_headers]
X-Other = "OTHER_HEADER"
`
	if err := os.WriteFile(filepath.Join(src, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CODEX_HOME": src, "TEAM_TOKEN": "fixture-key", "ORG_ID": "fixture-org", "OTHER_KEY": "unused", "OTHER_HEADER": "unused"}
	policy, vars, err := Discussion(t.TempDir(), "", func(key string) string {
		if strings.HasPrefix(key, "OTHER_") {
			t.Error("looked up credentials of an unselected provider")
		}
		return env[key]
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(vars)
	if !slices.Equal(vars, []string{"ORG_ID=fixture-org", "TEAM_TOKEN=fixture-key"}) {
		t.Error("selected provider must receive each referenced credential exactly once")
	}
	if !strings.Contains(policy, "ORG_ID") || strings.Contains(policy, "OTHER_") || strings.Contains(policy, "fixture-") {
		t.Error("private config must contain only references to selected provider credentials")
	}
}

func TestDiscussionReservedProviderHeaderEnv(t *testing.T) {
	for _, name := range []string{"GH_TOKEN", "CLICKVIBE_DAEMON_TOKEN", "FEISHU_APP_SECRET", "LARK_TOKEN", "BAD=NAME"} {
		t.Run(name, func(t *testing.T) {
			src := t.TempDir()
			txt := "model_provider='team'\n[model_providers.team.env_http_headers]\nX-Secret='" + name + "'\n"
			if err := os.WriteFile(filepath.Join(src, "config.toml"), []byte(txt), 0600); err != nil {
				t.Fatal(err)
			}
			_, _, err := Discussion(t.TempDir(), "", func(key string) string {
				if key == name {
					t.Error("read a reserved variable")
				}
				if key == "CODEX_HOME" {
					return src
				}
				return ""
			})
			if err == nil || err.Error() != "reserved Codex provider credential" {
				t.Fatalf("expected a redacted credential error, got %v", err)
			}
		})
	}
}
