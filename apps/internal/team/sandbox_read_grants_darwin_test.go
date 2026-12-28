//go:build darwin

package team

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sandboxReadGrantsTestEnv builds a launch env slice with one PATH entry
// and, when key is non-empty, one identity state entry.
func sandboxReadGrantsTestEnv(key, state string) []string {
	env := []string{"PATH=/usr/bin:/bin"}
	if key != "" {
		env = append(env, key+"="+state)
	}
	return env
}

// TestToolHomeReadGrantsUnderHome proves a tool installed under the personal
// home grants exactly its installation: the real executable's directory and
// the prefix when it sits in bin. A tool outside the home grants nothing,
// and no home-wide grant ever appears (#1016). Runs on the real home; the
// sample directory carries no sensitive content and is removed at the end.
func TestToolHomeReadGrantsUnderHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no personal home on this host: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "tool")
	if got := ToolHomeReadGrants(outside); got != nil {
		t.Fatalf("tool outside home: got grants %v", got)
	}
	if got := ToolHomeReadGrants(""); got != nil {
		t.Fatalf("empty tool: got grants %v", got)
	}
	if got := ToolHomeReadGrants("/no/such/tool"); got != nil {
		t.Fatalf("missing tool: got grants %v", got)
	}

	root, err := os.MkdirTemp(home, "cv-sandbox-grant-test-")
	if err != nil {
		t.Skipf("cannot create a sample directory under the real home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	bin := filepath.Join(root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(bin, "clitool")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got := ToolHomeReadGrants(exe)
	if len(got) != 2 || got[0] != bin || got[1] != root {
		t.Fatalf("tool under home in bin: grants = %v, want [%v %v]", got, bin, root)
	}
	if got := ToolHomeReadGrants(filepath.Join(root, "lib")); len(got) != 1 || got[0] != root {
		t.Fatalf("tool under home outside bin: grants = %v, want [%v]", got, root)
	}
}

// TestSandboxReadGrantsConfigLink proves a launch whose env carries a
// private CLI state grants exactly the host identity configuration source
// the state links back to (#1015, #1016) — never the state itself (already
// writable), never the home, and nothing when the env carries no state or
// the CLI is not a model CLI.
func TestSandboxReadGrantsConfigLink(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no personal home on this host: %v", err)
	}
	root, err := os.MkdirTemp(home, "cv-sandbox-grant-test-")
	if err != nil {
		t.Skipf("cannot create a sample directory under the real home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	src := filepath.Join(root, "host-codex")
	state := filepath.Join(root, "state")
	for _, d := range []string{src, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "auth.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	auth := filepath.Join(src, "auth.json")

	argv := []string{"/usr/local/bin/codex", "exec", "--json", "-"}
	env := sandboxReadGrantsTestEnv("CODEX_HOME", state)

	t.Setenv("CODEX_HOME", src)
	got := sandboxReadGrants(argv, env)
	// Exact-file grants (#1016): only the existing manifest entry, never the
	// source directory, the private state, or the home.
	if len(got) != 1 || got[0] != auth {
		t.Fatalf("config-link grants = %v, want [%v]", got, auth)
	}
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, state) || strings.Contains(joined, src+"\n") {
		t.Fatalf("granted more than the exact manifest entry: %v", got)
	}
	if strings.Contains(joined, home+"\n") || len(got) > 1 {
		t.Fatalf("grant is not exactly the identity entry: %v", got)
	}

	// Without a private state in the env, no grant is derived.
	if got := sandboxReadGrants(argv, sandboxReadGrantsTestEnv("", "")); got != nil {
		t.Fatalf("no state in env: grants = %v", got)
	}
	// Without env-backed source, the home default of the identity applies:
	// only the manifest entries that actually exist there are granted.
	t.Setenv("CODEX_HOME", "")
	got = sandboxReadGrants(argv, env)
	realHome := filepath.Join(home, ".codex")
	if _, err := os.Stat(realHome); err == nil {
		for _, g := range got {
			if !strings.HasPrefix(g, realHome+string(filepath.Separator)) && g != realHome {
				t.Fatalf("home-default identity grant outside the identity dir: %v", got)
			}
		}
	} else if got != nil {
		t.Fatalf("identity source missing: grants = %v", got)
	}
	// A shell (non-model) argv derives no config grant.
	if got := sandboxReadGrants([]string{"/bin/bash", "-c", "true"}, env); got != nil {
		t.Fatalf("shell argv: grants = %v", got)
	}
}

// TestSandboxCommandReadOnlyCarriesReadGrants is the Darwin acceptance argv
// shape for a member-model launch: sandbox-exec receives the PH deny
// parameter plus an explicit R grant for the identity source, while the
// write boundary stays untouched (#1016).
func TestSandboxCommandReadOnlyCarriesReadGrants(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no personal home on this host: %v", err)
	}
	root, err := os.MkdirTemp(home, "cv-sandbox-grant-test-")
	if err != nil {
		t.Skipf("cannot create a sample directory under the real home: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	src := filepath.Join(root, "host-pi")
	state := filepath.Join(root, "state")
	work := filepath.Join(root, "work")
	tmp := filepath.Join(root, "tmp")
	for _, d := range []string{src, state, work, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	auth := filepath.Join(src, "auth.json")
	if err := os.WriteFile(auth, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	orig := fsboxToolPath
	fake := filepath.Join(root, "sandbox-tool")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	fsboxToolPath = fake
	t.Cleanup(func() { fsboxToolPath = orig })

	argv := []string{"/usr/local/bin/pi", "--mode", "json"}
	env := sandboxReadGrantsTestEnv("PI_CODING_AGENT_DIR", state)
	t.Setenv("PI_CODING_AGENT_DIR", src)
	cmd, _, err := sandboxCommandReadOnly(t.Context(), argv, work, []string{tmp}, env, false, false)
	if err != nil {
		t.Fatalf("isolated construction: %v", err)
	}
	joined := strings.Join(cmd.Args, "\n")
	if !strings.Contains(joined, "PH="+home) {
		t.Fatalf("profile lacks the personal-home deny parameter:\n%s", joined)
	}
	if !strings.Contains(joined, "R0="+auth) {
		t.Fatalf("argv lacks the exact-file read grant for the identity entry:\n%s", joined)
	}
	if strings.Contains(joined, "R0="+src) {
		t.Fatalf("whole identity source granted instead of the exact entry:\n%s", joined)
	}
	if strings.Contains(joined, "W0="+src) {
		t.Fatalf("identity source wrongly granted writable:\n%s", joined)
	}
	if !strings.Contains(joined, tmp) {
		t.Fatalf("write boundary lost the managed temp directory:\n%s", joined)
	}
}
