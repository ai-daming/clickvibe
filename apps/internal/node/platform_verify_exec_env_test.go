package node

// Managed verification environment tests (#1015): the acceptance attempt
// runs on the shared procenv foundation — an allowlisted base environment,
// a controlled PATH with real executable lookup and a managed HOME/TMPDIR
// inside the attempt's own scratch root outside the checkout.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func TestVerifyAttemptEnvManagedAndScrubbed(t *testing.T) {
	t.Setenv("CV_SERVER_TOKEN", "leaky")
	t.Setenv("OPENAI_API_KEY", "leaky")
	t.Setenv("GIT_ASKPASS", "/tmp/askpass")
	t.Setenv("BASH_ENV", "/tmp/evil")
	t.Setenv("NODE_OPTIONS", "--require=/tmp/evil")
	t.Setenv("VERIFY_SAFE_BUILD_FLAG", "kept")
	t.Setenv("VERIFY_RELATIVE_TOOL_DIR", "relative-dir")
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	joined := strings.Join(env, "\n")

	// The managed home and temporary directory live in the attempt's own
	// scratch root, never in the personal home or the ambient TMPDIR.
	home := filepath.Join(scratch, "home")
	tmp := filepath.Join(scratch, "tmp")
	for _, want := range []string{
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TMPDIR=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
	} {
		if !strings.Contains(joined, want+"\n") && !strings.HasSuffix(joined, want) {
			t.Fatalf("environment missing managed entry %s: %v", want, env)
		}
	}
	if strings.Contains(joined, "HOME="+os.Getenv("HOME")+"\n") {
		t.Fatalf("the personal home leaked into the attempt environment")
	}

	// Credentials and shell/config injection vectors stay out; ordinary
	// build variables stay.
	for _, leak := range []string{"CV_SERVER_TOKEN", "OPENAI_API_KEY", "GIT_ASKPASS", "BASH_ENV", "NODE_OPTIONS"} {
		for _, kv := range env {
			if strings.HasPrefix(kv, leak+"=") {
				t.Fatalf("attempt environment leaked %s: %s", leak, kv)
			}
		}
	}
	// The base environment is a closed allowlist: an unlisted ordinary
	// build variable does not enter the attempt environment either.
	if strings.Contains(joined, "VERIFY_SAFE_BUILD_FLAG=kept") {
		t.Fatalf("an unlisted host variable entered the attempt environment")
	}

	// The controlled PATH keeps only absolute host directories: relative
	// entries and the working directory can never shadow system tools.
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") && strings.Contains(kv, "relative-dir") {
			t.Fatalf("controlled PATH carries the relative host entry: %s", kv)
		}
	}
	for _, dir := range toolPath {
		if !filepath.IsAbs(dir) {
			t.Fatalf("controlled PATH carries a non-absolute entry: %s (%v)", dir, toolPath)
		}
	}
	if strings.Contains(strings.Join(toolPath, string(os.PathListSeparator)), work) {
		t.Fatalf("controlled PATH admits the working directory: %v", toolPath)
	}
}

// TestFailedBeforeStartVerifyCommandBoundedRedacted proves the
// before-start failure record itself bounds, collapses and redacts its
// raw cause: the callers pass "phase: " + err.Error() untruncated, so the
// phase stays at the head, the trailing cause stays at the tail, and a
// credential-looking detail or 48-hex claim path never reaches the wire.
func TestFailedBeforeStartVerifyCommandBoundedRedacted(t *testing.T) {
	claim := "/tmp/x/" + strings.Repeat("a", 48) + "/sub"
	tail := strings.Repeat("err line ", 80) + " token=sk-secretvalue123 exit 1"
	res := failedBeforeStartVerifyCommand(p.PlatformVerifyCommand{Name: "c", Argv: []string{"t"}}, "tool lookup: "+claim+": "+tail)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("refused start: outcome %s, want failed", res.Outcome)
	}
	if !strings.Contains(res.Cause, "tool lookup") || !strings.Contains(res.Cause, "exit 1") {
		t.Fatalf("cause lost phase head or cause tail: %q", res.Cause)
	}
	if r := len([]rune(res.Cause)); r > 400 {
		t.Fatalf("cause is unbounded: %d runes", r)
	}
	if strings.Contains(res.Cause, "sk-secretvalue123") {
		t.Fatalf("cause leaks the credential: %q", res.Cause)
	}
	if !strings.Contains(res.Cause, "[redacted]") || strings.Contains(res.Cause, strings.Repeat("a", 48)) {
		t.Fatalf("cause did not redact the credential or claim path: %q", res.Cause)
	}
	if strings.ContainsAny(res.Cause, "\n\r\t") {
		t.Fatalf("cause is not single-line: %q", res.Cause)
	}
}

