package intake

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---------- flags parity: front desk shares the tool-free intake path ----------

func TestFrontDeskArgsShareIntakeDedupeFlags(t *testing.T) {
	args := piFrontDeskArgs("m")
	if !slices.Equal(args, piDedupeArgs("m")) {
		t.Fatalf("front desk args must equal the tool-free dedupe args, got %v", args)
	}
	for _, banned := range []string{"--extension", "--mode", "--tools"} {
		if slices.Contains(args, banned) {
			t.Fatalf("front desk args must not contain %s: %v", banned, args)
		}
	}
	for _, want := range []string{"--no-session", "--no-extensions", "--no-mcp", "--no-skills", "--no-context-files", "--print"} {
		if !slices.Contains(args, want) {
			t.Fatalf("front desk args missing %s: %v", want, args)
		}
	}
	if got := args[slices.Index(args, "--exclude-tools")+1]; got != "*" {
		t.Fatalf("all tools must be excluded, got %q", got)
	}
}

// ---------- clamp ----------

func TestClampFrontDeskTimeout(t *testing.T) {
	if got := clampFrontDeskTimeout(0); got != FrontDeskTimeout {
		t.Fatalf("zero timeout must default to the bound, got %v", got)
	}
	if got := clampFrontDeskTimeout(-time.Second); got != FrontDeskTimeout {
		t.Fatalf("negative timeout must default to the bound, got %v", got)
	}
	if got := clampFrontDeskTimeout(99 * time.Hour); got != FrontDeskTimeout {
		t.Fatalf("oversized timeout must clamp to the bound, got %v", got)
	}
	if got := clampFrontDeskTimeout(1500 * time.Millisecond); got != 1500*time.Millisecond {
		t.Fatalf("mid-range timeout must be kept, got %v", got)
	}
}

// ---------- argv / env / stdin / workdir via fake pi ----------

