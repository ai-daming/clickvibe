package intake

// #1016 F2 regression: the per-call (sessionless / isolated-intent) model
// launch must pass the SAME CLI identity it provisioned private state for
// into the grant-collection hook — on macOS the boundary can otherwise not
// read the identity configuration it just linked into the private state.
// Recorded on Linux through the existing hook; the darwin-tagged boundary
// rules themselves still need a real Mac run.

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

const codexF2FakeReply = `cat >/dev/null
printf '{"type":"thread.started","thread_id":"T-F2"}\n'
printf '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"回复"}}\n'
echo '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`

func TestInvokePerCallGrantCLIIdentity1016F2(t *testing.T) {
	// Trusted config source with one file manifest entry, linked into the
	// per-call private state by intakePrivateCLI.
	host := t.TempDir()
	t.Setenv("CODEX_HOME", host)
	auth := filepath.Join(host, "auth.json")
	if err := os.WriteFile(auth, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	var gotExe, gotCLI, gotState string
	var gotGrants []string
	var gotLinked bool
	called := false
	orig := modelSandboxReadGrants
	// Grants are captured inside the hook: the per-call state directory is
	// cleaned up when invoke returns, so a later recomputation proves
	// nothing.
	modelSandboxReadGrants = func(exe, cli, stateDir string) ([]string, error) {
		called = true
		gotExe, gotCLI, gotState = exe, cli, stateDir
		grants, err := orig(exe, cli, stateDir)
		gotGrants = append([]string{}, modelSandboxReadable(exe, cli, stateDir)...)
		gotLinked = stateDir != "" && func() bool {
			_, serr := os.Lstat(filepath.Join(stateDir, "auth.json"))
			return serr == nil
		}()
		return grants, err
	}
	t.Cleanup(func() { modelSandboxReadGrants = orig })

	script := writeScript(t, "codex", codexF2FakeReply)
	m := &modelRunner{argv: []string{script, "exec", "--json"}, timeout: 10 * time.Second}
	if _, err := m.invoke(context.Background(), "discussion", "提示", modeltools.Handler{}); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if !called {
		t.Fatal("grant collection hook was not called")
	}
	if gotCLI != intakeNativeCodex {
		t.Fatalf("per-call launch collected grants for CLI %q, want codex — the identity just provisioned", gotCLI)
	}
	if gotState == "" {
		t.Fatal("per-call codex launch collected no private state directory")
	}
	if filepath.Base(gotState) == "cli-state" || !filepath.IsAbs(gotState) {
		t.Fatalf("unexpected state dir %q", gotState)
	}
	if gotExe == "" || filepath.Base(gotExe) != "codex" {
		t.Fatalf("collected exe %q, want the resolved codex entry", gotExe)
	}

	// The collected CLI and state directory describe the same ownership:
	// the trusted manifest entries the state actually links are granted
	// under that CLI (auth.json here).
	authReal, err := filepath.EvalSymlinks(auth)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, g := range gotGrants {
		if g == authReal {
			found = true
		}
	}
	if !found {
		t.Fatalf("read grants %v do not contain the linked trusted auth %q", gotGrants, authReal)
	}
	if len(gotGrants) != 2 {
		t.Fatalf("read grants = %v, want exactly the resolved executable plus the linked trusted auth", gotGrants)
	}
	if !gotLinked {
		// Checked inside the hook: the per-call state directory is gone by
		// the time invoke returns.
		t.Fatal("collected state dir does not link the trusted auth entry")
	}
}

func TestInvokePerCallPlainCommandNoIdentity1016F2(t *testing.T) {
	var gotCLI, gotState string
	var gotGrants []string
	called := false
	orig := modelSandboxReadGrants
	modelSandboxReadGrants = func(exe, cli, stateDir string) ([]string, error) {
		called = true
		gotCLI, gotState = cli, stateDir
		grants, err := orig(exe, cli, stateDir)
		gotGrants = append([]string{}, modelSandboxReadable(exe, cli, stateDir)...)
		return grants, err
	}
	t.Cleanup(func() { modelSandboxReadGrants = orig })

	script := writeScript(t, "judge.sh", `cat >/dev/null
printf '%s' '回复'
`)
	m := &modelRunner{argv: []string{script}, timeout: 10 * time.Second}
	if _, err := m.invoke(context.Background(), "discussion", "提示", modeltools.Handler{}); err != nil {
		t.Fatalf("invoke: %v", err)
	}
	if !called {
		t.Fatal("grant collection hook was not called")
	}
	// A plain non-native command never provisions private state, so no
	// manifest identity can apply: no state directory, and the only grant
	// is the resolved executable itself (never a linked host entry).
	if gotState != "" {
		t.Fatalf("plain non-native launch collected state %q, want none", gotState)
	}
	if cliStateLinkGrants(gotCLI, gotState) != nil {
		t.Fatalf("plain non-native launch derived identity grants %v", cliStateLinkGrants(gotCLI, gotState))
	}
	if len(gotGrants) > 1 {
		t.Fatalf("plain non-native launch collected grants %v, want at most the executable", gotGrants)
	}
}