func TestVerifyCommandToolLookupRefusedBeforeStart(t *testing.T) {
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "absent-tool",
		Argv: []string{"definitely-not-a-verify-tool-1015", "-v"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("unresolvable tool: outcome %s, want failed: %+v", res.Outcome, res)
	}
	if !strings.Contains(res.Cause, "tool lookup") {
		t.Fatalf("refusal cause does not name the lookup: %q", res.Cause)
	}
}

func TestVerifyCommandRelativeToolRefusedBeforeStart(t *testing.T) {
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "relative-tool",
		Argv: []string{"./verifytool", "-v"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyFailed || !strings.Contains(res.Cause, "lookup") || !strings.Contains(res.Cause, "verifytool") {
		t.Fatalf("relative tool: %+v", res)
	}
}

// TestVerifyCommandRunsCheckoutRelativeTool proves an explicitly relative
// checkout-local tool (./gradlew-style argv the protocol accepts) actually
// runs from the candidate working directory under the real sandbox, while a
// bare name for the same checkout-local file is still refused — bare names
// search the controlled PATH only, never the working directory.
func TestVerifyCommandRunsCheckoutRelativeTool(t *testing.T) {
	requireRealVerifySandbox(t)
	work := realPath(t, t.TempDir())
	scratch, env, toolPath := verifyTestEnv(t, work)
	script := filepath.Join(work, "verifytool")
	marker := filepath.Join(work, "relative-ran.txt")
	writeExecutable(t, script, "#!/bin/sh\necho cwd=$PWD >> "+marker+"\n")

	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "checkout-relative-tool",
		Argv: []string{"./verifytool"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("checkout-relative tool: %+v", res)
	}
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("the checkout-local tool never ran: %v", err)
	}
	if got := strings.TrimSpace(string(b)); got != "cwd="+realPath(t, work) {
		t.Fatalf("tool ran in %q, want the candidate checkout %q", got, work)
	}

	// A bare name for the same checkout-local file must not be found
	// implicitly: only the controlled PATH is searched, and the checkout
	// working directory is deliberately kept out of it.
	bare := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "bare-checkout-local-name",
		Argv: []string{"verifytool"},
	}, nil, 30*time.Second)
	if bare.Outcome != p.PlatformVerifyFailed || !strings.Contains(bare.Cause, "lookup") || !strings.Contains(bare.Cause, "controlled PATH") {
		t.Fatalf("bare name found a checkout-local tool: %+v", bare)
	}
	if _, err := os.Stat(marker + ".bare"); err == nil {
		t.Fatalf("the bare name still executed the checkout-local tool")
	}
}

