package node

// Login-status probe tests. Mock boundary (recorded for review): the
// production probe runs the real configured codex CLI's `login status`;
// these tests stand in a stub `codex` command (a shell script on Unix, a
// .cmd file on Windows) configured exactly as the Team launch would be —
// through Config.Models — so the real selection, configuration and
// execution path is exercised end to end. No real CLI is launched, no
// network is touched, no credential is real. What is proven here is the
// selection rule (only a configured, natively named codex command is
// queried), the trust boundary (only explicit logged-in / not-logged-in
// answers conclude), the same-identity inheritance of the process
// environment, and the degradation of every inconclusive outcome to
// unknown/probe-failed.

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// stubCLI writes a stub command that answers body and exits code (or hangs
// when slow) at dir/name, and returns its absolute path.
func stubCLI(t *testing.T, dir, name, body string, code int, slow bool) string {
	t.Helper()
	var script string
	if runtime.GOOS == "windows" {
		script = "@echo off\r\n"
		if body != "" {
			script += "echo " + body + "\r\n"
		}
		if slow {
			script += "ping -n 30 127.0.0.1 > nul\r\n"
		}
		script += "exit /b " + itoa(code) + "\r\n"
		name += ".cmd"
	} else {
		script = "#!/bin/sh\n"
		if body != "" {
			script += "printf '%s\\n' '" + body + "'\n"
		}
		if slow {
			script += "sleep 30\n"
		}
		script += "exit " + itoa(code) + "\n"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// stubCLIErr is stubCLI with the answer on stderr instead of stdout —
// the shape observed in the wild: exit 0, empty stdout, the status line
// on stderr.
func stubCLIErr(t *testing.T, dir, name, body string, code int) string {
	t.Helper()
	var script string
	if runtime.GOOS == "windows" {
		script = "@echo off\r\n"
		if body != "" {
			script += "echo " + body + " 1>&2\r\n"
		}
		script += "exit /b " + itoa(code) + "\r\n"
		name += ".cmd"
	} else {
		script = "#!/bin/sh\n"
		if body != "" {
			script += "printf '%s\\n' '" + body + "' 1>&2\n"
		}
		script += "exit " + itoa(code) + "\n"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func itoa(i int) string { return strconv.Itoa(i) }

// probeClient returns a Client whose configured models point every role at
// argv, the exact selection the Team launch resolves.
func probeClient(t *testing.T, argv []string) *Client {
	t.Helper()
	m := p.Models{Lead: argv, Worker: argv, Reviewer: argv}
	c := NewClient("http://unused.invalid", "token", "", t.TempDir())
	c.setRunner(Config{Runtime: t.TempDir(), Models: m})
	return c
}

func loginStates(caps *p.RunnerCapabilities) map[string]p.ModelLoginCapability {
	states := map[string]p.ModelLoginCapability{}
	for _, m := range caps.ModelLogins {
		states[m.ID] = m
	}
	return states
}

func TestProbeCodexLoginConcludesOnlyOnExplicitAnswers(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		code       int
		onStderr   bool
		wantState  string
		wantReason string
	}{
		{"explicit login", "Logged in using ChatGPT", 0, false, p.CapabilityReady, ""},
		{"login answer is case/prefix tolerant", "logged in using chatgpt", 0, false, p.CapabilityReady, ""},
		{"explicit logout", "Not logged in", 1, false, p.CapabilityUnavailable, ""},
		// The status answer travels on stderr in the wild: exit 0, empty
		// stdout, the status line on stderr.
		{"login answer on stderr", "Logged in using ChatGPT", 0, true, p.CapabilityReady, ""},
		{"logout answer on stderr", "Not logged in", 1, true, p.CapabilityUnavailable, ""},
		// Unrecognized output, abnormal exits and contradictory answers
		// are all unknown/probe-failed — never a guess in either direction.
		{"unrecognized success output", "something unfamiliar", 0, false, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"empty success output", "", 0, false, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"negated word inside success output", "not logged in", 0, false, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"negative answer under successful exit", "Not logged in", 0, true, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"positive answer under failing exit", "Logged in using ChatGPT", 1, true, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"abnormal exit code", "Not logged in", 2, false, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
		{"abnormal exit without the answer", "", 1, false, p.CapabilityUnknown, p.CapabilityReasonProbeFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var argv0 string
			if tc.onStderr {
				argv0 = stubCLIErr(t, t.TempDir(), "codex", tc.body, tc.code)
			} else {
				argv0 = stubCLI(t, t.TempDir(), "codex", tc.body, tc.code, false)
			}
			got := probeCodexLogin(context.Background(), argv0)
			if got.ID != "openai" || got.State != tc.wantState || got.Reason != tc.wantReason {
				t.Fatalf("got %+v, want state=%q reason=%q", got, tc.wantState, tc.wantReason)
			}
			if err := (p.RunnerCapabilities{ModelLogins: []p.ModelLoginCapability{got}}).Validate(); err != nil {
				t.Fatalf("observation must be wire-valid: %v", err)
			}
		})
	}
}

func TestProbeCodexLoginStreamCrossChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("cross-stream script shapes differ; the portable line-level rules are covered directly below")
	}
	t.Run("positive on stdout and negative on stderr contradict", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "codex")
		script := "#!/bin/sh\necho 'Logged in using ChatGPT'\necho 'Not logged in' 1>&2\nexit 0\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := probeCodexLogin(context.Background(), path); got.State != p.CapabilityUnknown || got.Reason != p.CapabilityReasonProbeFailed {
			t.Fatalf("contradictory streams must stay unknown/probe-failed, got %+v", got)
		}
	})
	t.Run("negative on stderr with noise and exit 1 concludes unavailable", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "codex")
		script := "#!/bin/sh\necho 'some unrelated noise'\necho 'Not logged in' 1>&2\nexit 1\n"
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := probeCodexLogin(context.Background(), path); got.State != p.CapabilityUnavailable {
			t.Fatalf("noise-prefixed negative answer must conclude unavailable, got %+v", got)
		}
	})
}

