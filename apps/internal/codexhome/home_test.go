package codexhome

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginRefreshAndRecovery(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := LinkLogin(dst, src); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(src, "auth.json")
	for _, value := range []string{"first", "refreshed"} {
		if err := os.WriteFile(file+".tmp", []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".tmp", file); err != nil {
			t.Fatal(err)
		}
		if err := LinkLogin(dst, src); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(filepath.Join(dst, "auth.json")); err != nil || string(data) != value {
			t.Fatal("lost refreshed login")
		}
	}
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, "auth.json"), []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := LinkLogin(dst, other); err == nil {
		t.Fatal("replaced login from another home")
	}
	if err := os.WriteFile(filepath.Join(src, "config.toml"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := LinkConfig(dst, src); err != nil {
			t.Fatal(err)
		}
	}
	if path, err := os.Readlink(filepath.Join(dst, "config.toml")); err != nil || path != filepath.Join(src, "config.toml") {
		t.Fatal("missing link to execution config")
	}
}

func TestNativeProviderUsesOnlyItsOwnSettings(t *testing.T) {
	dir := t.TempDir()
	vars := map[string]string{"CODEX_HOME": dir, "OPENAI_API_KEY": "not-selected", "TEAM_KEY": "selected"}
	get := func(key string) string { return vars[key] }
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const native = "model_provider='my-route'\n[model_providers.my-route]\nname='local'\nenv_key='TEAM_KEY'\n"
	write(native + "[model_providers.other]\nname='NOT_SELECTED'\n[mcp_servers.test]\ncommand='NOT_SELECTED'\n")
	dst := t.TempDir()
	policy, env, err := Discussion(dst, "approval_policy='never'\n[features]\nhooks=false", get)
	if err != nil || len(env) != 1 || env[0] != "TEAM_KEY=selected" || strings.Contains(policy, "NOT_SELECTED") || !strings.Contains(policy, "approval_policy='never'") {
		t.Fatal("wrong connection or replaced policy", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "auth.json")); !os.IsNotExist(err) {
		t.Fatal("unexpected built-in login")
	}
	for _, bad := range []string{"model='NOT_SELECTED", strings.Replace(native, "TEAM_KEY", "GH_TOKEN", 1), strings.Replace(native, "TEAM_KEY", "CLICKVIBE_DAEMON_TOKEN", 1)} {
		write(bad)
		if _, _, err := Discussion(t.TempDir(), "", get); err == nil || strings.Contains(err.Error(), "NOT_SELECTED") {
			t.Fatal("invalid settings should fail without echoing contents")
		}
	}
}
