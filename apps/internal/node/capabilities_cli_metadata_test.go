package node

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// fakeCLI builds an executable shell script with the given body and
// returns its path. Used to observe the CLIs' own status queries end to
// end without any real CLI or model invocation.
func fakeCLI(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell-script fixtures are Unix-only")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "fakecli.sh")
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	return path
}

func TestProbeCLIMetadataRefusesUnknownCLI(t *testing.T) {
	auth, models := probeCLIModelMetadata(context.Background(), "other", "whatever")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("unknown cli auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("unknown cli models = %v", models)
	}
}

func TestProbeClaudeMetadataCredentialFileAndSettings(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	ctx := context.Background()

	// No evidence at all: configured stays unknown, never missing,
	// because on macOS an absent credential file proves nothing.
	auth, models := probeClaudeMetadata(ctx)
	if auth.State != p.AuthUnknown {
		t.Fatalf("empty dir auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("empty dir models = %v", models)
	}

	// Credential file presence (content is a credential and is never
	// read) concludes configured; the settings default model is local
	// evidence and is reported vetted.
	if err := os.WriteFile(filepath.Join(dir, ".credentials.json"), []byte(`{"sensitive":"value"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"model":"claude-sonnet-4-5"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, models = probeClaudeMetadata(ctx)
	if auth.State != p.AuthConfigured || auth.Reason != "" {
		t.Fatalf("with credentials auth = %+v", auth)
	}
	if len(models) != 1 || models[0] != "claude-sonnet-4-5" {
		t.Fatalf("models = %v", models)
	}

	// A malformed settings file degrades the model list, never leaks.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth, models = probeClaudeMetadata(ctx)
	if auth.State != p.AuthConfigured {
		t.Fatalf("malformed settings auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("malformed settings models = %v", models)
	}

	// A credential-shaped value in the model field is never reported.
	if err := os.WriteFile(filepath.Join(dir, "settings.json"),
		[]byte(`{"model":"sk-abcdefghijklmnopqrs0123456789ABCDEF"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, models = probeClaudeMetadata(ctx); len(models) != 0 {
		t.Fatalf("secret-shaped model leaked: %v", models)
	}
}

func TestProbeCodexMetadataConfigCacheAndLoginStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	ctx := context.Background()

	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("config.toml", "model = \"gpt-5.2-codex\"\n\n[profiles.fast]\nmodel = \"gpt-5-mini\"\n")
	write("models_cache.json", `{"models":[{"id":"gpt-5.2"},{"slug":"openai/gpt-5-mini"},"gpt-5.1"]}`)

	// A CLI that answers "logged in" concludes configured through the
	// existing judged status query.
	executable := fakeCLI(t, `if [ "$1" = login ] && [ "$2" = status ]; then echo "Logged in as foo@example.com" >&2; exit 0; fi; exit 9`)
	auth, models := probeCodexMetadata(ctx, executable)
	if auth.State != p.AuthConfigured {
		t.Fatalf("auth = %+v", auth)
	}
	want := map[string]bool{"gpt-5.2-codex": true, "gpt-5.2": true, "openai/gpt-5-mini": true, "gpt-5.1": true}
	if len(models) != len(want) {
		t.Fatalf("models = %v", models)
	}
	for _, m := range models {
		if !want[m] {
			t.Fatalf("unexpected model %q in %v", m, models)
		}
	}

	// A per-profile model under a section must not be picked up.
	if !strings.Contains(strings.Join(models, ","), "gpt-5.2-codex") {
		t.Fatalf("default model missing: %v", models)
	}

	// The CLI's explicit "not logged in" concludes missing.
	executable = fakeCLI(t, `echo "Not logged in" >&2; exit 1`)
	auth, _ = probeCodexMetadata(ctx, executable)
	if auth.State != p.AuthMissing {
		t.Fatalf("not-logged-in auth = %+v", auth)
	}

	// A CLI that will not start stays unknown with probe-failed.
	auth, _ = probeCodexMetadata(ctx, filepath.Join(dir, "does-not-exist"))
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("unlaunchable auth = %+v", auth)
	}

	// A malformed cache degrades to empty without leaking anything.
	write("models_cache.json", `{"models":[{"id":`)
	if _, models = probeCodexMetadata(ctx, fakeCLI(t, `echo "Logged in" >&2; exit 0`)); len(models) != 1 || models[0] != "gpt-5.2-codex" {
		t.Fatalf("malformed cache models = %v", models)
	}
}

func TestProbePiMetadataAuthCheckAndModels(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	ctx := context.Background()

	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("models.json", `{"providers":{"zai-coding-cn":{"apiKey":"real-secret-value","baseUrl":"https://api.example.com/v1","models":[{"id":"glm-5.3"}]},"anthropic":{"models":[{"id":"claude-sonnet-4-5"}]}}}`)
	write("settings.json", `{"defaultModel":"zai-coding-cn/glm-5.3"}`)

	// ready → configured; namespaced provider/id IDs are reported; the
	// apiKey and baseUrl values never appear in any output.
	executable := fakeCLI(t, `echo ready; exit 0`)
	auth, models := probePiMetadata(ctx, executable)
	if auth.State != p.AuthConfigured {
		t.Fatalf("ready auth = %+v", auth)
	}
	joined := strings.Join(models, ",")
	for _, want := range []string{"zai-coding-cn/glm-5.3", "anthropic/claude-sonnet-4-5"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("models %v missing %q", models, want)
		}
	}
	if strings.Contains(joined, "real-secret-value") || strings.Contains(joined, "api.example.com") {
		t.Fatalf("credential or URL leaked in models %v", models)
	}

	// not_ready → missing.
	executable = fakeCLI(t, `echo not_ready >&2; exit 1`)
	auth, _ = probePiMetadata(ctx, executable)
	if auth.State != p.AuthMissing {
		t.Fatalf("not_ready auth = %+v", auth)
	}
	// invalid credentials also conclude missing (needs re-auth).
	executable = fakeCLI(t, `echo invalid >&2; exit 2`)
	auth, _ = probePiMetadata(ctx, executable)
	if auth.State != p.AuthMissing {
		t.Fatalf("invalid auth = %+v", auth)
	}
	// Unrecognized output stays unknown/probe-failed, never guessed.
	executable = fakeCLI(t, `echo something else; exit 0`)
	auth, _ = probePiMetadata(ctx, executable)
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("unrecognized auth = %+v", auth)
	}

	// Timeout path: a hanging status query degrades to unknown within a
	// shrunk bound instead of stalling.
	previous := piAuthBound
	piAuthBound = 300 * time.Millisecond
	defer func() { piAuthBound = previous }()
	executable = fakeCLI(t, `sleep 5`)
	start := time.Now()
	auth, _ = probePiMetadata(ctx, executable)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("hanging query not bounded: %v", elapsed)
	}
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("timeout auth = %+v", auth)
	}

	// Malformed models.json degrades to the settings default only.
	write("models.json", `{"providers":`)
	if _, models = probePiMetadata(ctx, fakeCLI(t, `echo ready; exit 0`)); len(models) != 1 || models[0] != "zai-coding-cn/glm-5.3" {
		t.Fatalf("malformed models.json models = %v", models)
	}

	// Missing agent dir: auth unknown/probe-failed (query ran, but this
	// fixture's CLI answered unrecognizably with no dir content) and no
	// models. Files absent entirely stays empty.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	auth, models = probePiMetadata(ctx, fakeCLI(t, `echo ready; exit 0`))
	if auth.State != p.AuthConfigured {
		t.Fatalf("ready without dir auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("models without dir = %v", models)
	}
}

func TestProbeCLIMetadataBoundedByContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("PI_CODING_AGENT_DIR", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	// A context already past its deadline degrades everything to the
	// unknown/empty answers without reading or launching anything.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	auth, models := probeCLIModelMetadata(ctx, p.CLIToolPi, "/nonexistent/pi")
	if auth.State != p.AuthUnknown || auth.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("dead context auth = %+v", auth)
	}
	if len(models) != 0 {
		t.Fatalf("dead context models = %v", models)
	}
}

func TestLooksLikeSecretFilter(t *testing.T) {
	for _, keep := range []string{
		"glm-5.3-flash", "anthropic/claude-sonnet-4", "gpt-5.2-codex",
		"openai/gpt-5-mini-high", "claude-opus-4-6",
	} {
		if looksLikeSecret(keep) {
			t.Errorf("vetted model %q wrongly rejected", keep)
		}
	}
	for _, drop := range []string{
		"sk-proj-abcdefghijklmnop1234", "ghp_0123456789abcdefABCDEF",
		"0123456789abcdef0123456789abcdef",                 // 32 hex digits
		"YWJjZGVmZ2hpamtsbW5vcHFyc3R1dnd4eXowMTIzNDU2Nzg5", // long base64 run
	} {
		if !looksLikeSecret(drop) {
			t.Errorf("secret-shaped %q wrongly accepted", drop)
		}
	}
}