// The bounded, line-level judging rules are portable and tested directly:
// overflow and contradiction are untrusted, noise lines are tolerated,
// and neither stream is ever echoed.
func TestStatusVerdictAndBoundedWriter(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		overflow bool
		want     int
	}{
		{"empty", "", false, statusNone},
		{"noise only", "hello world\n\n", false, statusNone},
		{"noise around positive", "noise\nLogged in using ChatGPT\nnoise", false, statusLoggedIn},
		{"negated form", "Not logged in", false, statusNotLoggedIn},
		{"contradiction in one stream", "Not logged in\nLogged in", false, statusUntrusted},
		{"overflow", "Logged in", true, statusUntrusted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := statusVerdict(tc.text, tc.overflow); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
	w := &boundedWriter{max: 8}
	if n, err := w.Write([]byte("0123456789")); n != 10 || err != nil {
		t.Fatalf("writer must accept the full write: %d %v", n, err)
	}
	if !w.overflow || w.buf.String() != "01234567" {
		t.Fatalf("overflow must be marked and content capped: %q %v", w.buf.String(), w.overflow)
	}
}

// The stub echoed $CODEX_HOME, which only reads as "logged in" when the
// process environment reached the child unchanged — the same-identity
// property the production query depends on.
func TestProbeCodexLoginInheritsLaunchIdentity(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "identity-home")
	if err := os.MkdirAll(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_HOME", marker)
	// The stub answers "logged in" only when it sees the same CODEX_HOME
	// this process carries.
	argv0 := filepath.Join(dir, "codex")
	script := "#!/bin/sh\n" +
		"if [ \"$CODEX_HOME\" = \"" + marker + "\" ]; then\n" +
		"  echo \"Logged in using ChatGPT\"\n" +
		"else\n\techo \"Not logged in\"; exit 1\nfi\n"
	if err := os.WriteFile(argv0, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := probeCodexLogin(context.Background(), argv0); got.State != p.CapabilityReady {
		t.Fatalf("same-identity query must conclude from the inherited environment, got %+v", got)
	}
}

func TestProbeCodexLoginBoundedTimeout(t *testing.T) {
	argv0 := stubCLI(t, t.TempDir(), "codex", "Logged in using ChatGPT", 0, true)
	started := time.Now()
	got := probeCodexLogin(context.Background(), argv0)
	if got.State != p.CapabilityUnknown || got.Reason != p.CapabilityReasonProbeFailed {
		t.Fatalf("an exceeded bound must stay unknown/probe-failed, got %+v", got)
	}
	if d := time.Since(started); d > loginStatusBound+5*time.Second {
		t.Fatalf("probe overran its bound by far: %v", d)
	}
}

func TestProbeModelLoginsSelectionRules(t *testing.T) {
	t.Run("configured native codex is queried", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "codex", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0, "exec", "--model", "gpt-5"}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityReady {
			t.Fatalf("configured codex must be observed, got %+v", states["openai"])
		}
	})
	t.Run("wrapper that is not the native codex command is never queried", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "codex-launcher", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnknown || states["openai"].Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("an untrusted wrapper must stay unobserved, got %+v", states["openai"])
		}
	})
	t.Run("provider flags alone never qualify a command", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "somecli", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0, "--provider", "openai"}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnknown || states["openai"].Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("a non-codex command must stay unobserved, got %+v", states["openai"])
		}
	})
	t.Run("fallback commands are part of the launch selection", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "codex", "Not logged in", 1, false)
		c := NewClient("http://unused.invalid", "token", "", t.TempDir())
		c.setRunner(Config{Runtime: t.TempDir(), Models: p.Models{
			Lead:          []string{filepath.Join(t.TempDir(), "missing")},
			LeadFallbacks: [][]string{{argv0}},
		}})
		states := loginStates(c.probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnavailable {
			t.Fatalf("a configured fallback codex must be observed, got %+v", states["openai"])
		}
	})
	t.Run("a profile override cannot be attributed and stays unobserved", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "codex", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0, "--profile", "work"}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnknown || states["openai"].Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("a profile override must stay unobserved, got %+v", states["openai"])
		}
	})
	t.Run("two distinct codex identities cannot be attributed by one probe", func(t *testing.T) {
		a := stubCLI(t, t.TempDir(), "codex-a", "Logged in using ChatGPT", 0, false)
		b := stubCLI(t, t.TempDir(), "codex-b", "Logged in using ChatGPT", 0, false)
		c := NewClient("http://unused.invalid", "token", "", t.TempDir())
		c.setRunner(Config{Runtime: t.TempDir(), Models: p.Models{Lead: []string{a}, Worker: []string{b}, Reviewer: []string{a}}})
		states := loginStates(c.probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnknown || states["openai"].Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("two distinct codex commands must stay unobserved, got %+v", states["openai"])
		}
	})
	t.Run("the same codex command shared by every role is attributable", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "codex", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0, "--model", "gpt-5"}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityReady {
			t.Fatalf("one shared codex command must be observed, got %+v", states["openai"])
		}
	})
	t.Run("claude has no reliably parseable native status query", func(t *testing.T) {
		argv0 := stubCLI(t, t.TempDir(), "claude", "Logged in using ChatGPT", 0, false)
		states := loginStates(probeClient(t, []string{argv0}).probeBaseCapabilities(context.Background()))
		if states["anthropic"].State != p.CapabilityUnknown || states["anthropic"].Reason != p.CapabilityReasonProbeUnsupported {
			t.Fatalf("anthropic must stay unknown/probe-unsupported, got %+v", states["anthropic"])
		}
		if _, ok := states["zhipu"]; ok {
			t.Fatal("zhipu has no observer in this build and must stay absent (unknown)")
		}
	})
	t.Run("unconfigured provider stays unknown and never ready", func(t *testing.T) {
		states := loginStates(probeClient(t, []string{"echo"}).probeBaseCapabilities(context.Background()))
		if states["openai"].State != p.CapabilityUnknown {
			t.Fatalf("unconfigured codex must stay unknown, got %+v", states["openai"])
		}
	})
}

