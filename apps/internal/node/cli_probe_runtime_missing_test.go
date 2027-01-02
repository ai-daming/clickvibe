package node

// Issue #1132 tests: the runtime-missing classification of one completed
// sandboxed `--version` failure. Unit rules cover the exact env / shell
// wordings both platforms emit on exit status 127, and the conservative
// outcomes (unknown nonzero, other exit statuses, signal/exec errors,
// truncated captures, boundary-tool lines, path-shaped tokens). The probe
// cases run the real platform isolation (macOS sandbox-exec / Linux bwrap)
// through the same entry point the probe uses whenever the environment
// permits, and skip honestly when the isolation tool is absent.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func TestClassifyRuntimeMissingWording(t *testing.T) {
	exit127 := func() error {
		// A real exit-status-127 carrier: env failing to find the name.
		err := exec.Command("sh", "-c", "exit 127").Run()
		if err == nil {
			t.Fatal("fixture must fail")
		}
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 127 {
			t.Fatalf("fixture exit status = %v", err)
		}
		return err
	}
	cases := []struct {
		name, stdout, stderr string
		want                 string
	}{
		{"macOS BSD env wording", "", "env: node: No such file or directory\n", p.CLIReasonRuntimeMissing},
		{"GNU env bare wording", "", "env: python3: No such file or directory\n", p.CLIReasonRuntimeMissing},
		{"GNU env quoted wording", "", "env: 'node': No such file or directory\n", p.CLIReasonRuntimeMissing},
		// Linux bwrap with a `#!/usr/bin/env runtime` shebang: the kernel execs
		// the full interpreter path, and GNU env speaks through it (observed
		// exit 127 wording).
		{"Linux /usr/bin/env quoted wording", "", "/usr/bin/env: 'cvprobe-absent-runtime': No such file or directory\n", p.CLIReasonRuntimeMissing},
		{"Linux /usr/bin/env bare wording", "", "/usr/bin/env: node: No such file or directory\n", p.CLIReasonRuntimeMissing},
		{"env line on stdout", "env: node: No such file or directory\n", "", p.CLIReasonRuntimeMissing},
		{"bash wording", "", "bash: node: command not found\n", p.CLIReasonRuntimeMissing},
		{"sh wording", "", "sh: node: command not found\n", p.CLIReasonRuntimeMissing},
		{"dash wording", "", "sh: 1: node: not found\n", p.CLIReasonRuntimeMissing},
		{"surrounding noise tolerated", "some banner\n", "env: node: No such file or directory\ntrailing\n", p.CLIReasonRuntimeMissing},
		// Conservative: exit 127 alone proves nothing.
		{"exit 127 unknown text", "", "something went wrong\n", p.CLIReasonSandboxRefused},
		{"empty output", "", "", p.CLIReasonSandboxRefused},
		// The boundary tool speaking for itself is never a runtime lookup.
		{"bwrap diagnostic", "", "bwrap: Can't find source path /x: No such file or directory\n", p.CLIReasonSandboxRefused},
		{"sandbox-exec diagnostic", "", "sandbox-exec: execvp failed\n", p.CLIReasonSandboxRefused},
		// A boundary refusal anywhere in the capture wins over an
		// interpreter-missing line elsewhere: the boundary speaking for
		// itself is the conservative verdict.
		{"boundary refusal beats env line", "", "env: node: No such file or directory\nbwrap: Can't find source path /x: No such file or directory\n", p.CLIReasonSandboxRefused},
		{"boundary refusal beats shell line", "bwrap: execvp /x: No such file or directory\n", "sh: node: command not found\n", p.CLIReasonSandboxRefused},
		// Foreign tools reporting the name are not shell lookups, and a
		// sourceless or malformed line proves nothing.
		{"bwrap reporting the name", "", "bwrap: node: not found\n", p.CLIReasonSandboxRefused},
		{"sandbox-exec reporting the name", "", "sandbox-exec: node: command not found\n", p.CLIReasonSandboxRefused},
		{"sourceless shell wording", "", "node: command not found\n", p.CLIReasonSandboxRefused},
		{"env prefix with shell message", "", "env: node: command not found\n", p.CLIReasonSandboxRefused},
		{"env missing colon", "", "env: node No such file or directory\n", p.CLIReasonSandboxRefused},
		{"env missing quoted colon", "", "env: 'node' No such file or directory\n", p.CLIReasonSandboxRefused},
		// A path-shaped token is an exec-start diagnostic, not an env lookup.
		{"path-shaped token", "", "env: /opt/tools/node: No such file or directory\n", p.CLIReasonSandboxRefused},
		{"path-shaped shell token", "", "sh: /opt/tools/node: command not found\n", p.CLIReasonSandboxRefused},
		{"multi-word token", "", "env: no such runtime: No such file or directory\n", p.CLIReasonSandboxRefused},
		// An arbitrary path prefix is a foreign diagnostic, never the verified
		// env speaking: only the bare and the exact /usr/bin/env sources count.
		{"arbitrary path env prefix", "", "/opt/tools/bin/env: node: No such file or directory\n", p.CLIReasonSandboxRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySandboxLaunchFailure(tc.stdout, tc.stderr, false, false, exit127())
			if got != tc.want {
				t.Fatalf("classify = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClassifyConservativeOutcomes(t *testing.T) {
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	if exit3 == nil {
		t.Fatal("fixture must fail")
	}
	signalDeath := func() error {
		cmd := exec.Command("sh", "-c", "kill -TERM $$")
		return cmd.Run()
	}
	startErr := exec.Command(filepath.Join(t.TempDir(), "absent")).Run()
	cases := []struct {
		name           string
		stdout, stderr string
		outOv, errOv   bool
		err            error
		want           string
	}{
		{"matching wording but nonzero exit", "", "env: node: No such file or directory\n", false, false, exit3, p.CLIReasonSandboxRefused},
		{"signal death with wording", "", "env: node: No such file or directory\n", false, false, signalDeath(), p.CLIReasonSandboxRefused},
		{"exec-start failure", "", "", false, false, startErr, p.CLIReasonSandboxRefused},
		{"exec-start failure with wording", "", "env: node: No such file or directory\n", false, false, startErr, p.CLIReasonSandboxRefused},
		{"stdout truncated", "env: node: No such file or directory", "", true, false, mustExit127(t), p.CLIReasonSandboxRefused},
		{"stderr truncated", "", "env: node: No such file or directory", false, true, mustExit127(t), p.CLIReasonSandboxRefused},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifySandboxLaunchFailure(tc.stdout, tc.stderr, tc.outOv, tc.errOv, tc.err)
			if got != tc.want {
				t.Fatalf("classify = %q, want %q", got, tc.want)
			}
		})
	}
}

func mustExit127(t *testing.T) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit 127").Run()
	if err == nil {
		t.Fatal("fixture must fail")
	}
	return err
}

