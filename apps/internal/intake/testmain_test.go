package intake

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain gives every Intake test an isolated home/config directory so the
// default durable call spool never touches the developer's real state.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "intake-test-home-")
	if err != nil {
		os.Exit(1)
	}
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		os.RemoveAll(root)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	// Never read the developer/host CLI configuration during tests.
	os.Unsetenv("PI_CODING_AGENT_DIR")
	os.Unsetenv("CODEX_HOME")
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}
