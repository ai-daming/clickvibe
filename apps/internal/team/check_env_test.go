package team

import "testing"

// GIT_ boundary for the check credential filter (#642): ordinary build
// configuration such as GIT_CONFIG_NOSYSTEM and GIT_TERMINAL_PROMPT stays in
// the check environment; credential and arbitrary-config entry points are
// removed.
func TestCheckCredentialEnvGitBoundary(t *testing.T) {
	t.Parallel()
	kept := []string{
		"GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT",
	}
	removed := []string{
		"GIT_ASKPASS", "GIT_SSH", "GIT_SSH_COMMAND",
		"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
		"GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_1",
		"GIT_TRACE_PACKET", "GIT_SSL_KEY", "GIT_HTTP_PROXY_AUTHMETHOD",
		"GH_TOKEN", "SSH_AUTH_SOCK", "CUSTOM_AUTH_TOKEN", "AWS_SECRET_ACCESS_KEY",
	}
	for _, k := range kept {
		if checkCredentialEnv(k) {
			t.Errorf("checkCredentialEnv(%q) = true, want kept", k)
		}
	}
	for _, k := range removed {
		if !checkCredentialEnv(k) {
			t.Errorf("checkCredentialEnv(%q) = false, want removed", k)
		}
	}
}