func TestRunFrontDeskArgvEnvStdinAndEmptyScope(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.bin")
	envFile := filepath.Join(dir, "env.txt")
	stdinFile := filepath.Join(dir, "stdin.bin")
	cwdFile := filepath.Join(dir, "cwd.txt")
	lsFile := filepath.Join(dir, "ls.txt")
	outFile := filepath.Join(dir, "stdout.bin")
	if err := os.WriteFile(outFile, []byte(`{"intent":"chat","reply":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
{ for a in "$@"; do printf '%%s\0' "$a"; done; } > %q
env > %q
pwd -P > %q
ls -A > %q
cat > %q
cat %q
`, argsFile, envFile, cwdFile, lsFile, stdinFile, outFile)
	bin := filepath.Join(dir, "fakepi")
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	p := NewPiAgent(PiOptions{PassEnv: append([]string(nil), FrontDeskPassEnv...)})
	p.bin = bin
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	t.Setenv("FEISHU_APP_SECRET", "feishu-must-not-leak")
	t.Setenv("GH_TOKEN", "ghp_must_not_leak")

	prompt := "classify this"
	out, err := p.RunFrontDesk(context.Background(), prompt, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"intent":"chat","reply":"ok"}` {
		t.Fatalf("unexpected output %q", out)
	}

	argv := readArgv(t, argsFile)
	// runPi appends the closing "--" that separates options from (here,
	// empty) @file inputs — the same CLI contract as every intake path.
	if !slices.Equal(argv[:len(argv)-1], piFrontDeskArgs(p.model)) || argv[len(argv)-1] != "--" {
		t.Fatalf("argv = %v, want %v + [--]", argv, piFrontDeskArgs(p.model))
	}
	env := string(mustRead(t, envFile))
	if !strings.Contains(env, "ZAI_API_KEY=sk-frontdesk-secret") {
		t.Fatal("intake credential allowlist must be forwarded")
	}
	if strings.Contains(env, "FEISHU_APP_SECRET") || strings.Contains(env, "ghp_must_not_leak") {
		t.Fatal("non-allowlisted environment leaked into the front-desk Pi process")
	}
	if got := string(mustRead(t, stdinFile)); got != prompt {
		t.Fatalf("prompt must arrive via stdin, got %q", got)
	}
	// The workdir must be an empty scope, not the repo cache: recorded by
	// the fake pi itself since RunFrontDesk cleans the temp scope up.
	cwd := strings.TrimSpace(string(mustRead(t, cwdFile)))
	if cwd == dir || strings.Contains(cwd, "intake-repos") {
		t.Fatalf("front desk must run in an isolated empty scope, got %q", cwd)
	}
	if entries := strings.TrimSpace(string(mustRead(t, lsFile))); entries != "" {
		t.Fatalf("front desk scope must be empty, got %q", entries)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// ---------- strict wall-clock bound ----------

func TestRunFrontDeskTimeoutReported(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 2; echo '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	start := time.Now()
	_, err := p.RunFrontDesk(context.Background(), "p", 200*time.Millisecond)
	if err == nil {
		t.Fatal("timeout expected")
	}
	if !strings.HasPrefix(err.Error(), "pi: timeout after ") {
		t.Fatalf("effective timeout must be reported, got %v", err)
	}
	if d, perr := time.ParseDuration(strings.TrimPrefix(err.Error(), "pi: timeout after ")); perr != nil || d > 200*time.Millisecond || d < 100*time.Millisecond {
		t.Fatalf("reported bound must match the strict wall-clock clamp, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("strict wall-clock bound violated: %v", elapsed)
	}
}

func TestRunFrontDeskHonorsParentContextCancel(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nsleep 5; echo '{}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.RunFrontDesk(ctx, "p", FrontDeskTimeout)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancellation must be preserved for matching, got %v", err)
	}
}

// ---------- failure diagnostics: redacted bounded stderr reason ----------

func TestRunFrontDeskFailurePreservesRedactedStderrReason(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	// The provider echoes the forwarded credential and an actionable fix
	// hint on stderr, then exits non-zero.
	script := "#!/bin/sh\necho 'model request failed: invalid api key \"sk-frontdesk-secret\"; auth dir /home/me/.pi intact; set ZAI_API_KEY correctly' >&2\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{PassEnv: append([]string(nil), FrontDeskPassEnv...)})
	p.bin = bin
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	t.Setenv("PI_CODING_AGENT_DIR", "/home/me/.pi")

	_, err := p.RunFrontDesk(context.Background(), "p", time.Second)
	if err == nil {
		t.Fatal("failure expected")
	}
	if strings.ContainsAny(err.Error(), "\n\r") {
		t.Fatalf("failure reason must stay single-line: %v", err)
	}
	if strings.Contains(err.Error(), "sk-frontdesk-secret") {
		t.Fatalf("forwarded provider credential value must be redacted from the reason: %v", err)
	}
	if !strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("actionable stderr message must be preserved: %v", err)
	}
	if !strings.Contains(err.Error(), "auth dir /home/me/.pi intact") {
		t.Fatalf("non-credential forwarded env value must be kept verbatim: %v", err)
	}
	if strings.HasSuffix(err.Error(), "(exit 1)") {
		t.Fatalf("a bare status must never be the whole reason when stderr is available: %v", err)
	}

	// The opt-in is front-desk only: the intake/dedupe runPi path keeps its
	// bounded generic reason and never surfaces stderr content.
	_, err = p.runPi(context.Background(), t.TempDir(), piDedupeArgs(p.model), "p", nil, nil, nil)
	if err == nil {
		t.Fatal("failure expected")
	}
	if !strings.HasSuffix(err.Error(), "(exit 1)") || strings.Contains(err.Error(), "invalid api key") {
		t.Fatalf("intake/dedupe must keep the generic stderr-free reason, got %v", err)
	}
}

func TestRunFrontDeskMidRunCancelStillMatchableDespiteStderr(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	script := "#!/bin/sh\nsleep 5\necho 'boom invalid api key sk-frontdesk-secret' >sleep 5\necho 'boom invalid api key sk-frontdesk-secret'\nexit 12\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{PassEnv: append([]string(nil), FrontDeskPassEnv...)})
	p.bin = bin
	t.Setenv("ZAI_API_KEY", "sk-frontdesk-secret")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(150 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := p.RunFrontDesk(ctx, "p", FrontDeskTimeout)
	cancel()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("mid-run cancellation must stay matchable via errors.Is, got %v", err)
	}
	if strings.Contains(err.Error(), "sk-frontdesk-secret") {
		t.Fatalf("cancellation path must not leak stderr content, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("cancellation must take effect promptly, took %v", elapsed)
	}
}

// ---------- bounded output and lingering I/O ----------

func TestRunFrontDeskBoundedOutput(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	script := "#!/bin/sh\nhead -c 300000 /dev/zero | tr '\\0' 'a'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	_, err := p.RunFrontDesk(context.Background(), "p", time.Second)
	if err == nil || !strings.Contains(err.Error(), "output exceeded bound") {
		t.Fatalf("oversized output must be rejected, got %v", err)
	}
}

func TestRunFrontDeskReactsDespiteLingeringChildIO(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fakepi")
	// The child prints the answer, then leaves a background grandchild
	// holding the inherited stdout pipe open for 30s. WaitDelay must force
	// the pipe closed ~1s after the child exits instead of blocking on it.
	script := "#!/bin/sh\nprintf '{\"intent\":\"chat\",\"reply\":\"ok\"}'\n(sleep 30; echo late) &\nexit 0\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	p := NewPiAgent(PiOptions{})
	p.bin = bin
	start := time.Now()
	out, err := p.RunFrontDesk(context.Background(), "p", FrontDeskTimeout)
	if err != nil {
		t.Fatalf("lingering grandchild I/O must not fail the run: %v", err)
	}
	if !strings.Contains(string(out), `"intent":"chat"`) {
		t.Fatalf("answer lost: %q", out)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("WaitDelay must bound lingering I/O, took %v", elapsed)
	}
}

// ---------- exported reuse helpers ----------

func TestParseBoundedJSONExport(t *testing.T) {
	var v struct {
		Intent string `json:"intent"`
	}
	if err := ParseBoundedJSON([]byte("```json\n{\"intent\":\"chat\"}\n```"), &v); err != nil || v.Intent != "chat" {
		t.Fatalf("exported parser failed: %v %+v", err, v)
	}
	if err := ParseBoundedJSON([]byte(`{"intent":"chat"} trailing`), &v); err == nil {
		t.Fatal("trailing data must still be rejected")
	}
}