// The real entry point: a CLI whose shebang interpreter (`env` → runtime)
// is missing from the probe PATH fails the sandboxed `--version` with the
// platform's own exit-127 wording, and the probe must report the
// runtime-missing reason — not sandbox-refused — while the sandbox
// sub-observation stays available (the boundary did launch the CLI), with
// no version and no stderr text anywhere in the report.
func TestProbeCLIRuntimeMissing(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary; the runtime-missing path needs a working sandbox")
	}
	dir := isolateCLIFixtureEnv(t)
	// The shebang is the real mechanism: the kernel hands the launch to
	// `env`, which cannot find the runtime on the probe PATH.
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte("#!/usr/bin/env cvprobe-absent-runtime\nconsole.log('pi 1.2.3')\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	cfg := probeConfig(t, nil, nil)
	res := probeCLICapabilities(context.Background(), cfg)
	validateResult(t, res)
	var pi *p.CLIToolObservation
	for i := range res.tools {
		if res.tools[i].Name == p.CLIToolPi {
			pi = &res.tools[i]
		}
	}
	if pi == nil {
		t.Fatal("pi observation missing")
	}
	if pi.State != p.ObservationUnavailable || pi.Reason != p.CLIReasonRuntimeMissing {
		t.Fatalf("pi = %+v, want unavailable/runtime-missing", pi)
	}
	if pi.Sandbox == nil || pi.Sandbox.State != p.ObservationAvailable || pi.Sandbox.Reason != "" {
		t.Fatalf("pi sandbox = %+v, want available with no reason", pi.Sandbox)
	}
	if pi.Version != "" {
		t.Fatalf("a runtime-missing CLI must not report a version, got %q", pi.Version)
	}
}

// A truncated capture keeps the conservative verdict even when the visible
// text carries the interpreter-missing wording: a fixture that floods the
// stdout capture past its bound before the shebang env fails must not be
// reclassified as runtime-missing.
func TestProbeCLIRuntimeMissingTruncatedStaysConservative(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary")
	}
	dir := isolateCLIFixtureEnv(t)
	// A real truncated capture: the run floods stderr past its 1 KiB
	// capture bound, and the flood includes an interpreter-missing line —
	// partial evidence must never reclassify the failure.
	line := strings.Repeat("x", 80) + " env: node: No such file or directory"
	scriptFixture(t, filepath.Join(dir, "codex"), "i=0; while [ $i -lt 40 ]; do echo '"+line+"' >&2; i=$((i+1)); done\nexit 127\n")
	t.Setenv("PATH", dir)
	t.Setenv("CODEX_HOME", t.TempDir())
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	for _, o := range res.tools {
		if o.Name == p.CLIToolCodex {
			if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonSandboxRefused {
				t.Fatalf("codex = %+v, want the conservative sandbox-refused on a truncated capture", o)
			}
			if o.Version != "" {
				t.Fatalf("a failed CLI must not report a version, got %q", o.Version)
			}
		}
	}
}

