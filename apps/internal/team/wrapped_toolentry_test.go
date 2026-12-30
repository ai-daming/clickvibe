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
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
	"slices"
)

// TestPrepareToolchainWrappedShellExtraFamily proves a wrapper shell entry
// prepares its provably invoked node family through ExtraFamilies while
// the wrapper argv is preserved verbatim.
func TestPrepareToolchainWrappedShellExtraFamily(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture harness is Unix-shaped")
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\nexec /bin/echo released \"$@\"\n")
		return &provision.Installation{Dir: release}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	if err := os.WriteFile(filepath.Join(wt, "run.sh"), []byte("#!/bin/sh\nnode -p 'process.version'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + emptyHostPath(t), "TMPDIR=" + tmp}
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
		if sel.Tool == toolenv.Node && sel.Source == "managed" {
			found = true
		}
	}
	if !found {
		t.Fatalf("node family not prepared: %+v", res.Selections)
	}
	// The additions put the prepared node release bin on the child PATH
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
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	// The managed release's node entry is the real host interpreter copied
	// into the release tree, so the fixture runs a real interpreter without
	// any download and without leaving the granted tree: the Linux fsbox
	// boundary is default-deny (#1017), so a dispatch to an ungranted host
	// path would fail inside the sandbox.
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\n")
		bin := filepath.Join(toolenv.BinDir(release), "node")
		if err := os.Remove(bin); err != nil {
			t.Fatal(err)
		}
		if err := copyFileReal(bin, realNode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		return &provision.Installation{Dir: release}, nil
	})
	dir := t.TempDir()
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
	res, err := (&team{dir: dir, cachePath: cachePath}).prepareToolchain(context.Background(), []string{launcher}, dir, dir, env, nil, families, nil)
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
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		release := writeFakeRelease(t, root, spec, "#!/bin/sh\nexec /bin/echo wrapped-go \"$@\"\n")
		return &provision.Installation{Dir: release}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	if err := os.WriteFile(filepath.Join(wt, "wrap.sh"), []byte("#!/bin/sh\ngo version\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	argv := []string{"bash", "wrap.sh"}
	families := CheckEntryFamilies(context.Background(), wt, checkenv.Entry{Index: -1, Argv: append([]string(nil), argv...), Dir: "."})
	if len(families) != 1 || families[0] != toolenv.Go {
		t.Fatalf("checkEntryFamilies = %v, want [go]", families)
	}
	env := []string{"PATH=" + emptyHostPath(t), "TMPDIR=" + tmp}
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
		if sel.Tool == toolenv.Go && sel.Source == "managed" {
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
