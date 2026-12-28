package team

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The managed base environment shared by the member model launch, the check
// and the queue re-verification inherits neither model provider credentials
// nor arbitrary host configuration: only the closed allowlist (locale,
// terminal, TLS trust, proxies with userinfo stripped, Windows OS discovery)
// plus the controlled PATH. Any project script a model process or a check
// spawns therefore starts from an environment without login material in
// variables (#1015); provider authorization travels only inside the private
// per-identity CLI state files.
func TestProcBaseEnvDropsCredentialsAndHostConfig(t *testing.T) {
	for _, tc := range [][2]string{
		{"ANTHROPIC_API_KEY", "sk-ant-probe"},
		{"ANTHROPIC_AUTH_TOKEN", "anthropic-token-probe"},
		{"OPENAI_API_KEY", "sk-openai-probe"},
		{"CV_SERVER_TOKEN", "cv-token-probe"},
		{"GITHUB_TOKEN", "gh-token-probe"},
		{"GIT_ASKPASS", "/host/askpass"},
		{"GIT_CONFIG_COUNT", "1"},
		{"GIT_CONFIG_KEY_0", "http.extraheader"},
		{"GIT_CONFIG_VALUE_0", "AUTHORIZATION: basic probe"},
		{"CHECK_SUPPORTED_FLAG", "keep-me-visible"},
		{"GRADLE_USER_HOME", "/host/.gradle"},
		{"MAVEN_OPTS", "-Dmaven.repo.local=/host/m2"},
		{"SSH_AUTH_SOCK", "/host/agent.sock"},
		{"HOME", "/host/home"},
		{"TMPDIR", "/host/tmp"},
		{"XDG_CONFIG_HOME", "/host/.config"},
	} {
		t.Setenv(tc[0], tc[1])
	}
	env := procBaseEnv()
	envMap := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		envMap[k] = v
	}
	for _, tc := range [][2]string{
		{"ANTHROPIC_API_KEY", "sk-ant-probe"},
		{"ANTHROPIC_AUTH_TOKEN", "anthropic-token-probe"},
		{"OPENAI_API_KEY", "sk-openai-probe"},
		{"CV_SERVER_TOKEN", "cv-token-probe"},
		{"GITHUB_TOKEN", "gh-token-probe"},
		{"GIT_ASKPASS", "/host/askpass"},
		{"GIT_CONFIG_COUNT", "1"},
		{"GIT_CONFIG_KEY_0", "http.extraheader"},
		{"GIT_CONFIG_VALUE_0", "AUTHORIZATION: basic probe"},
		{"CHECK_SUPPORTED_FLAG", "keep-me-visible"},
		{"GRADLE_USER_HOME", "/host/.gradle"},
		{"MAVEN_OPTS", "-Dmaven.repo.local=/host/m2"},
		{"SSH_AUTH_SOCK", "/host/agent.sock"},
		// Personal and temporary roots are prepared per identity, never
		// inherited from the host.
		{"HOME", "/host/home"},
		{"TMPDIR", "/host/tmp"},
		{"XDG_CONFIG_HOME", "/host/.config"},
	} {
		if envMap[tc[0]] == tc[1] {
			t.Errorf("base environment inherited %s=%s", tc[0], tc[1])
		}
	}
	path, ok := envMap["PATH"]
	if !ok {
		t.Fatal("base environment missing controlled PATH")
	}
	// The controlled PATH keeps authorized absolute host directories only:
	// every absolute entry of the host PATH survives, and no relative or
	// working-directory entry enters.
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if d == "" || !filepath.IsAbs(d) || strings.ContainsRune(d, filepath.Separator) && false {
			continue
		}
		if !slices.Contains(filepath.SplitList(path), filepath.Clean(d)) {
			t.Errorf("controlled PATH dropped authorized absolute host entry %q: %q", d, path)
		}
	}
	for _, d := range filepath.SplitList(path) {
		if d != "" && !filepath.IsAbs(d) {
			t.Errorf("controlled PATH carries relative entry %q", d)
		}
	}
}
