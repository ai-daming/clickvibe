package intakeagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const piConnScript = `#!/bin/sh
for a in "$@"; do echo "arg:$a"; done
while IFS= read -r line; do echo "envline:$line"; done < /dev/null
env | sort | while IFS= read -r kv; do echo "env:$kv"; done
cp -p "$PI_CODING_AGENT_DIR/models.json" ./models-snapshot.json
echo '{"ok":true}'
`

func writePiFake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "pi")
	if err := os.WriteFile(bin, []byte(piConnScript), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestPiConnectionInvocation(t *testing.T) {
	opts := PiOptions{
		Model:        "gpt-5.1",
		WorkCacheDir: t.TempDir(),
		Timeout:      5 * time.Second,
		Env:          map[string]string{"MY_KEY": "secret-key", "OTHER_SECRET": "nope"},
		Connection:   &ModelConnection{Protocol: "openai-responses", BaseURL: "http://127.0.0.1:9/v1", CredentialEnv: "MY_KEY"},
	}
	p := NewPiAgent(opts)
	p.bin = writePiFake(t)
	work := t.TempDir()
	out, err := p.runPi(context.Background(), work, piIntakeArgs(p.model, "/guard"), "hi", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("runPi failed: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "arg:--model") || !strings.Contains(s, "arg:clickvibe-intake/gpt-5.1") {
		t.Fatalf("model selector not rerouted:\n%s", s)
	}
	var agentDir string
	var sawKey bool
	for _, line := range strings.Split(s, "\n") {
		if v, ok := strings.CutPrefix(line, "env:PI_CODING_AGENT_DIR="); ok {
			agentDir = v
		}
		if line == "env:CLICKVIBE_INTAKE_PROVIDER_KEY=secret-key" {
			sawKey = true
		}
		if strings.Contains(line, "OTHER_SECRET") {
			t.Fatalf("unrelated credential leaked into process env:\n%s", s)
		}
	}
	if agentDir == "" || !sawKey {
		t.Fatalf("missing agent dir or key in env:\n%s", s)
	}
	data, err := os.ReadFile(filepath.Join(work, "models-snapshot.json"))
	if err != nil {
		t.Fatalf("models.json unreadable: %v", err)
	}
	m := string(data)
	for _, want := range []string{
		`"clickvibe-intake"`, `"baseUrl":"http://127.0.0.1:9/v1"`,
		`"apiKey":"$CLICKVIBE_INTAKE_PROVIDER_KEY"`, `"api":"openai-responses"`, `"id":"gpt-5.1"`,
	} {
		if !strings.Contains(m, want) {
			t.Fatalf("models.json missing %s:\n%s", want, m)
		}
	}
	if strings.Contains(m, "secret-key") {
		t.Fatalf("models.json must not embed the raw key:\n%s", m)
	}
	if st, err := os.Stat(filepath.Join(work, "models-snapshot.json")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("models.json must be 0600, got %v %v", st, err)
	}
}

func TestPiConnectionFailsClosed(t *testing.T) {
	base := PiOptions{Model: "m", WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second}
	cases := []struct {
		name       string
		conn       *ModelConnection
		env        map[string]string
		ambientKey bool
	}{
		{"missing key", &ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "MY_KEY"},
			map[string]string{"OPENAI_API_KEY": "ambient"}, true},
		{"empty credential env", &ModelConnection{Protocol: "openai-responses", BaseURL: "http://x"},
			map[string]string{"OPENAI_API_KEY": "ambient"}, true},
		{"bad protocol", &ModelConnection{Protocol: "anthropic", BaseURL: "http://x", CredentialEnv: "MY_KEY"},
			map[string]string{"MY_KEY": "k"}, true},
		{"no endpoint", &ModelConnection{Protocol: "openai-responses", CredentialEnv: "MY_KEY"},
			map[string]string{"MY_KEY": "k"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.ambientKey {
				t.Setenv("OPENAI_API_KEY", "ambient")
			}
			opts := base
			opts.Connection, opts.Env = tc.conn, tc.env
			p := NewPiAgent(opts)
			p.bin = writePiFake(t)
			_, err := p.runPi(context.Background(), t.TempDir(), piIntakeArgs(p.model, "/guard"), "hi", nil, nil, nil, nil)
			if err == nil || !strings.Contains(err.Error(), "explicit connection misconfigured") {
				t.Fatalf("expected fail-closed error, got %v", err)
			}
		})
	}
}

func TestPiLegacyInvocationUnchanged(t *testing.T) {
	t.Setenv("MY_KEY", "legacy")
	p := NewPiAgent(PiOptions{Model: "m", WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second, PassEnv: []string{"MY_KEY"}})
	p.bin = writePiFake(t)
	out, err := p.runPi(context.Background(), t.TempDir(), piDedupeArgs(p.model), "hi", nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("runPi failed: %v", err)
	}
	s := string(out)
	if !strings.Contains(s, "arg:--model") || !strings.Contains(s, "arg:m\n") || strings.Contains(s, "clickvibe-intake/") {
		t.Fatalf("legacy model selector changed:\n%s", s)
	}
	if !strings.Contains(s, "env:MY_KEY=legacy") || strings.Contains(s, "PI_CODING_AGENT_DIR") {
		t.Fatalf("legacy env behavior changed:\n%s", s)
	}
}

func TestCodexConnectionConfig(t *testing.T) {
	cfg := codexConnectionConfig("http://127.0.0.1:9/v1")
	idx := strings.Index(cfg, "model_provider = \"clickvibe-intake\"")
	if idx < 0 {
		t.Fatalf("model_provider missing:\n%s", cfg)
	}
	if firstTable := strings.Index(cfg, "\n["); firstTable <= idx {
		t.Fatalf("model_provider must precede all table declarations:\n%s", cfg)
	}
	for _, want := range []string{
		"[model_providers.clickvibe-intake]",
		`base_url = "http://127.0.0.1:9/v1"`,
		`env_key = "CLICKVIBE_INTAKE_PROVIDER_KEY"`,
		`wire_api = "responses"`,
		`approval_policy = "never"`,
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config missing %s:\n%s", want, cfg)
		}
	}
}

