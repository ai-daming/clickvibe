//go:build darwin || linux

package team

// Provable wrapper families and Node-shebang model launchers (issue #1021
// wave 3): a configured check or member shell command may invoke go/node/
// npm through a wrapper, and a trusted model CLI may be a Node shebang
// launcher. Both resolve their tools through the same shared preparation;
// the original argv and wrapper priority stay untouched in every case.

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"slices"
)

// TestPrepareToolchainWrappedShellExtraFamily proves a wrapper shell entry
// prepares its provably invoked node family through ExtraFamilies while
// the wrapper argv is preserved verbatim.
func TestPrepareToolchainWrappedShellExtraFamily(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture harness is Unix-shaped")
	}
	// Host-only (#1222): the provably invoked node family resolves through
	// the launch env's controlled PATH.
	nodeBin := filepath.Join(t.TempDir(), "node-bin")
	writeHostTool(t, nodeBin, "node", "#!/bin/sh\necho released \"$@\"\n")
	tk, wt, tmp := unitToolchainTeam(t, "")
	if err := os.WriteFile(filepath.Join(wt, "run.sh"), []byte("#!/bin/sh\nnode -p 'process.version'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + nodeBin, "TMPDIR=" + tmp}
	families := CheckEntryFamilies(context.Background(), wt, checkenv.Entry{Index: -1, Argv: []string{"bash", "run.sh"}, Dir: "."})
	if len(families) != 1 || families[0] != toolenv.Node {
		t.Fatalf("CheckEntryFamilies(bash run.sh) = %v, want [node]", families)
	}
	res, err := tk.prepareToolchain(context.Background(), []string{"bash", "run.sh"}, wt, tmp, env, nil, families, nil)
	if err != nil {
		t.Fatalf("prepareToolchain: %v", err)
	}
	defer res.Close()
	if res.Launch[0] != "bash" || res.Launch[1] != "run.sh" {
		t.Fatalf("wrapper argv rewritten: %v", res.Launch)
	}
	found := false
	for _, sel := range res.Selections {
		if sel.Tool == toolenv.Node && sel.Source == execprep.SourceHost {
			found = true
		}
	}
	if !found {
		t.Fatalf("node family not prepared: %+v", res.Selections)
	}
	// The additions put the selected node bin on the child PATH
	// without touching the wrapper.
	path, _ := toolEnvLookup(res.Additions, "PATH")
	if path == "" {
		t.Fatalf("no PATH addition: %+v", res.Additions)
	}
}

// TestModelLauncherNodeShebangEmptyPath runs a real Node-shebang model
// launcher fixture through the real sandbox boundary under an empty
// runtime PATH: the launcher file provably needs node, the shared
// preparation supplies the managed release, the launch argv stays the
// launcher file itself, and the model identity's own HOME/config and tool
// endpoint variables survive the launch unchanged.
func TestModelLauncherNodeShebangEmptyPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang launchers are a Unix launch mechanism")
	}
	realNode, err := exec.LookPath("node")
	if err != nil {
		t.Skip("no host node for the fixture interpreter")
	}
	// The trusted tool directory carries the host interpreter: the launch
	// env PATH is explicitly empty, so the shebang's `env node` dispatch
	// must resolve through the prepared additions (the frozen
	// toolchain_paths snapshot), never the ambient environment.
	realNode, err = filepath.EvalSymlinks(realNode)
	if err != nil {
		t.Fatal(err)
	}
	nodeBin := filepath.Dir(realNode)
	dir := t.TempDir()
	tk := &team{dir: dir, job: protocol.Job{ToolchainDirs: &protocol.ToolchainDirs{Dirs: []string{nodeBin}}}}
	launcher := filepath.Join(dir, "model-cli")
	if err := os.WriteFile(launcher, []byte("#!/usr/bin/env node\nprocess.stdout.write('model-launcher-node-ok:' + process.version);\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	families := modelLauncherFamilies([]string{launcher}, dir, []string{"PATH="})
	if len(families) != 1 || families[0] != toolenv.Node {
		t.Fatalf("modelLauncherFamilies = %v, want [node]", families)
	}
	// A native binary and a shell wrapper are recognized as nothing.
	shell := filepath.Join(dir, "model-sh")
	if err := os.WriteFile(shell, []byte("#!/bin/sh\necho hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := modelLauncherFamilies([]string{shell}, dir, []string{"PATH="}); got != nil {
		t.Fatalf("shell wrapper recognized as %v, want none", got)
	}
	if got := modelLauncherFamilies([]string{realNode}, dir, nil); got != nil {
		t.Fatalf("native binary recognized as %v, want none", got)
	}

	env := []string{"PATH=", "TMPDIR=" + dir, "HOME=" + filepath.Join(dir, "auth-home"), "CLAUDE_CONFIG_DIR=" + filepath.Join(dir, "auth-home")}
	launchCtx, env, err := tk.prepareToolchainEnv(t.Context(), dir, dir, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := tk.prepareToolchain(launchCtx, []string{launcher}, dir, dir, env, nil, families, nil)
	if err != nil {
		t.Fatalf("prepareToolchain: %v", err)
	}
	defer res.Close()
	if res.Launch[0] != launcher {
		t.Fatalf("launcher argv rewritten: %v", res.Launch)
	}
	toolAdd := modelToolAdditions(res.Additions)
	for _, kv := range toolAdd {
		if k, _, _ := strings.Cut(kv, "="); k != "PATH" && k != "GOTOOLCHAIN" {
			t.Fatalf("model tool addition %q leaks beyond dispatch", kv)
		}
	}
	env = append(overrideEnv(env, toolAdd), toolAdd...)
	if _, ok := toolEnvLookup(env, "CLAUDE_CONFIG_DIR"); !ok {
		t.Fatalf("model identity config env lost: %v", env)
	}
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(withToolReadGrants(launchCtx, res.Selections), 60*time.Second)
	defer cancel()
	if _, err := runModelIsolated(ctx, res.Launch, nil, dir, "", env, nil, &out, nil, nil, nil, nil); err != nil {
		t.Fatalf("real sandbox launch: %v", err)
	}
	if !strings.Contains(out.String(), "model-launcher-node-ok") {
		t.Fatalf("launcher output = %q, want marker", out.String())
	}
}

// TestShellEntryWrappedProgram exercises the member shell entry with an
// actual program invoked through a wrapper script: the shell command runs
// the wrapped node/go program under the shared preparation and the report
// argv stays the user's command.
func TestShellEntryWrappedProgram(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture harness is Unix-shaped")
	}
	// Host-only (#1222): the provably invoked go family resolves through
	// the launch env's controlled PATH.
	goBin := filepath.Join(t.TempDir(), "go-bin")
	writeHostTool(t, goBin, "go", "#!/bin/sh\necho wrapped-go \"$@\"\n")
	tk, wt, tmp := unitToolchainTeam(t, "")
	if err := os.WriteFile(filepath.Join(wt, "wrap.sh"), []byte("#!/bin/sh\ngo version\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	argv := []string{"bash", "wrap.sh"}
	families := CheckEntryFamilies(context.Background(), wt, checkenv.Entry{Index: -1, Argv: append([]string(nil), argv...), Dir: "."})
	if len(families) != 1 || families[0] != toolenv.Go {
		t.Fatalf("checkEntryFamilies = %v, want [go]", families)
	}
	env := []string{"PATH=" + goBin, "TMPDIR=" + tmp}
	res, err := tk.prepareToolchain(context.Background(), argv, wt, tmp, env, nil, families, nil)
	if err != nil {
		t.Fatalf("prepareToolchain: %v", err)
	}
	defer res.Close()
	if res.Launch[0] != "bash" {
		t.Fatalf("wrapper argv rewritten: %v", res.Launch)
	}
	found := false
	for _, sel := range res.Selections {
		if sel.Tool == toolenv.Go && sel.Source == execprep.SourceHost {
			found = true
		}
	}
	if !found {
		t.Fatalf("go family not prepared: %+v", res.Selections)
	}
}

// TestModelLauncherRecognitionProvenEnvNodeOnly proves the recognition
// accepts only a proven env/PATH Node shebang: a shell wrapper naming node
// (`#!/bin/sh node`) and an absolute direct interpreter (`#!/some/node`)
// are recognized as nothing — the kernel execs those forms themselves, so
// no managed PATH interpreter can replace them — while `env -S node` stays
// a proven PATH dispatch. A bare program name under an explicitly empty
// PATH never falls back to the ambient PATH.
func TestModelLauncherRecognitionProvenEnvNodeOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang launchers are a Unix launch mechanism")
	}
	dir := t.TempDir()
	write := func(name, line string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(line+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	shellNode := write("sh-node", "#!/bin/sh node")
	if got := modelLauncherFamilies([]string{shellNode}, dir, []string{"PATH="}); got != nil {
		t.Fatalf("#!/bin/sh node recognized as %v, want none", got)
	}
	direct := write("direct-node", "#!/usr/local/model/node-hardcoded")
	if got := modelLauncherFamilies([]string{direct}, dir, []string{"PATH="}); got != nil {
		t.Fatalf("direct interpreter recognized as %v, want none", got)
	}
	envSplit := write("env-split", "#!/usr/bin/env -S node")
	families := modelLauncherFamilies([]string{envSplit}, dir, []string{"PATH="})
	if len(families) != 1 || families[0] != toolenv.Node {
		t.Fatalf("env -S node = %v, want [node]", families)
	}
	// An explicitly empty PATH stays empty: the ambient PATH must not be
	// consulted even when the program exists there.
	if real, err := exec.LookPath("node"); err == nil {
		if got := modelLauncherFamilies([]string{filepath.Base(real)}, dir, []string{"PATH="}); got != nil {
			t.Fatalf("empty PATH fell back to ambient for %v", got)
		}
	}
	// A path-qualified relative launcher keeps its existing resolution.
	write("env-node", "#!/usr/bin/env node")
	if got := modelLauncherFamilies([]string{"./env-node"}, dir, []string{"PATH="}); len(got) != 1 || got[0] != toolenv.Node {
		t.Fatalf("./env-node = %v, want [node]", got)
	}
}

// TestToolReadGrantsContextCarriage proves the context carries exactly the
// selected tools' validated release directories / exact host entry files,
// grants nothing without selections, and drops duplicates.
func TestToolReadGrantsContextCarriage(t *testing.T) {
	if got := toolReadGrants(context.Background()); got != nil {
		t.Fatalf("empty context = %v, want none", got)
	}
	ctx := withToolReadGrants(context.Background(), []execprep.Selection{
		{Tool: toolenv.Node, Release: "/tools/node-v1", Entry: "/tools/node-v1/bin/node"},
		{Tool: toolenv.Go, Entry: "/usr/local/go/bin/go"},
		{Tool: toolenv.Node, Release: "/tools/node-v1", Entry: "/tools/node-v1/bin/node"},
	})
	got := toolReadGrants(ctx)
	want := []string{"/tools/node-v1", "/usr/local/go/bin/go"}
	if !slices.Equal(got, want) {
		t.Fatalf("toolReadGrants = %v, want %v", got, want)
	}
}

// copyFileReal copies src to dst through a streamed copy: the fixture may
// carry a real interpreter binary, which is far too large for a whole-file
// read into memory.
func copyFileReal(dst, src string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