func TestSanitizeDiagnosticExport(t *testing.T) {
	t.Setenv("GH_TOKEN", "ghp_live_secret_value")
	got := SanitizeDiagnostic("boom https://ex.com/a?token=1 ghp_live_secret_value\nsecond line\r")
	if strings.ContainsAny(got, "\n\r") {
		t.Fatalf("diagnostic must be single-line: %q", got)
	}
	if strings.Contains(got, "ghp_live_secret_value") || strings.Contains(got, "https://ex.com") {
		t.Fatalf("diagnostic must be redacted: %q", got)
	}
	if !strings.Contains(got, "boom") {
		t.Fatalf("informative text must be preserved: %q", got)
	}
}

func TestSanitizeSecretsPreservesFormatting(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "github_live_token_value_x")
	in := "line1 /a/b.md\nline2 github_live_token_value_x bearer abc.def.ghi"
	got := SanitizeSecrets(in)
	if strings.Contains(got, "github_live_token_value_x") || strings.Contains(got, "bearer abc") {
		t.Fatalf("secrets must be redacted: %q", got)
	}
	if strings.Count(got, "\n") != strings.Count(in, "\n") {
		t.Fatalf("line structure must be preserved: %q", got)
	}
	if !strings.Contains(got, "line1 /a/b.md") {
		t.Fatalf("informative text must be preserved: %q", got)
	}
}
