package execprep

// Follow-up acceptance tests for the shared execution preparation:
// authorized controlled host lookup, actual version evidence, companion npm
// launcher probing, cumulative PATH across families, wrapper preservation,
// and hard npm constraints with typed pre-start gaps. Fixtures use POSIX
// shell launchers and are skipped on Windows; the Windows launcher helper is
// compile-checked separately.

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

func fWriteExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func fMakeDirs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func fHostNodeDist(t *testing.T, binDir, nodeVer, npmVer string) {
	t.Helper()
	fWriteExec(t, filepath.Join(binDir, "node"),
		"#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v"+nodeVer+"; exit 0; fi\nexit 0\n")
	if npmVer != "" {
		fWriteExec(t, filepath.Join(binDir, "npm"),
			"#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo "+npmVer+"; exit 0; fi\nexit 0\n")
	}
}

func fHostGoDist(t *testing.T, binDir, goVer string) {
	t.Helper()
	fWriteExec(t, filepath.Join(binDir, "go"),
		"#!/bin/sh\nif [ \"$1\" = version ]; then echo 'go version go"+goVer+" linux/amd64'; exit 0; fi\nexit 0\n")
}

func fWriteRelease(t *testing.T, root string, spec toolenv.Spec, files map[string]string, links map[string]string) string {
	t.Helper()
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		fWriteExec(t, filepath.Join(dir, filepath.FromSlash(name)), body)
	}
	for name, target := range links {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func fReleaseNodeScript(ver string) string {
	return "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v" + ver + "; exit 0; fi\nexit 0\n"
}

func fReleaseGoScript(ver string) string {
	return "#!/bin/sh\nif [ \"$1\" = version ]; then echo 'go version go" + ver + " linux/amd64'; exit 0; fi\nexit 0\n"
}

func fKeyCount(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if k, _, ok := strings.Cut(kv, "="); ok && k == key {
			n++
		}
	}
	return n
}

func fComposeEnv(base, additions []string) []string {
	return append(overrideEnv(base, additions), additions...)
}

