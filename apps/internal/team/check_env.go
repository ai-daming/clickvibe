package team

// Project-check credential isolation (#642): the check subprocess starts from
// the host environment with credential variables removed. The model CLIs keep
// their provider and Git credentials through the shared scrub; checks never
// need them, and their archived output must not carry them. Ordinary build,
// proxy, locale and check scratch variables stay unchanged.

import (
	"context"
	"os"
	"os/exec"
	"strings"
)

// checkCredentialEnv reports whether a host environment variable carries a
// credential or authentication entry point a project check must not receive.
// The prefixes match the existing credential isolation rule (ClickVibe,
// Feishu, GitHub and SSH credentials); the name check covers provider API
// keys, tokens, secrets, passwords and credentials without touching ordinary
// build variables.
//
// GIT_ variables are not filtered wholesale: ordinary build configuration
// such as GIT_CONFIG_NOSYSTEM and GIT_TERMINAL_PROMPT is provably supported
// by the checks and stays, and GIT_EDITOR and GIT_PAGER name an editor or
// pager program a git invocation may legitimately need — not credentials.
// Only the Git variables that hand git an
// authentication entry point or arbitrary credential-bearing config are
// removed: GIT_ASKPASS, GIT_SSH, GIT_SSH_COMMAND (credential helpers and
// remote-access commands), GIT_CONFIG_PARAMETERS and the
// GIT_CONFIG_COUNT/GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n tuple (arbitrary git
// config, e.g. http.extraHeader with credentials).
func checkCredentialEnv(key string) bool {
	key = envKey(key)
	switch key {
	case "PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR":
		return true
	}
	for _, prefix := range []string{"CV_", "CLICKVIBE_", "FEISHU_", "GH_", "GITHUB_", "SSH_"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	if strings.HasPrefix(key, "GIT_") {
		switch key {
		case "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT", "GIT_EDITOR", "GIT_PAGER":
			return false
		case "GIT_ASKPASS", "GIT_SSH", "GIT_SSH_COMMAND",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			return true
		}
		if strings.HasPrefix(key, "GIT_CONFIG_KEY_") || strings.HasPrefix(key, "GIT_CONFIG_VALUE_") {
			return true
		}
		// Any other GIT_ variable (GIT_TRACE_*, GIT_SSL_*, GIT_HTTP_*...) is
		// not a documented build input; keep it out of the check environment.
		return true
	}
	for _, part := range strings.Split(strings.ToUpper(key), "_") {
		switch part {
		case "TOKEN", "SECRET", "SECRETS", "PASSWORD", "PASSWD",
			"CREDENTIAL", "CREDENTIALS", "AUTH", "OAUTH", "KEY":
			return true
		}
		for _, suffix := range []string{"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL", "APIKEY"} {
			if len(part) > len(suffix) && strings.HasSuffix(part, suffix) {
				return true
			}
		}
	}
	return false
}

// checkBaseEnv is the host environment a check subprocess starts from:
// everything except credential variables. memberEnv and the cache overrides
// are appended by the caller afterwards.
func checkBaseEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || checkCredentialEnv(k) {
			continue
		}
		env = append(env, kv)
	}
	return env
}

// newCheckCommand builds the check subprocess command with the same process
// group, cancellation and wait contract as newCommand, but from the
// credential-isolated check base environment instead of the model base.
func newCheckCommand(ctx context.Context, argv []string, dir string, env []string) *exec.Cmd {
	cmd := newCommand(ctx, argv, dir, nil)
	cmd.Env = append(checkBaseEnv(), env...)
	return cmd
}
