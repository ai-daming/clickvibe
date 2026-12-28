package intake

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realUserHome keeps the host home the test process was started with, so
// env-gated live login tests can point the ambient CLI configuration back
// at it.
var realUserHome string

// TestMain gives every Intake test an isolated home/config directory so the
// default durable call spool never touches the developer's real state.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "intake-test-home-")
	if err != nil {
		os.Exit(1)
	}
	originalHome := os.Getenv("HOME")
	home := filepath.Join(root, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		os.RemoveAll(root)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	realUserHome = originalHome
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	// The sandboxed production model entry (#1017) writes only inside its
	// per-call work directory, so every fake-CLI fixture artifact must live
	// there too. Pinning TMPDIR puts t.TempDir(), the per-call cv-model
	// directory and every fixture path inside one test root that the test
	// fixture hook (modelTempRootFixture) makes a writable grant; production
	// keeps the narrow per-call grant only.
	tmp := filepath.Join(root, "tmp")
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		os.RemoveAll(root)
		os.Exit(1)
	}
	os.Setenv("TMPDIR", tmp)
	modelTempRootFixture = func() string { return os.TempDir() }
	// Never read the developer/host CLI configuration during tests.
	os.Unsetenv("PI_CODING_AGENT_DIR")
	os.Unsetenv("CODEX_HOME")
	os.Unsetenv("CLAUDE_CONFIG_DIR")
	// Test-only fixture channel (#1015): the managed model environment is
	// built from a closed host allowlist in production; under test the
	// fake-CLI fixture channels below are explicitly admitted so the
	// fixtures keep working, while credentials, host identity and injection
	// names stay refused exactly as in production.
	modelEnvFixture = fixtureEnvAdmit
	code := m.Run()
	os.RemoveAll(root)
	os.Exit(code)
}

// fixtureEnvKeys names the fixture channels the fake CLIs read from the
// model environment; every FAKE_-prefixed name is admitted by prefix.
var fixtureEnvKeys = map[string]bool{
	"PROMPT_DUMP":  true,
	"FAKE_LOG":     true,
	"CALL_LOG":     true,
	"ARGV_OUT":     true,
	"JUDGE_DUMP":   true,
	"TOOLS_DUMP":   true,
	"REFUSE_FLAG":  true,
	"PI_ENV_OUT":   true,
	"PI_AUTH_DUMP": true,
}

// fixtureEnvAdmit decides one host variable name for the test fixture
// channel. Credentials, host identity and program-injection names are
// always refused even when a test registers them.
func fixtureEnvAdmit(key string) bool {
	if !fixtureEnvKeys[key] && !strings.HasPrefix(key, "FAKE_") {
		return false
	}
	switch key {
	case "FAKE_TOKEN", "FAKE_SECRET", "FAKE_API_KEY":
		return false
	}
	return true
}

func ambientHome(t *testing.T) string {
	return filepath.Join(filepath.Dir(os.TempDir()), "home")
}

// ambientHome returns the test ambient home directory (test-main's root
// home), which lies outside every writable grant of the sandboxed model
// entry. Fixtures that fake an ambient CLI configuration set HOME here
// instead of a temp directory: a home under the writable temp root would
// make the fsbox grant cover the home directory, which the isolation
// refuses by design.
