package cliauth

import (
	"runtime"
	"testing"
)

func TestClaudeStorageDir(t *testing.T) {
	env := map[string]string{"HOME": "/service"}
	get := func(k string) string { return env[k] }
	if dir := ClaudeConfigDir(get); dir != "/service/.claude" {
		t.Fatalf("default config = %q", dir)
	}
	want := "/service/.claude"
	if runtime.GOOS == "darwin" {
		want = "" // Default keychain service has no per-directory suffix.
	}
	if got := ClaudeStorageDir(get); got != want {
		t.Fatalf("default store = %q, want %q", got, want)
	}
	env["CLAUDE_CONFIG_DIR"] = "/profile"
	if got := ClaudeStorageDir(get); got != "/profile" {
		t.Fatalf("custom store = %q", got)
	}
	env["CLAUDE_SECURESTORAGE_CONFIG_DIR"] = "/login"
	if dir := ClaudeConfigDir(get); dir != "/profile" {
		t.Fatalf("custom config = %q", dir)
	}
	if got := ClaudeStorageDir(get); got != "/login" {
		t.Fatalf("separate store = %q", got)
	}
}

func TestClaudeConfigDirWithoutHome(t *testing.T) {
	if dir := ClaudeConfigDir(func(string) string { return "" }); dir != "" {
		t.Fatalf("unexpected config dir = %q", dir)
	}
}