func TestCodexConnectionCredentialResolution(t *testing.T) {
	opts := PiOptions{
		Model:        "m",
		WorkCacheDir: t.TempDir(),
		Env:          map[string]string{"MY_KEY": "k1", "OPENAI_API_KEY": "ambient"},
		Connection:   &ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "MY_KEY"},
	}
	a := NewCodexAgent(opts, "")
	key, err := a.resolveConnection()
	if err != nil || key != "k1" {
		t.Fatalf("resolution failed: %q %v", key, err)
	}
	// Missing connection key fails even with the native ambient key present.
	opts.Connection = &ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "MISSING_KEY"}
	a = NewCodexAgent(opts, "")
	if _, err := a.resolveConnection(); err == nil {
		t.Fatalf("missing connection key must not resolve")
	}
	// Codex rejects incompatible protocols.
	opts.Connection = &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://x", CredentialEnv: "MY_KEY"}
	a = NewCodexAgent(opts, "")
	if _, err := a.resolveConnection(); err == nil || !strings.Contains(err.Error(), "unsupported protocol") {
		t.Fatalf("expected protocol rejection, got %v", err)
	}
}

func TestCredentialEnvForbidden(t *testing.T) {
	for _, name := range []string{
		"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN",
		"gh_token", "github_Token", "ClickVIBE_INTAKE_PROVIDER_KEY", "clickvibe_foo",
	} {
		if !credentialEnvForbidden(name) {
			t.Fatalf("%s must be forbidden", name)
		}
	}
	for _, name := range []string{"MY_KEY", "ANTHROPIC_API_KEY", "OPENAI_API_KEY"} {
		if credentialEnvForbidden(name) {
			t.Fatalf("%s must be allowed", name)
		}
	}
}

func TestExplicitConnectionGuardRejections(t *testing.T) {
	base := PiOptions{WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second, Env: map[string]string{"MY_KEY": "k"}}
	cases := []struct {
		name string
		conn ModelConnection
	}{
		{"legacy pi alias", ModelConnection{Protocol: "responses", BaseURL: "http://x", CredentialEnv: "MY_KEY"}},
		{"google alias", ModelConnection{Protocol: "google-generative-ai", BaseURL: "http://x", CredentialEnv: "MY_KEY"}},
		{"blank base url", ModelConnection{Protocol: "openai-responses", CredentialEnv: "MY_KEY"}},
		{"blank model", ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "MY_KEY"}},
		{"default model", ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "MY_KEY"}},
		{"github credential", ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "GITHUB_TOKEN"}},
		{"daemon credential", ModelConnection{Protocol: "openai-responses", BaseURL: "http://x", CredentialEnv: "CLICKVIBE_FOO"}},
	}
	for _, tc := range cases {
		t.Run("pi "+tc.name, func(t *testing.T) {
			opts := base
			conn := tc.conn
			if tc.name == "default model" {
				opts.Model = "default"
			}
			opts.Connection = &conn
			p := NewPiAgent(opts)
			if _, _, err := p.resolveConnection(); err == nil {
				t.Fatalf("expected rejection")
			}
		})
		t.Run("codex "+tc.name, func(t *testing.T) {
			opts := base
			conn := tc.conn
			if tc.name == "default model" {
				opts.Model = "default"
			}
			// Codex only accepts openai-responses; the protocol cases must
			// reject, so run those with the canonical protocol instead to
			// verify the other guards in isolation.
			if tc.name == "legacy pi alias" || tc.name == "google alias" {
				return
			}
			if conn.Protocol != "openai-responses" && tc.name != "blank base url" {
				conn.Protocol = "openai-responses"
			}
			opts.Connection = &conn
			a := NewCodexAgent(opts, "")
			if _, err := a.resolveConnection(); err == nil {
				t.Fatalf("expected rejection")
			}
		})
		t.Run("claude "+tc.name, func(t *testing.T) {
			opts := base
			conn := tc.conn
			if tc.name == "default model" {
				opts.Model = "default"
			}
			opts.Connection = &conn
			a := NewClaudeAgent(opts, "", base.Env)
			if _, _, _, ok := a.resolveCredentials(); ok {
				t.Fatalf("expected rejection")
			}
		})
	}
	// Claude accepts exactly anthropic-messages for explicit connections.
	opts := base
	opts.Model = "claude-fake"
	opts.Connection = &ModelConnection{Protocol: "anthropic-messages", BaseURL: "http://x", CredentialEnv: "MY_KEY"}
	if _, _, _, ok := (NewClaudeAgent(opts, "", base.Env)).resolveCredentials(); !ok {
		t.Fatalf("anthropic-messages must resolve for claude")
	}
}