// An unknown nonzero exit inside the working boundary keeps the
// sandbox-side verdict: the reason is a controlled enum, never a guess.
func TestProbeCLIRuntimeMissingUnknownExitConservative(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary")
	}
	dir := isolateCLIFixtureEnv(t)
	scriptFixture(t, filepath.Join(dir, "claude"), "echo inexplicable failure\nexit 42\n")
	t.Setenv("PATH", dir)
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	for _, o := range res.tools {
		if o.Name == p.CLIToolClaude {
			if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonSandboxRefused ||
				o.Sandbox == nil || o.Sandbox.Reason != p.CLIReasonSandboxRefused {
				t.Fatalf("claude = %+v, want unavailable/sandbox-refused on an unknown nonzero exit", o)
			}
		}
	}
}

// A missing ABSOLUTE shebang interpreter (`#!/nonexistent/abs-runtime`) is
// NOT provably distinct from a sandbox refusal on the real platforms: the
// kernel's execve of the script fails ENOENT before any interpreter runs,
// so the boundary tool execvp itself reports the failure (`bwrap: execvp
// <path>: No such file or directory`, exit != 127) and no
// interpreter-missing wording is ever produced. The probe must keep the
// conservative sandbox-refused verdict — including the sandbox
// sub-observation, which has no proof the boundary ever launched anything.
// Verified on a real Linux bwrap host (see the commit message evidence).
func TestProbeCLIAbsoluteShebangMissingStaysConservative(t *testing.T) {
	if err := team.SandboxToolUsable(); err != nil {
		t.Skip("platform isolation tool unavailable:", err)
	}
	if !sandboxBoundaryUsable() {
		t.Skip("this host denies applying the isolation boundary")
	}
	dir := isolateCLIFixtureEnv(t)
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte("#!/nonexistent/abs-runtime\nconsole.log('pi 1.2.3')\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	res := probeCLICapabilities(context.Background(), probeConfig(t, nil, nil))
	validateResult(t, res)
	for _, o := range res.tools {
		if o.Name == p.CLIToolPi {
			if o.State != p.ObservationUnavailable || o.Reason != p.CLIReasonSandboxRefused ||
				o.Sandbox == nil || o.Sandbox.State != p.ObservationUnavailable || o.Sandbox.Reason != p.CLIReasonSandboxRefused {
				t.Fatalf("pi = %+v, want unavailable/sandbox-refused with sandbox refused (absolute shebang missing is not provably distinct)", o)
			}
			if o.Version != "" {
				t.Fatalf("a failed CLI must not report a version, got %q", o.Version)
			}
		}
	}
}

// The runtime-missing CLI observation survives the whole wire contract:
// the transport's proven-support snapshot validates unchanged, and the
// degraded snapshot turns only the reason into sandbox-refused while the
// sandbox sub-observation stays available — exactly what an old Server
// accepts.
func TestProbeCLIRuntimeMissingWireCompat(t *testing.T) {
	obs := p.CLIToolObservation{Name: p.CLIToolPi, State: p.ObservationUnavailable, Reason: p.CLIReasonRuntimeMissing,
		Sandbox: &p.SandboxObservation{State: p.ObservationAvailable}}
	caps := p.RunnerCapabilities{CLITools: []p.CLIToolObservation{obs}}
	if err := caps.Validate(); err != nil {
		t.Fatalf("runtime-missing observation must validate: %v", err)
	}
	degraded := p.DegradeRuntimeMissingCapabilities(&caps)
	if degraded.CLITools[0].Reason != p.CLIReasonSandboxRefused {
		t.Fatalf("degraded reason = %q, want sandbox-refused", degraded.CLITools[0].Reason)
	}
	if degraded.CLITools[0].Sandbox.State != p.ObservationAvailable {
		t.Fatalf("degraded sandbox = %+v, want available preserved", degraded.CLITools[0].Sandbox)
	}
	if err := degraded.Validate(); err != nil {
		t.Fatalf("degraded observation must validate: %v", err)
	}
	if caps.CLITools[0].Reason != p.CLIReasonRuntimeMissing {
		t.Fatal("the published result must never be mutated")
	}
}