// The whole heartbeat-path probe stays wire-valid and bounded: intake
// unknown/probe-unsupported, platform present, no platform-verify entry
// observation (#1187), and a cancelled context degrades every observation
// without blocking.
func TestProbeCapabilitiesWireShapeAndDegradation(t *testing.T) {
	argv0 := stubCLI(t, t.TempDir(), "codex", "Logged in using ChatGPT", 0, false)
	c := probeClient(t, []string{argv0})
	caps := c.probeCapabilitiesCached(context.Background())
	if err := caps.Validate(); err != nil {
		t.Fatalf("probe produced an invalid block: %v", err)
	}
	if caps.Platform == nil {
		t.Fatal("probe omitted its own platform")
	}
	if caps.Intake == nil || caps.Intake.State != p.CapabilityUnknown || caps.Intake.Reason != p.CapabilityReasonProbeUnsupported {
		t.Fatalf("intake must stay unknown/probe-unsupported, got %+v", caps.Intake)
	}
	if len(caps.Entries) != 0 {
		t.Fatalf("no entry observation is reported anymore (#1187), got %+v", caps.Entries)
	}
	if loginStates(caps)["openai"].State != p.CapabilityReady {
		t.Fatalf("openai: %+v", loginStates(caps)["openai"])
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	caps = c.probeCapabilitiesCached(ctx)
	if err := caps.Validate(); err != nil {
		t.Fatalf("degraded block must stay valid: %v", err)
	}
	for _, m := range caps.ModelLogins {
		if m.State != p.CapabilityUnknown {
			t.Fatalf("cancelled probe must degrade to unknown, got %+v", m)
		}
	}
}
