package intake

// Managed model environment tests (#1015): one model call starts from the
// shared procenv foundation — an allowlisted base environment, a controlled
// PATH and a managed HOME/TMPDIR inside the call's own work directory — and
// the only identity material layered on afterwards is the selected CLI's
// private state directory. Configuration errors name their source.

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestModelEnvManagedAndScrubbed(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "leaky")
	t.Setenv("FEISHU_APP_SECRET", "leaky")
	t.Setenv("MY_API_KEY", "leaky")
	t.Setenv("BASH_ENV", "/tmp/evil")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/evil")
	t.Setenv("GIT_ASKPASS", "/tmp/askpass")
	t.Setenv("SAFE_VARIABLE", "kept")
	t.Setenv("HOME", "/users/personal")

	work := t.TempDir()
	env, err := modelEnv(work)
	if err != nil {
		t.Fatalf("modelEnv: %v", err)
	}
	joined := strings.Join(env, "\n")

	home := filepath.Join(work, "home")
	tmp := filepath.Join(work, "tmp")
	for _, want := range []string{
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local/state"),
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("model environment missing managed entry %s: %v", want, env)
		}
	}
	if strings.Contains(joined, "HOME=/users/personal") {
		t.Fatalf("the personal home reached the model environment")
	}
	for _, leak := range []string{"CV_SERVER_TOKEN", "FEISHU_APP_SECRET", "MY_API_KEY", "BASH_ENV", "NODE_OPTIONS", "GIT_ASKPASS"} {
		for _, kv := range env {
			if strings.HasPrefix(kv, leak+"=") {
				t.Fatalf("model environment leaked %s: %s", leak, kv)
			}
		}
	}
	// The base environment is a closed allowlist: an ordinary unlisted
	// host variable does not enter the managed environment either.
	if strings.Contains(joined, "SAFE_VARIABLE=kept") {
		t.Fatalf("an unlisted host variable entered the model environment")
	}
	for _, kv := range env {
		name, value, _ := strings.Cut(kv, "=")
		if name != "PATH" {
			continue
		}
		for _, dir := range filepath.SplitList(value) {
			if !filepath.IsAbs(dir) {
				t.Fatalf("controlled PATH carries a non-absolute entry: %s", dir)
			}
		}
	}
}

// TestModelEnvSelectedIdentityOnly: an unselected CLI's ambient state
// directory never enters the managed environment — the state override of
// the selected identity is layered on by the call path, everything else
// stays out.
func TestModelEnvSelectedIdentityOnly(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "/ambient/pi")
	t.Setenv("CODEX_HOME", "/ambient/codex")
	t.Setenv("CLAUDE_CONFIG_DIR", "/ambient/claude")

	env, err := modelEnv(t.TempDir())
	if err != nil {
		t.Fatalf("modelEnv: %v", err)
	}
	for _, key := range []string{"PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		for _, kv := range env {
			if strings.HasPrefix(kv, key+"=") {
				t.Fatalf("unselected identity state entered the environment: %s", kv)
			}
		}
	}
}

func TestModelEnvAmbientJVMOptionsNeverCarried(t *testing.T) {
	t.Setenv("JAVA_TOOL_OPTIONS", `-Duser.home="/host/jvm" -javaagent:/evil.jar`)
	t.Setenv("_JAVA_OPTIONS", `-Duser.home=/host/jvm-opts`)
	env, err := modelEnv(t.TempDir())
	if err != nil {
		t.Fatalf("modelEnv: %v", err)
	}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == "_JAVA_OPTIONS" {
			t.Fatalf("ambient _JAVA_OPTIONS entered the managed model environment")
		}
		if k == "JAVA_TOOL_OPTIONS" && (!strings.HasPrefix(v, `-Duser.home="`) || strings.Contains(v, "evil")) {
			t.Fatalf("JAVA_TOOL_OPTIONS is not the purely managed pin: %q", kv)
		}
	}
}

func TestModelConfigSourceErrorNamesItsSource(t *testing.T) {
	names, ok := privateCLIStateNamesFor(intakeNativeCodex)
	if !ok {
		t.Fatal("codex has no private state names")
	}
	t.Setenv("CODEX_HOME", "relative/path")
	_, err := privateCLISourceDir(intakeNativeCodex, names)
	if err == nil {
		t.Fatal("a relative CODEX_HOME was accepted")
	}
	if !strings.Contains(err.Error(), "CODEX_HOME") || !strings.Contains(err.Error(), intakeNativeCodex) {
		t.Fatalf("configuration error does not identify its source (CLI and entry): %v", err)
	}
}
