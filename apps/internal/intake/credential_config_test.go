package intake

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fixtureCLIState writes a controlled CLI state source directory and points
// its env override at it, exactly the source the Intake launches install.
func fixtureCLIState(t *testing.T, cli string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	envKey := ""
	switch cli {
	case intakeNativePi:
		envKey = "PI_CODING_AGENT_DIR"
	case intakeNativeCodex:
		envKey = "CODEX_HOME"
	case intakeNativeClaude:
		envKey = "CLAUDE_CONFIG_DIR"
	}
	t.Setenv(envKey, dir)
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseIntakeSelector(t *testing.T) {
	cases := []struct {
		name     string
		argv     []string
		wantSel  intakeSelector
	}{
		{"pi split flags", []string{"pi", "-m", "prov/model", "--provider", "prov"}, intakeSelector{model: "prov/model", provider: "prov"}},
		{"pi equals forms", []string{"pi", "--model=prov/model", "--provider=prov"}, intakeSelector{model: "prov/model", provider: "prov"}},
		{"pi flag before separator only", []string{"pi", "--provider", "prov", "--", "-m", "not-a-flag"}, intakeSelector{provider: "prov"}},
		{"pi no selector", []string{"pi"}, intakeSelector{}},
		{"codex after exec", []string{"codex", "exec", "--model", "gpt-5", "--sandbox", "read-only"}, intakeSelector{model: "gpt-5"}},
		{"codex equals", []string{"codex", "exec", "--model=gpt-5"}, intakeSelector{model: "gpt-5"}},
		{"claude split", []string{"claude", "-m", "opus", "--dangerously-skip-permissions"}, intakeSelector{model: "opus"}},
		{"dangling flag consumes nothing", []string{"pi", "-m"}, intakeSelector{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := nativeCLIFor(tc.argv)
			sel := parseIntakeSelector(cli, tc.argv)
			if sel != tc.wantSel {
				t.Fatalf("selector = %+v, want %+v", sel, tc.wantSel)
			}
		})
	}
}

func TestRecognizePiCredentialCustomEndpoint(t *testing.T) {
	const key = "sk-fixture-pi-custom"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1", "apiKey": ""}}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey {
		t.Fatalf("state=%q subject=%q", ev.State, ev.Subject)
	}
	if ev.Service.Kind != protocol.ServiceCustom {
		t.Fatalf("service kind = %q, want custom endpoint evidence", ev.Service.Kind)
	}
	if ev.Provider != "prov" || ev.Model != "prov/glm" || ev.CLI != "pi" {
		t.Fatalf("facts = %+v", ev)
	}
	// The endpoint evidence never serializes; the material stays local.
	if ev.Service.BaseURL != "https://api.example.com/v1" || ev.material != key {
		t.Fatalf("derivation inputs wrong")
	}
	id, err := protocol.DeriveCredentialID([]byte(strings.Repeat("k", 32)), ev.Service, ev.Subject, ev.material)
	if err != nil || !strings.HasPrefix(id, protocol.CredentialIDPrefix+"-") {
		t.Fatalf("derive: id=%q err=%v", id, err)
	}
	// The same endpoint under a different alias is the same service.
	ev2 := recognizeIntakeCredential([]string{"pi", "--provider", "backup", "-m", "prov/glm"})
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"backup": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"backup": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	ev2 = recognizeIntakeCredential([]string{"pi", "--provider", "backup", "-m", "prov/glm"})
	id2, err := protocol.DeriveCredentialID([]byte(strings.Repeat("k", 32)), ev2.Service, ev2.Subject, ev2.material)
	if err != nil || id2 != id {
		t.Fatalf("same endpoint under alias must stay linked: %q vs %q (err=%v)", id2, id, err)
	}
}