func TestPrepareHostSelectsOnlyAuthorizedControlledDirs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	base := t.TempDir()
	ambient := filepath.Join(base, "ambient-bin")
	fHostGoDist(t, ambient, "1.27.5")
	t.Setenv("PATH", ambient)
	allowedEmpty := filepath.Join(base, "allowed-empty")
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	fMakeDirs(t, allowedEmpty, wt, tmp)

	// Ambient PATH has a compatible Go, but the caller's explicit controlled
	// PATH does not list it: Prepare must not select the unauthorized host.
	_, err := Prepare(context.Background(), Request{
		Argv: []string{"go", "version"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + allowedEmpty},
		Cache: func() (string, string, string) {
			t.Fatal("host-only preparation consulted a managed release cache")
			return "", "", ""
		},
	})
	me := requireMissing(t, err)
	if me.Stage != StageHostEntry || !me.CurrentlyMissingTool() || me.Version != "" {
		t.Fatalf("unauthorized ambient host must leave a missing host entry without an invented version, got %+v", me)
	}

	// A relative PATH entry is not an authorized controlled directory.
	rel := filepath.Join(base, "rel")
	fHostGoDist(t, filepath.Join(rel, "bin"), "1.27.5")
	if err := os.WriteFile(filepath.Join(base, "go"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = Prepare(context.Background(), Request{
		Argv: []string{"go", "version"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=rel/bin:."},
	})
	if me := requireMissing(t, err); me.Stage != StageHostEntry {
		t.Fatalf("relative PATH entries must not select a host, got %+v", me)
	}

	// The worktree itself is never an authorized controlled tool directory.
	wtWithTool := filepath.Join(base, "wt-tool")
	fHostGoDist(t, wtWithTool, "1.27.5")
	_, err = Prepare(context.Background(), Request{
		Argv: []string{"go", "version"}, Worktree: wtWithTool, Tmp: tmp,
		Env: []string{"PATH=" + wtWithTool},
	})
	if me := requireMissing(t, err); me.Stage != StageHostEntry {
		t.Fatalf("worktree PATH entry must not select a host, got %+v", me)
	}

	// An authorized absolute controlled directory selects the host and
	// reports its probed actual version.
	allowed := filepath.Join(base, "allowed-bin")
	fHostGoDist(t, allowed, "1.27.5")
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"go", "version"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + allowed},
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return nil, errors.New("must not provision when an authorized compatible host exists")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sel := res.Selections[0]
	wantEntry := filepath.Join(allowed, "go")
	if sel.Source != SourceHost || sel.Entry != wantEntry || sel.ActualVersion != "1.27.5" {
		t.Fatalf("selection = %+v, want authorized host %s actual 1.27.5", sel, wantEntry)
	}
	if res.Launch[0] != wantEntry {
		t.Fatalf("launch = %v, want pinned authorized host %s", res.Launch, wantEntry)
	}
}

func TestPrepareHostActualAndCompanionNPMEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	base := t.TempDir()
	dist := filepath.Join(base, "dist", "bin")
	ambient := filepath.Join(base, "ambient", "bin")
	fMakeDirs(t, dist, ambient)
	fWriteExec(t, filepath.Join(dist, "node"),
		"#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v26.13.1; exit 0; fi\nexit 0\n")
	fWriteExec(t, filepath.Join(dist, "npm"), `#!/bin/sh
if [ "$1" = "--version" ]; then
  if [ -f package.json ] || [ -f .npmrc ]; then echo PROJECT_CONFIG; exit 7; fi
  if [ -z "$NPM_CONFIG_USERCONFIG" ] || [ -s "$NPM_CONFIG_USERCONFIG" ]; then echo BAD_USERCONFIG; exit 8; fi
  echo 11.20.0
  exit 0
fi
exit 1
`)
	fWriteExec(t, filepath.Join(ambient, "node"),
		"#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo v20.0.0; exit 0; fi\nexit 0\n")
	// An ambient npm with a different version must never be used when the
	// selected distribution has its own companion npm.
	fWriteExec(t, filepath.Join(ambient, "npm"),
		"#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 9.9.9; exit 0; fi\nexit 0\n")
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	fMakeDirs(t, wt, tmp)
	if err := os.WriteFile(filepath.Join(wt, "package.json"), []byte(`{"name":"fixture"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".npmrc"), []byte("evil=true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	evilUserConfig := filepath.Join(base, "evil-npmrc")
	if err := os.WriteFile(evilUserConfig, []byte("prefix=/evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NPM_CONFIG_USERCONFIG", evilUserConfig)
	t.Setenv("npm_config_userconfig", evilUserConfig)

	res, err := Prepare(context.Background(), Request{
		Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + dist + string(os.PathListSeparator) + ambient},
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return nil, errors.New("must not provision with a compatible host distribution")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sel := res.Selections[0]
	if sel.Source != SourceHost || sel.ActualVersion != "26.13.1" || sel.NPMVersion != "11.20.0" {
		t.Fatalf("selection = %+v, want host actual node 26.13.1 and own npm 11.20.0", sel)
	}
	if sel.Entry != filepath.Join(dist, "npm") {
		t.Fatalf("entry = %q, want sibling npm %s", sel.Entry, filepath.Join(dist, "npm"))
	}

	// No sibling npm and no ambient fallback: node still works with empty
	// npm evidence, while requesting npm names the missing sibling.
	noNPM := filepath.Join(base, "nonpm", "bin")
	fHostNodeDist(t, noNPM, "26.13.0", "")
	res, err = Prepare(context.Background(), Request{
		Argv: []string{"node", "script.js"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + noNPM + string(os.PathListSeparator) + ambient},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Selections[0]; got.ActualVersion != "26.13.0" || got.NPMVersion != "" {
		t.Fatalf("selection = %+v, want node actual 26.13.0 and empty npm evidence (no ambient fallback)", got)
	}
	res.Close()

	_, err = Prepare(context.Background(), Request{
		Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + noNPM + string(os.PathListSeparator) + ambient},
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return nil, errors.New("must not acquire around missing host npm")
		},
	})
	if me := requireMissing(t, err); me.Stage != StageHostEntry || !strings.Contains(err.Error(), "complete host toolchain distribution") {
		t.Fatalf("missing sibling npm = %+v, want host-entry prerequisite refusal", err)
	}
}

func TestPrepareCompanionNPMSymlinkLauncher(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink/shebang launcher fixture is POSIX")
	}
	base := t.TempDir()
	dist := filepath.Join(base, "node-dist")
	bin := filepath.Join(dist, "bin")
	cli := filepath.Join(dist, "lib", "node_modules", "npm", "bin", "npm-cli.js")
	fMakeDirs(t, bin, filepath.Dir(cli))
	// A tiny fake node that answers --version, and when invoked through the
	// npm-cli.js shebang prints the npm version.
	fWriteExec(t, filepath.Join(bin, "node"), `#!/bin/sh
if [ "$1" = "--version" ]; then echo v26.13.0; exit 0; fi
echo 11.20.0
`)
	fWriteExec(t, cli, "#!/usr/bin/env node\n")
	if err := os.Symlink(filepath.Join("..", "lib", "node_modules", "npm", "bin", "npm-cli.js"), filepath.Join(bin, "npm")); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	fMakeDirs(t, wt, tmp)
	res, err := Prepare(context.Background(), Request{
		Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + bin},
		Acquire: func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return nil, errors.New("must not provision with a compatible host distribution")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	sel := res.Selections[0]
	if sel.ActualVersion != "26.13.0" || sel.NPMVersion != "11.20.0" {
		t.Fatalf("selection = %+v, want symlink npm launcher to resolve bundled npm 11.20.0", sel)
	}
}

func TestPrepareExtraFamiliesCumulativePathAndWrapperPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	base := t.TempDir()
	hostBin := filepath.Join(base, "host-bin")
	fHostNodeDist(t, hostBin, "20.0.0", "")
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	goSpec := toolenv.Spec{Tool: toolenv.Go, Version: DefaultGoVersion}
	nodeSpec := toolenv.Spec{Tool: toolenv.Node, Version: DefaultNodeVersion}
	goRelease := fWriteRelease(t, root, goSpec, map[string]string{
		"bin/go": fReleaseGoScript(DefaultGoVersion),
	}, nil)
	nodeRelease := fWriteRelease(t, root, nodeSpec, map[string]string{
		"bin/node": fReleaseNodeScript(DefaultNodeVersion),
		"bin/npm": `#!/bin/sh
if [ "$1" = "--version" ]; then echo 11.20.0; exit 0; fi
exec /usr/bin/env node --version
`,
	}, nil)
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	fMakeDirs(t, wt, tmp)
	acquired := map[toolenv.Spec]int{}
	req := Request{
		Argv:          []string{"/bin/sh", "-c", "npm run build && /usr/bin/env go version"},
		ExtraFamilies: []toolenv.Tool{toolenv.Node, toolenv.Go},
		Worktree:      wt, Tmp: tmp,
		Env: []string{"PATH=" + hostBin + string(os.PathListSeparator) + "/usr/bin:/bin"},
		Cache: func() (string, string, string) {
			return cachePath, root, ""
		},
		Acquire: func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			acquired[spec]++
			switch spec {
			case goSpec:
				return &provision.Installation{Dir: goRelease}, nil
			case nodeSpec:
				return &provision.Installation{Dir: nodeRelease}, nil
			default:
				t.Fatalf("unexpected acquire spec %+v", spec)
				return nil, nil
			}
		},
		Normalize: normalizeExisting(t),
		Guard:     func([]string, string) error { return nil },
	}
	res, err := Prepare(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if !slices.Equal(res.Launch, req.Argv) {
		t.Fatalf("wrapper argv was rewritten: launch=%v, want original %v", res.Launch, req.Argv)
	}
	if len(res.Selections) != 2 || res.Selections[0].Tool != toolenv.Go || res.Selections[1].Tool != toolenv.Node {
		t.Fatalf("selections = %+v, want Go then Node", res.Selections)
	}
	if res.Selections[0].ActualVersion != DefaultGoVersion {
		t.Fatalf("go actual = %q, want %s", res.Selections[0].ActualVersion, DefaultGoVersion)
	}
	if res.Selections[1].ActualVersion != DefaultNodeVersion || res.Selections[1].NPMVersion != "11.20.0" {
		t.Fatalf("node selection = %+v, want actual %s and npm 11.20.0", res.Selections[1], DefaultNodeVersion)
	}
	if acquired[goSpec] != 1 || acquired[nodeSpec] != 1 {
		t.Fatalf("acquired = %+v, want each family acquired once", acquired)
	}
	if n := fKeyCount(res.Additions, "PATH"); n != 1 {
		t.Fatalf("Path addition count = %d, want exactly one cumulative PATH: %v", n, res.Additions)
	}
	goBin := filepath.Join(goRelease, "bin")
	nodeBin := filepath.Join(nodeRelease, "bin")
	path, _ := envLookup(res.Additions, "PATH")
	parts := filepath.SplitList(path)
	if !slices.Contains(parts, goBin) || !slices.Contains(parts, nodeBin) {
		t.Fatalf("cumulative PATH lost a selected distribution: %v", parts)
	}
	if slices.Index(parts, goBin) > slices.Index(parts, hostBin) || slices.Index(parts, nodeBin) > slices.Index(parts, hostBin) {
		t.Fatalf("selected distributions must precede the controlled host PATH: %v", parts)
	}
	// Real child dispatch: the wrapper shell resolves npm from the selected
	// Node distribution, and that npm's /usr/bin/env node resolves the
	// selected Node distribution (not the incompatible host node); go also
	// resolves the selected Go release.
	finalEnv := fComposeEnv(append([]string{}, "PATH="+hostBin+string(os.PathListSeparator)+"/usr/bin:/bin", "HOME="+filepath.Join(base, "home")), res.Additions)
	cmd := exec.CommandContext(context.Background(), res.Launch[0], res.Launch[1:]...)
	cmd.Dir = wt
	cmd.Env = finalEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("real child dispatch failed: %v\n%s", err, out)
	}
	text := string(out)
	for _, want := range []string{"v" + DefaultNodeVersion, "go version go" + DefaultGoVersion} {
		if !strings.Contains(text, want) {
			t.Fatalf("child dispatch output %q missing %q", text, want)
		}
	}
	if strings.Contains(text, "v20.0.0") {
		t.Fatalf("child dispatch resolved the host node instead of selected distribution: %q", text)
	}

	// Narrow scope: a bare argv[0] family is pinned to its own selected
	// entry even when another family is also requested.
	goOnly, err := Prepare(context.Background(), Request{
		Argv: []string{"go", "version"}, ExtraFamilies: []toolenv.Tool{toolenv.Node},
		Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + hostBin + string(os.PathListSeparator) + "/usr/bin:/bin"},
		Cache: func() (string, string, string) {
			return cachePath, root, ""
		},
		Acquire: func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			switch spec {
			case goSpec:
				return &provision.Installation{Dir: goRelease}, nil
			case nodeSpec:
				return &provision.Installation{Dir: nodeRelease}, nil
			}
			return nil, errors.New("unexpected spec")
		},
		Normalize: normalizeExisting(t),
		Guard:     func([]string, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer goOnly.Close()
	goEntry := filepath.Join(goBin, "go")
	if goOnly.Launch[0] != goEntry || goOnly.Launch[1] != "version" {
		t.Fatalf("bare go launch = %v, want only go pinned to %s", goOnly.Launch, goEntry)
	}
	if len(goOnly.Selections) != 2 {
		t.Fatalf("selections = %+v, want both requested families", goOnly.Selections)
	}
	goOnly.Close()

	// Failure distinction: a successfully prepared command really exits 7
	// (an executed command failure), while preparation failure is a typed
	// pre-start gap before any child starts.
	failReq := Request{
		Argv: []string{"/bin/sh", "-c", "exit 7"}, ExtraFamilies: []toolenv.Tool{toolenv.Node},
		Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + hostBin + string(os.PathListSeparator) + "/usr/bin:/bin"},
		Cache: func() (string, string, string) {
			return cachePath, root, ""
		},
		Acquire: func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			if spec != nodeSpec {
				return nil, errors.New("unexpected spec")
			}
			return &provision.Installation{Dir: nodeRelease}, nil
		},
		Normalize: normalizeExisting(t),
		Guard:     func([]string, string) error { return nil },
	}
	failRes, err := Prepare(context.Background(), failReq)
	if err != nil {
		t.Fatalf("preparation itself failed: %v", err)
	}
	defer failRes.Close()
	if !slices.Equal(failRes.Launch, failReq.Argv) {
		t.Fatalf("wrapper argv changed: %v", failRes.Launch)
	}
	failEnv := fComposeEnv(append([]string{}, "PATH="+hostBin+string(os.PathListSeparator)+"/usr/bin:/bin", "HOME="+filepath.Join(base, "home")), failRes.Additions)
	failCmd := exec.CommandContext(context.Background(), failRes.Launch[0], failRes.Launch[1:]...)
	failCmd.Dir = wt
	failCmd.Env = failEnv
	err = failCmd.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 7 {
		t.Fatalf("real child exit = %v, want *exec.ExitError code 7", err)
	}
}

func TestPrepareHardNPMConstraints(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	setup := func(t *testing.T, pkgJSON, hostNode, hostNPM, managedNPM string) (*Request, func(*testing.T) (*Result, error, int)) {
		t.Helper()
		base := t.TempDir()
		hostBin := filepath.Join(base, "host-bin")
		fHostNodeDist(t, hostBin, hostNode, hostNPM)
		wt := filepath.Join(base, "wt")
		tmp := filepath.Join(base, "tmp")
		fMakeDirs(t, wt, tmp)
		if err := os.WriteFile(filepath.Join(wt, "package.json"), []byte(pkgJSON), 0o600); err != nil {
			t.Fatal(err)
		}
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		nodeSpec := toolenv.Spec{Tool: toolenv.Node, Version: DefaultNodeVersion}
		release := fWriteRelease(t, root, nodeSpec, map[string]string{
			"bin/node": fReleaseNodeScript(DefaultNodeVersion),
			"bin/npm":  "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo " + managedNPM + "; exit 0; fi\nexit 1\n",
		}, nil)
		req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
		if err != nil {
			t.Fatal(err)
		}
		acquired := 0
		acquire := func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			acquired++
			if spec != nodeSpec {
				t.Fatalf("Acquire spec = %+v, want %+v", spec, nodeSpec)
			}
			return &provision.Installation{Dir: release}, nil
		}
		request := &Request{
			Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
			Env: []string{"PATH=" + hostBin},
			Cache: func() (string, string, string) {
				return cachePath, root, ""
			},
			Acquire: acquire, Normalize: normalizeExisting(t),
			Guard:       func([]string, string) error { return nil },
			Requirement: req,
		}
		return request, func(t *testing.T) (*Result, error, int) {
			t.Helper()
			res, err := Prepare(context.Background(), *request)
			return &res, err, acquired
		}
	}

	t.Run("host-bundled-npm-matches", func(t *testing.T) {
		req, run := setup(t, `{"engines":{"node":">=26","npm":">=11.0.0"}}`, "26.13.1", "11.20.0", "11.20.0")
		req.Acquire = func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			return nil, errors.New("matching host bundled npm must not provision")
		}
		res, err, _ := run(t)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		sel := res.Selections[0]
		if sel.Source != SourceHost || sel.NPMVersion != "11.20.0" || sel.ActualVersion != "26.13.1" {
			t.Fatalf("selection = %+v, want matching host node/npm", sel)
		}
	})

	t.Run("host-mismatch-managed-matches", func(t *testing.T) {
		_, run := setup(t, `{"engines":{"node":">=26","npm":">=11.0.0"}}`, "26.13.1", "10.0.0", "11.20.0")
		res, err, acquired := run(t)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired != 1 {
			t.Fatalf("Acquire called %d times, want 1", acquired)
		}
		sel := res.Selections[0]
		if sel.Source != SourceManaged || sel.NPMVersion != "11.20.0" || sel.ActualVersion != DefaultNodeVersion {
			t.Fatalf("selection = %+v, want managed Node with bundled npm 11.20.0", sel)
		}
	})

	t.Run("managed-bundled-npm-mismatch-is-prestart-gap", func(t *testing.T) {
		_, run := setup(t, `{"engines":{"node":">=26","npm":">=11.0.0"}}`, "26.13.1", "10.0.0", "10.5.0")
		_, err, acquired := run(t)
		me := requireMissing(t, err)
		if me.Stage != StageNPM || me.Tool != toolenv.Node || me.Command != "npm" {
			t.Fatalf("missing error = %+v, want npm stage prestart gap for node", me)
		}
		for _, want := range []string{"10.5.0", ">=11.0.0", "host Node", "cannot satisfy"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("npm gap %q misses %q", err.Error(), want)
			}
		}
		if acquired != 1 {
			t.Fatalf("Acquire called %d times, want 1", acquired)
		}
	})

	t.Run("packageManager-exact-pin-with-integrity", func(t *testing.T) {
		_, run := setup(t, `{"packageManager":"npm@11.20.0+sha512.deadbeef"}`, "26.13.1", "11.20.1", "11.20.0")
		res, err, acquired := run(t)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired != 1 {
			t.Fatalf("Acquire called %d times, want 1 (host non-matching npm must not satisfy exact pin)", acquired)
		}
		if sel := res.Selections[0]; sel.Source != SourceManaged || sel.NPMVersion != "11.20.0" {
			t.Fatalf("selection = %+v, want managed Node with exact npm 11.20.0", sel)
		}
	})
}

func TestPrepareNPMConstraintMissingCompanionIsPrestartGap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture uses POSIX shell launchers")
	}
	base := t.TempDir()
	hostBin := filepath.Join(base, "host-bin")
	fHostNodeDist(t, hostBin, "26.13.1", "")
	wt := filepath.Join(base, "wt")
	tmp := filepath.Join(base, "tmp")
	fMakeDirs(t, wt, tmp)
	if err := os.WriteFile(filepath.Join(wt, "package.json"), []byte(`{"engines":{"node":">=26","npm":">=11"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	req, err := Resolve(context.Background(), wt, checkenvEntry("npm", "ci"))
	if err != nil {
		t.Fatal(err)
	}
	// A host that cannot verify its required npm companion must be refused
	// before launch without claiming a deterministic host lookup failure.
	_, err = Prepare(context.Background(), Request{
		Argv: []string{"npm", "ci"}, Worktree: wt, Tmp: tmp,
		Env: []string{"PATH=" + hostBin}, Requirement: req,
	})
	me := requireMissing(t, err)
	if me.Stage != StageNPM || me.CurrentlyMissingTool() || !strings.Contains(me.Error(), "no companion npm") {
		t.Fatalf("host without a verified npm companion must report the npm failure: %+v", me)
	}
}
