package cliauth

import (
	"path/filepath"
	"runtime"
)

// ClaudeConfigDir resolves the service user's settings before the child
// changes directory and receives its own session directory.
func ClaudeConfigDir(getenv func(string) string) string {
	dir := getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			return ""
		}
		dir = filepath.Join(home, ".claude")
	}
	abs, _ := filepath.Abs(dir)
	return abs
}

// ClaudeStorageDir selects the original login store when CLAUDE_CONFIG_DIR
// points at a private session directory. Always set CLAUDE_SECURESTORAGE_CONFIG_DIR,
// even when empty: the macOS default keychain entry has no directory suffix.
func ClaudeStorageDir(getenv func(string) string) string {
	if dir := getenv("CLAUDE_SECURESTORAGE_CONFIG_DIR"); dir != "" {
		abs, _ := filepath.Abs(dir)
		return abs
	}
	if runtime.GOOS == "darwin" && getenv("CLAUDE_CONFIG_DIR") == "" {
		return ""
	}
	return ClaudeConfigDir(getenv)
}