func TestRecognizePiCredentialBuiltinName(t *testing.T) {
	const key = "sk-fixture-pi-builtin"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn"})
	if ev.State != protocol.CredentialStateIdentified || ev.Service.Kind != protocol.ServiceBuiltin || ev.Service.Name != "zai-coding-cn" {
		t.Fatalf("state=%q service=%+v", ev.State, ev.Service)
	}
	// Rotation changes the ID.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"zai-coding-cn": {"type": "api", "api_key": "sk-rotated"}}`,
	})
	ev2 := recognizeIntakeCredential([]string{"pi", "--provider", "zai-coding-cn"})
	k := []byte(strings.Repeat("k", 32))
	id1, _ := protocol.DeriveCredentialID(k, ev.Service, ev.Subject, ev.material)
	id2, _ := protocol.DeriveCredentialID(k, ev2.Service, ev2.Subject, ev2.material)
	if id1 == id2 {
		t.Fatal("rotated key must derive a different ID")
	}
	// Different names without endpoint evidence stay distinct.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"backup": {"type": "api", "api_key": "` + key + `"}}`,
	})
	ev3 := recognizeIntakeCredential([]string{"pi", "--provider", "backup"})
	id3, _ := protocol.DeriveCredentialID(k, ev3.Service, ev3.Subject, ev3.material)
	if id3 == id1 {
		t.Fatal("different provider names without endpoint evidence must stay distinct")
	}
}

func TestRecognizePiCredentialSettingsDefaults(t *testing.T) {
	const key = "sk-fixture-pi-default"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"settings.json": `{"defaultProvider": "prov", "defaultModel": "prov/glm"}`,
		"auth.json":     `{"prov": {"type": "api", "key": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateIdentified || ev.Provider != "prov" || ev.Model != "prov/glm" {
		t.Fatalf("state=%q facts=%+v", ev.State, ev)
	}
}

func TestRecognizePiCredentialUnconfigured(t *testing.T) {
	fixtureCLIState(t, intakeNativePi, nil)
	ev := recognizeIntakeCredential([]string{"pi"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
	// A selected provider with no credential entry anywhere is also
	// provably unconfigured.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com"}}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q, want unconfigured", ev.State)
	}
}

func TestRecognizePiCredentialFailures(t *testing.T) {
	// Corrupt auth.json: recognition ran but could not conclude.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{not json`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// OAuth entry: tokens are never account evidence; the shape is
	// unrecognized and nothing is invented.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "oauth", "access": "tok", "refresh": "tok2"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("no subject may be guessed from tokens")
	}
	// A provider label outside the wire shape keeps the rest unknown and
	// never transforms the label.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"ZAI": {"type": "api", "key": "sk-x"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "ZAI"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.Provider != "" {
		t.Fatalf("state=%q reason=%q provider=%q", ev.State, ev.Reason, ev.Provider)
	}
}