func TestPiObservationDecoding(t *testing.T) {
	script := `#!/bin/sh
cat > /dev/null
echo '{"type":"agent_start"}'
echo '{"type":"message_end","message":{"role":"assistant","model":"glm-fake","stopReason":"toolUse","usage":{"input":10,"output":5},"content":[{"type":"text","text":"scanning"}]}}'
echo '{"type":"message_end","message":{"role":"assistant","model":"glm-fake","stopReason":"endTurn","usage":{"input":3,"output":2},"content":[{"type":"text","text":"{\"intent\":\"unclear\",\"reply\":\"r\"}"}]}}'
`
	// No agent_end: the observation must be emitted once at end of stream.
	dir := t.TempDir()
	bin := filepath.Join(dir, "pi")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{Model: "config/model", WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second})
	p.bin = bin
	var obs []Observation
	out, err := p.runPi(context.Background(), t.TempDir(), piDedupeArgs(p.model), "hi", nil, nil, nil, observeWithStage(func(o Observation) { obs = append(obs, o) }, "dedupe"))
	if err != nil {
		t.Fatalf("runPi: %v", err)
	}
	if len(obs) != 1 {
		t.Fatalf("expected one terminal observation, got %+v", obs)
	}
	o := obs[0]
	if o.Stage != "dedupe" || o.Model != "glm-fake" {
		t.Fatalf("bad observation: %+v", o)
	}
	if o.TokensIn == nil || *o.TokensIn != 13 || o.TokensOut == nil || *o.TokensOut != 7 {
		t.Fatalf("usage not summed across assistant turns: %+v", o)
	}
	if !strings.Contains(string(out), `"reply":"r"`) {
		t.Fatalf("final assistant text lost: %s", out)
	}

	// Partial usage: only an output count is reported, so the input
	// pointer must stay nil while the output pointer takes effect.
	script2 := `#!/bin/sh
cat > /dev/null
echo '{"type":"message_end","message":{"role":"assistant","model":"glm-fake","stopReason":"endTurn","usage":{"output":4},"content":[{"type":"text","text":"{\"intent\":\"unclear\",\"reply\":\"r\"}"}]}}'
`
	bin2 := filepath.Join(dir, "pi-partial")
	if err := os.WriteFile(bin2, []byte(script2), 0o700); err != nil {
		t.Fatal(err)
	}
	p3 := NewPiAgent(PiOptions{Model: "config/model", WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second})
	p3.bin = bin2
	var obs2 []Observation
	if _, err := p3.runPi(context.Background(), t.TempDir(), piDedupeArgs(p3.model), "hi", nil, nil, nil, observeWithStage(func(o Observation) { obs2 = append(obs2, o) }, "dedupe")); err != nil {
		t.Fatalf("runPi partial: %v", err)
	}
	if len(obs2) != 1 || obs2[0].TokensIn != nil || obs2[0].TokensOut == nil || *obs2[0].TokensOut != 4 {
		t.Fatalf("partial usage not tracked independently: %+v", obs2)
	}

	// No callbacks: plain print mode, no observation, output preserved.
	p2 := NewPiAgent(PiOptions{Model: "m", WorkCacheDir: t.TempDir(), Timeout: 5 * time.Second})
	p2.bin = writePiFake(t)
	plain, err := p2.runPi(context.Background(), t.TempDir(), piDedupeArgs("m"), "hi", nil, nil, nil, nil)
	if err != nil || !strings.Contains(string(plain), "arg:--model") || strings.Contains(string(plain), "PI_CODING_AGENT_DIR") {
		t.Fatalf("plain mode changed: %v %s", err, plain)
	}
}
