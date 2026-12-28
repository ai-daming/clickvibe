package intake

// Intake env-backed CLI logins (#1015): provisioning runs inside the real
// per-call entry (modelRunner.invoke), so the Pi auth.json is written from
// the provider the call's own argv names, never from dormant host keys, and
// the credential never appears in the call environment.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// piAuthFakeBody dumps the auth.json the private state actually carried at
// runtime and writes a real timestamp-prefixed session file.
const piAuthFakeBody = `cat "$PI_CODING_AGENT_DIR/auth.json" > "$PI_AUTH_DUMP" 2>/dev/null || : > "$PI_AUTH_DUMP"
sdir=""; sid=""; prev=""
for a in "$@"; do
  if [ "$prev" = "--session-dir" ]; then sdir="$a"; fi
  prev="$a"
done
[ -n "$sdir" ] || exit 33
mkdir -p "$sdir"
[ -n "$sid" ] || sid="isolated"
f="$sdir/2026-12-27T22-59-10-246Z_$sid.jsonl"
if [ ! -f "$f" ]; then printf '{"type":"session","id":"%s"}\n' "$sid" > "$f"; fi
cat >/dev/null
echo ok
`

// TestPIInvokeMapsNamedProviderEnvLogin: a Pi Intake call whose launch argv
// names a provider keeps working from the documented ANTHROPIC_API_KEY
// environment variable — the real invoke entry maps it into the private
// state auth.json, the launched process reads it from there, dormant host
// keys of other providers stay out, and the ephemeral state is removed
// after the call.
func TestPIInvokeMapsNamedProviderEnvLogin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted CLI fakes require a POSIX shell")
	}
	// Host Pi state without any file login: the env mapping is pending.
	t.Setenv("PI_CODING_AGENT_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "synthetic-intake-envlogin-1015")
	t.Setenv("OPENAI_API_KEY", "ambient-openai-dormant")
	script := writeFakeCLI(t, "pi", piAuthFakeBody)

	dump := filepath.Join(t.TempDir(), "auth-dump.json")
	t.Setenv("PI_AUTH_DUMP", dump)
	m := &modelRunner{argv: []string{script, "-p", "--provider", "anthropic", "--model", "anthropic/claude-sonnet-4"}, timeout: 10 * time.Second}
	if _, err := m.invoke(context.Background(), "work_intent", "fixture prompt", modeltools.Handler{}); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	data, err := os.ReadFile(dump)
	if err != nil {
		t.Fatalf("the launched process saw no auth.json: %v", err)
	}
	if !strings.Contains(string(data), "synthetic-intake-envlogin-1015") {
		t.Fatalf("provisioned auth.json: %q", data)
	}
	if strings.Contains(string(data), "ambient-openai-dormant") {
		t.Fatalf("a dormant host credential entered the Pi identity: %q", data)
	}

	// Without a named provider the same call maps nothing: the process saw
	// no auth.json at all, and nothing invented a credential source.
	dump2 := filepath.Join(t.TempDir(), "auth-dump-none.json")
	t.Setenv("PI_AUTH_DUMP", dump2)
	m2 := &modelRunner{argv: []string{script, "-p", "--model", "glm-test"}, timeout: 10 * time.Second}
	if _, err := m2.invoke(context.Background(), "work_intent", "fixture prompt", modeltools.Handler{}); err != nil {
		t.Fatalf("invoke without named provider: %v", err)
	}
	data2, err := os.ReadFile(dump2)
	if err != nil {
		t.Fatalf("auth dump: %v", err)
	}
	if strings.TrimSpace(string(data2)) != "" {
		t.Fatalf("auth.json written without a named provider: %q", data2)
	}
}