// TestVerifyCommandRelativeSubdirectoryTool proves a relative argv pointing
// into a checkout subdirectory resolves against the candidate checkout too.
func TestVerifyCommandRelativeSubdirectoryTool(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	if err := os.MkdirAll(filepath.Join(work, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeExecutable(t, filepath.Join(work, "scripts", "gen"), "#!/bin/sh\necho ok\n")
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "subdir-tool",
		Argv: []string{"scripts/gen"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("subdirectory-relative tool: %+v", res)
	}
}

func writeExecutable(t testing.TB, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// longTestWorkspace builds a candidate working directory whose absolute
// path alone exceeds one bounded diagnostic window, so a refusal cause that
// quotes the failing program path cannot keep both its phase and its
// trailing cause through naive tail truncation (#1016).
func longTestWorkspace(t testing.TB) string {
	t.Helper()
	work := t.TempDir()
	component := strings.Repeat("d", 200)
	for i := 0; i < 3; i++ {
		work = filepath.Join(work, component)
		if err := os.MkdirAll(work, 0o755); err != nil {
			t.Skipf("long-path workspace unavailable on this host: %v", err)
		}
	}
	return work
}

// TestVerifyCommandLongPathRefusalKeepsPhaseAndCause proves a missing
// checkout-relative tool under a very long workspace path is still refused
// before start with a diagnostic that keeps both the lookup phase and the
// trailing cause, and that after the tool appears the same entry through
// the same command really runs and recovers (#1016).
func TestVerifyCommandLongPathRefusalKeepsPhaseAndCause(t *testing.T) {
	work := realPath(t, longTestWorkspace(t))
	scratch, env, toolPath := verifyTestEnv(t, work)
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "long-path-relative-tool",
		Argv: []string{"./verifytool", "-v"},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyFailed {
		t.Fatalf("missing relative tool: outcome %s, want failed: %+v", res.Outcome, res)
	}
	if !strings.Contains(res.Cause, "tool lookup") || !strings.Contains(res.Cause, "verifytool") || !strings.Contains(res.Cause, "no such file or directory") {
		t.Fatalf("long-path refusal lost its phase or trailing cause: %q", res.Cause)
	}
	if r := len([]rune(res.Cause)); r > 400 {
		t.Fatalf("long-path refusal cause is unbounded: %d runes: %q", r, res.Cause)
	}
	if strings.ContainsAny(res.Cause, "\n\r\t") || strings.Contains(res.Cause, "  ") {
		t.Fatalf("long-path refusal cause is not a collapsed single line: %q", res.Cause)
	}
	if strings.Contains(res.Cause, work) {
		t.Fatalf("long-path refusal cause leaks the unbounded failing path: %q", res.Cause)
	}

	// Recovery: once the tool exists, the same entry through the same
	// command starts and runs it from the candidate working directory.
	requireRealVerifySandbox(t)
	marker := filepath.Join(work, "long-ran.txt")
	writeExecutable(t, filepath.Join(work, "verifytool"), "#!/bin/sh\necho cwd=$PWD >> "+marker+"\n")
	recovered := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "long-path-relative-tool",
		Argv: []string{"./verifytool"},
	}, nil, 30*time.Second)
	if recovered.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("recovery after the tool appeared: %+v", recovered)
	}
	wantCWD := realPath(t, work)
	if b, err := os.ReadFile(marker); err != nil || strings.TrimSpace(string(b)) != "cwd="+wantCWD {
		t.Fatalf("the recovered run never executed the tool: read %q, want cwd=%q (marker %s): %v", string(b), wantCWD, marker, err)
	}
}

// TestVerifyCommandUsesManagedScratch proves a real acceptance command sees
// the attempt's managed HOME and TMPDIR and writes only inside the scratch
// root granted to the sandbox — never the personal home, never the ambient
// TMPDIR.
func TestVerifyCommandUsesManagedScratch(t *testing.T) {
	requireRealVerifySandbox(t)
	work := t.TempDir()
	scratch, env, toolPath := verifyTestEnv(t, work)
	personal := t.TempDir()
	t.Setenv("HOME", personal) // the composition already ran; the child must not see this
	out := filepath.Join(work, "dirs.txt")
	res := runVerifyCommand(t.Context(), work, scratch, env, toolPath, p.PlatformVerifyCommand{
		Name: "dump-dirs",
		Argv: []string{"sh", "-c", "echo $HOME > " + out + " && touch $HOME/scratch-probe && echo ok >> " + out},
	}, nil, 30*time.Second)
	if res.Outcome != p.PlatformVerifyPassed {
		t.Fatalf("dump-dirs failed: %+v", res)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read dirs: %v", err)
	}
	if !strings.HasPrefix(string(b), scratch) || strings.Contains(string(b), personal) {
		t.Fatalf("child saw %q, want the attempt scratch home %q", strings.TrimSpace(string(b)), scratch)
	}
	if _, err := os.Stat(filepath.Join(scratch, "home", "scratch-probe")); err != nil {
		t.Fatalf("managed home write did not land in the scratch root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(personal, "scratch-probe")); !os.IsNotExist(err) {
		t.Fatalf("the personal home was written: %v", err)
	}
}
