//go:build darwin || linux

package team

// Entry wiring for env-backed CLI logins (#1015): provisioning happens
// inside provisionCLI at the one authoritative fresh-state boundary, so a
// member native-session generation prepared through the real launch entry
// (newSession + prepareMemberSession) carries the mapped file login — not
// only the ephemeral privateCLI path. The provisioned credential files sit
// at the state root, outside every allowlisted native-capture root, so the
// launch journal never collects them.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMemberSessionGenerationCarriesEnvLogin: a member supported by native
// session handling whose host state has no file login keeps working from a
// documented environment API-key variable — the real prepareMemberSession
// entry provisions the generation's own file login from the argv-named
// provider only.
func TestMemberSessionGenerationCarriesEnvLogin(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stateEnv    string
		stateSubdir string
		argv        []string
		authFile    string
	}{
		{name: "pi", stateEnv: "PI_CODING_AGENT_DIR", stateSubdir: "", argv: []string{"pi", "-p", "--provider", "anthropic", "--model", "anthropic/claude-sonnet-4"}, authFile: "auth.json"},
		{name: "claude", stateEnv: "CLAUDE_CONFIG_DIR", stateSubdir: ".claude", argv: []string{"claude", "-p"}, authFile: "settings.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Isolate ambient gateway/profile variables: a session carrying a
			// documented gateway login (the shape #1015 keeps compatible) must
			// not steer the provisioned login or leak into assertions.
			t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
			t.Setenv("ANTHROPIC_BASE_URL", "")
			home := t.TempDir()
			hostState := t.TempDir()
			if tc.stateSubdir != "" {
				hostState = filepath.Join(home, tc.stateSubdir)
				if err := os.MkdirAll(hostState, 0o700); err != nil {
					t.Fatal(err)
				}
				// Host configuration without a login of its own: the mixed
				// real-world case the augmentation must serve untouched.
				if err := os.WriteFile(filepath.Join(hostState, "settings.json"), []byte(`{"model":"claude-x","hooks":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(tc.stateEnv, hostState)
			t.Setenv("ANTHROPIC_API_KEY", "synthetic-entry-envlogin-1015")
			t.Setenv("OPENAI_API_KEY", "ambient-openai-dormant")
			t.Setenv("HOME", home)

			tm, _, _ := journalTeam(t)
			m := tm.members["api"]
			s := prepareMemberTest(t, tm, m, tc.argv...)
			g := s.native
			if g == nil || g.dir == "" {
				t.Fatalf("no member generation: %+v", g)
			}
			authPath := filepath.Join(g.dir, tc.authFile)
			data, err := os.ReadFile(authPath)
			if err != nil {
				// Provisioned auth material must not appear in test output.
				t.Fatalf("generation %s missing the provisioned env login: len=%d err=%v", tc.authFile, len(data), err)
			}
			if tc.name == "pi" && !strings.Contains(string(data), "synthetic-entry-envlogin-1015") {
				t.Fatalf("pi generation auth.json missing the named provider key: %q", data)
			}
			if strings.Contains(string(data), "ambient-openai-dormant") {
				t.Fatalf("a dormant host credential entered the generation (auth.json, len=%d)", len(data))
			}
			if tc.name == "claude" {
				if !strings.Contains(string(data), "apiKeyHelper") {
					t.Fatalf("claude generation settings.json lost its apiKeyHelper: %q", data)
				}
				keyData, err := os.ReadFile(filepath.Join(g.dir, "api-key"))
				if err != nil || !strings.Contains(string(keyData), "synthetic-entry-envlogin-1015") {
					// The api-key file is credential material: report shape, not value.
					t.Fatalf("claude generation api-key file unusable: len=%d err=%v", len(keyData), err)
				}
			}
			// The host configuration is never mutated by a member launch.
			if tc.name == "claude" {
				host, err := os.ReadFile(filepath.Join(hostState, "settings.json"))
				if err != nil || string(host) != `{"model":"claude-x","hooks":{}}` {
					t.Fatalf("host settings.json was touched: %q %v", host, err)
				}
			}
			// Credential files sit at the state root: outside every
			// allowlisted native-capture root, so the launch journal and
			// archive never collect them.
			files, _ := discoverNativeFiles(g.cli, g.dir, nativeJournalRoots(g.cli))
			for _, f := range files {
				switch f.Name {
				case "auth.json", "settings.json", "api-key", "api-key-helper.sh":
					t.Fatalf("provisioned credential file %s entered the native capture plan", f.Name)
				}
			}
		})
	}
}

// TestMemberSessionGenerationWithoutNamedProviderNotes: a Pi member whose
// argv names no provider gets no credential in its generation and its
// preparation surfaces a bounded note, instead of silently installing
// every ambient provider key.
func TestMemberSessionGenerationWithoutNamedProviderNotes(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-entry-envlogin-1015")

	tm, sink, _ := journalTeam(t)
	m := tm.members["api"]
	s := prepareMemberTest(t, tm, m, "pi", "-p", "--model", "glm-test")
	g := s.native
	if _, err := os.Stat(filepath.Join(g.dir, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("generation auth.json written without a named provider: %v", err)
	}
	found := sink.hasEvent("note", "env-backed CLI login not mapped")
	for _, e := range sink.events {
		if strings.Contains(e.Text, "synthetic-entry-envlogin-1015") {
			t.Fatalf("the note quotes a credential value: %q", e.Text)
		}
	}
	if !found {
		t.Fatal("no unmapped-login note recorded")
	}
}