func TestRecognizePiCredentialTemplates(t *testing.T) {
	// A "$VAR" template resolves from the local environment, exactly what
	// the actual launch resolves.
	t.Setenv("CV_FIXTURE_PI_KEY", "sk-from-env")
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "$CV_FIXTURE_PI_KEY"}}`,
	})
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-from-env" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// The "${VAR}" form too.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "${CV_FIXTURE_PI_KEY}"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateIdentified || ev.material != "sk-from-env" {
		t.Fatalf("state=%q material=%q", ev.State, ev.material)
	}
	// An unset template variable cannot be identified without inventing
	// material: unknown/unrecognized.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "$CV_FIXTURE_MISSING_KEY"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	// The "!command" form is never executed: fixed unknown reason, nothing
	// launched, no subject guessed.
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json": `{"prov": {"type": "api", "key": "!command secret-tool lookup"}}`,
	})
	ev = recognizeIntakeCredential([]string{"pi", "--provider", "prov"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonUnrecognized || ev.material != "" {
		t.Fatalf("state=%q reason=%q material=%q", ev.State, ev.Reason, ev.material)
	}
}

func TestRecognizeCodexCredential(t *testing.T) {
	const key = "sk-fixture-codex"
	fixtureCLIState(t, intakeNativeCodex, map[string]string{
		"auth.json": `{"OPENAI_API_KEY": "` + key + `"}`,
	})
	ev := recognizeIntakeCredential([]string{"codex", "exec", "-m", "gpt-5"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "openai"}) || ev.Model != "gpt-5" {
		t.Fatalf("ev=%+v", ev)
	}
	// OAuth with a stable documented account identifier.
	fixtureCLIState(t, intakeNativeCodex, map[string]string{
		"auth.json": `{"tokens": {"access_token": "tok", "refresh_token": "tok2", "account_id": "acct_1"}}`,
	})
	ev = recognizeIntakeCredential([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectOAuthAccount || ev.material != "acct_1" {
		t.Fatalf("ev=%+v", ev)
	}
	// Missing auth.json is provably unconfigured.
	fixtureCLIState(t, intakeNativeCodex, nil)
	ev = recognizeIntakeCredential([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
	// Corrupt auth.json stays read-failed.
	fixtureCLIState(t, intakeNativeCodex, map[string]string{"auth.json": "{oops"})
	ev = recognizeIntakeCredential([]string{"codex", "exec"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonReadFailed {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
}

func TestRecognizeClaudeCredential(t *testing.T) {
	const key = "sk-fixture-claude"
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `"}}`,
	})
	ev := recognizeIntakeCredential([]string{"claude", "-m", "opus"})
	if ev.State != protocol.CredentialStateIdentified || ev.Subject != protocol.CredentialSubjectAPIKey ||
		ev.Service != (protocol.ServiceIdentity{Kind: protocol.ServiceBuiltin, Name: "anthropic"}) || ev.Model != "opus" {
		t.Fatalf("ev=%+v", ev)
	}
	// Endpoint evidence turns the service custom.
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		"settings.json": `{"env": {"ANTHROPIC_API_KEY": "` + key + `", "ANTHROPIC_BASE_URL": "https://relay.example.com"}}`,
	})
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.Service.Kind != protocol.ServiceCustom {
		t.Fatalf("service = %+v", ev.Service)
	}
	// OAuth login without a stable account identifier: known state, fixed
	// reason, nothing guessed from tokens.
	fixtureCLIState(t, intakeNativeClaude, map[string]string{
		".credentials.json": `{"claudeAiOauth": {"access_token": "tok", "refresh_token": "tok2"}}`,
	})
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnknown || ev.Reason != protocol.CredentialReasonNoAccountEvidence {
		t.Fatalf("state=%q reason=%q", ev.State, ev.Reason)
	}
	if ev.material != "" || ev.Subject != "" {
		t.Fatal("tokens must never become subject evidence")
	}
	// Nothing configured at all.
	fixtureCLIState(t, intakeNativeClaude, nil)
	ev = recognizeIntakeCredential([]string{"claude"})
	if ev.State != protocol.CredentialStateUnconfigured {
		t.Fatalf("state = %q", ev.State)
	}
}

// TestCredentialReportCarriesNoMaterial is the redaction proof: the whole
// marshaled report never contains the credential value, the endpoint
// evidence, the derived key or any configuration path.
func TestCredentialReportCarriesNoMaterial(t *testing.T) {
	const key = "sk-super-secret-material"
	fixtureCLIState(t, intakeNativePi, map[string]string{
		"auth.json":   `{"prov": {"type": "api", "key": "` + key + `"}}`,
		"models.json": `{"providers": {"prov": {"baseUrl": "https://api.example.com/v1"}}}`,
	})
	dir := t.TempDir()
	node := intakeInstanceID(dir)
	ev := recognizeIntakeCredential([]string{"pi", "--provider", "prov", "-m", "prov/glm"})
	usage := credentialUsageFor(ev, []byte(strings.Repeat("k", 32)))
	report := protocol.CredentialReport{Node: node, Usages: []protocol.CredentialUsage{usage}}
	if err := report.Validate(); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{key, "api.example.com", dir, strings.Repeat("k", 32), "sk-"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("report leaks %q: %s", forbidden, raw)
		}
	}
	if !strings.Contains(string(raw), `"state":"identified"`) {
		t.Fatalf("report lost the identification: %s", raw)
	}
}
