package team

// Toolchain execution entry tests (#1019 wave 2, host-only per #1222).
// Preparation never downloads: fixtures are fake host toolchains — either
// plain host binaries on PATH or complete fixture distributions published
// inside the managed cache layout that the bootstrap Node compatibility
// path promotes to a managed release (verified manifest, release grants,
// write guard). No test acquires or downloads anything.

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// clearToolchainTestEnv isolates the ambient Runner/tool-cache environment
// from a test that drives memberEnv and the toolchain entry.
func clearToolchainTestEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"MAVEN_OPTS", "GOCACHE", "GOENV", "GOTOOLCHAIN", "GOPATH", "GOBIN", "GOTMPDIR",
		"GOWORK", "GO111MODULE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"XDG_STATE_HOME", "NPM_CONFIG_USERCONFIG", "npm_config_userconfig",
		"NPM_CONFIG_PREFIX", "npm_config_prefix", "COREPACK_HOME",
	} {
		t.Setenv(k, "")
	}
	// Unit fixtures do not drive the platform boundary; the sandboxed
	// candidate verification keeps its dedicated real-boundary fixtures.
	useDirectHostProbe(t)
}

// useDirectHostProbe substitutes the direct host probe for the sandboxed
// candidate verification in a non-boundary unit fixture: the fixture's
// fake binaries prove version and compatibility selection without consulting
// local JDK installations. Fixtures with real probes re-arm the sandbox below.
func useDirectHostProbe(t *testing.T) {
	t.Helper()
	oldHomes := discoverHostJDKHomes
	discoverHostJDKHomes = func() []jdkHostHome { return nil }
	t.Cleanup(func() { discoverHostJDKHomes = oldHomes })
	old := toolchainProbeSandbox
	toolchainProbeSandbox = func(ctx context.Context, argv []string, parse func(string) string, probeEnv, baseEnv []string, wt, tmp string, extraWritable []string, sels []execprep.Selection) (version, phase, cause string) {
		if len(argv) == 0 {
			return "", "probe", "empty argv"
		}
		pctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		cmd := exec.CommandContext(pctx, argv[0], argv[1:]...)
		if probeEnv != nil {
			cmd.Env = probeEnv
		}
		setProbeProcessGroup(cmd)
		cmd.Cancel = func() error {
			killProbeGroup(cmd)
			return nil
		}
		cmd.WaitDelay = time.Second
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", "direct probe", oneLine(redactSecrets(probeWaitCause(err, out)))
		}
		return parse(string(out)), "", ""
	}
	t.Cleanup(func() { toolchainProbeSandbox = old })
}

func canonicalFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// useRealSandboxProbe re-arms the production sandboxed candidate probe
// after clearToolchainTestEnv substituted the direct probe: the real-host
// and real-boundary fixtures verify candidates through the actual platform
// boundary.
func useRealSandboxProbe(t *testing.T) {
	t.Helper()
	toolchainProbeSandbox = probeCandidateUnderSandbox
}

// fakeHostBin writes a fake executable that reports the given version.
func fakeHostBin(t *testing.T, dir, name, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	arg := "version"
	if name == "node" {
		arg = "--version"
	}
	script := "#!/bin/sh\nif [ \"$1\" = \"" + arg + "\" ]; then echo " + version + "; fi\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
}

// writeFakeRelease publishes a fixture release directory for spec with a
// manifest and an executable entry binary, as the supply wave would.
func writeFakeRelease(t *testing.T, root string, spec toolenv.Spec, script string) string {
	t.Helper()
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := "go"
	if spec.Tool == toolenv.Node {
		bin = "node"
	}
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// versionProbePrefix is the shell fragment every fixture distribution
// binary starts with: the host and sandbox probes run the family binary
// with --version before anything else, so a promotable fixture must answer
// exactly like the published release it models.
func versionProbePrefix(spec toolenv.Spec) string {
	version := spec.Version
	if spec.Tool == toolenv.Node {
		version = "v" + spec.Version
	}
	arg := "version"
	if spec.Tool == toolenv.Node {
		arg = "--version"
	}
	return "#!/bin/sh\nif [ \"$1\" = \"" + arg + "\" ]; then echo " + version + "; exit 0; fi\n"
}

func fakeRelease(t *testing.T, root string, spec toolenv.Spec) string {
	t.Helper()
	return writeFakeRelease(t, root, spec, versionProbePrefix(spec))
}

// writeFakeReleaseAt publishes a fixture release into an exact release
// directory (the caller already resolved the managed-cache layout), with a
// manifest and an executable entry binary, as the supply wave would.
func writeFakeReleaseAt(t *testing.T, dir string, spec toolenv.Spec, script string) string {
	t.Helper()
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := "go"
	if spec.Tool == toolenv.Node {
		bin = "node"
	}
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), bin), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: spec.Tool, Version: spec.Version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func ensureToolsLayout(t *testing.T, cachePath string) string {
	t.Helper()
	layout := gocache.ToolsLayout(cachePath)
	if err := layout.Ensure(); err != nil {
		t.Fatalf("ensure tools layout: %v", err)
	}
	return layout.Path
}

func unitToolchainTeam(t *testing.T, cachePath string) (*team, string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "claim")
	wt := filepath.Join(dir, "wt")
	tmp := filepath.Join(dir, "tmp", "@checks")
	for _, d := range []string{dir, wt, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &team{dir: dir, cachePath: cachePath}, wt, tmp
}

func emptyHostPath(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "empty-bin")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// promotedReleaseTeam builds a unit team whose PATH resolves the fixture
// release binary inside the managed cache layout, so the shared
// preparation promotes the validated distribution to a managed release
// selection (release grants, write guard) exactly as it does for the
// bootstrap Node (#1023, #1222).
func promotedReleaseTeam(t *testing.T, cachePath, release string, spec toolenv.Spec, script string) (*team, string, string, string) {
	t.Helper()
	writeFakeReleaseAt(t, release, spec, script)
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	t.Setenv("PATH", toolenv.BinDir(release))
	return tk, wt, tmp, release
}

func toolEnvLookup(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

func toolEnvCount(env []string, key string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, key+"=") {
			n++
		}
	}
	return n
}

func TestToolchainDefaultHostCompatible(t *testing.T) {
	cases := []struct {
		name    string
		tool    toolenv.Tool
		bin     string
		version string
		argv    []string
	}{
		{"go-minimum", toolenv.Go, "go", "go version go1.27.4 linux/amd64", []string{"go", "test", "./..."}},
		{"go-newer-patch", toolenv.Go, "go", "go version go1.27.5 linux/amd64", []string{"go", "test", "./..."}},
		{"go-newer-minor", toolenv.Go, "go", "go version go1.28.0 linux/amd64", []string{"go", "test", "./..."}},
		{"node-minimum", toolenv.Node, "node", "v26.13.0", []string{"node", "script.js"}},
		{"node-newer-patch", toolenv.Node, "node", "v26.13.1", []string{"node", "script.js"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			binDir := filepath.Join(t.TempDir(), "bin")
			fakeHostBin(t, binDir, tc.bin, tc.version)
			t.Setenv("PATH", binDir)
			tk, wt, tmp := unitToolchainTeam(t, "")
			launch, add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			// The probed host binary is the launched entry.
			if want, _ := filepath.Abs(filepath.Join(binDir, tc.bin)); launch[0] != want {
				t.Fatalf("launch entry %q, want probed host binary %q", launch[0], want)
			}
			if tc.argv[1:] != nil && fmt.Sprint(launch[1:]) != fmt.Sprint(tc.argv[1:]) {
				t.Fatalf("launch arguments changed: %v", launch)
			}
			if tc.tool == toolenv.Go {
				if v, ok := toolEnvLookup(add, "GOTOOLCHAIN"); !ok || v != "local" {
					t.Fatalf("host go commands must pin GOTOOLCHAIN=local, got %v", add)
				}
			} else if len(add) != 0 {
				t.Fatalf("a compatible host node must leave the environment untouched, got %v", add)
			}
			if _, ok := toolEnvLookup(add, "PATH"); ok {
				t.Fatalf("the host toolchain keeps the host PATH, got %v", add)
			}
		})
	}
}

// TestToolchainNoDeclarationPrefersActualHost pins the #1222 rule: with no
// project declaration, the actual host tool is the choice — no default
// release is required merely because nothing is declared, and no older or
// differently-built host is traded for a download that no longer exists.
func TestToolchainNoDeclarationPrefersActualHost(t *testing.T) {
	cases := []struct {
		name string
		tool toolenv.Tool
		bin  string
		host string
		argv []string
	}{
		{"go-old", toolenv.Go, "go", "go version go1.22.0 linux/amd64", []string{"go", "test"}},
		{"go-prerelease", toolenv.Go, "go", "go version go1.27.5-rc1 linux/amd64", []string{"go", "test"}},
		{"go-next-major", toolenv.Go, "go", "go version go2.0.0 linux/amd64", []string{"go", "test"}},
		{"node-old", toolenv.Node, "node", "v26.12.9", []string{"node", "script.js"}},
		{"node-next-major", toolenv.Node, "node", "v27.0.0", []string{"node", "script.js"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			binDir := filepath.Join(t.TempDir(), "bin")
			fakeHostBin(t, binDir, tc.bin, tc.host)
			t.Setenv("PATH", binDir)
			tk, wt, tmp := unitToolchainTeam(t, "")
			launch, add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			// The probed host binary is the launched entry: the actual host
			// tool serves the command.
			if want, _ := filepath.Abs(filepath.Join(binDir, tc.bin)); launch[0] != want {
				t.Fatalf("launch entry %q, want the actual host binary %q", launch[0], want)
			}
			if tc.tool == toolenv.Go {
				if v, ok := toolEnvLookup(add, "GOTOOLCHAIN"); !ok || v != "local" {
					t.Fatalf("host go must pin GOTOOLCHAIN=local, got %v", add)
				}
			}
		})
	}
}

// TestToolchainMissingHostNamesToolchainPathsRepair pins the host-only
// missing-tool gap (#1222): with no usable host toolchain and no download
// hook behind the command, the refusal is a bounded pre-start failure that
// names the Runner's toolchain_paths configuration and the project's
// declared checks as the repair paths — it never blocks on a cache or
// invents a version.
func TestToolchainMissingHostNamesToolchainPathsRepair(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "") // truly empty: host LookPath sees no Go/Node
	tk, wt, tmp := unitToolchainTeam(t, "")
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	closeFn()
	if err == nil {
		t.Fatal("expected a typed missing-tool gap with no usable host go")
	}
	if !strings.Contains(err.Error(), "toolchain_paths") {
		t.Fatalf("gap must name the Runner toolchain_paths repair path, got %v", err)
	}
	if !strings.Contains(err.Error(), "checks configuration") {
		t.Fatalf("gap must name the project's declared checks configuration, got %v", err)
	}
	// The gap states the command's own family without inventing a release
	// version: nothing was declared and nothing was downloaded.
	if strings.Contains(err.Error(), "1.27.4") || strings.Contains(err.Error(), "26.13.0") {
		t.Fatalf("gap must not invent a default version, got %v", err)
	}
}

// TestToolchainReleaseWriteRefused drives the production prepareToolchain
// entry over a fixture distribution published inside the managed cache
// layout (the bootstrap Node compatibility path): the promoted release
// directory must stay outside the task-writable set, and any writable
// directory covering it or its renameable ancestors refuses the command
// before it starts.
func TestToolchainReleaseWriteRefused(t *testing.T) {
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	setup := func(t *testing.T) (*team, string, string, string, string) {
		t.Helper()
		clearToolchainTestEnv(t)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
		tk, wt, tmp, _ := promotedReleaseTeam(t, cachePath, release, spec, versionProbePrefix(spec))
		return tk, wt, tmp, root, release
	}

	t.Run("whole-shared-cache-writable", func(t *testing.T) {
		tk, wt, tmp, root, _ := setup(t)
		env := []string{"TMPDIR=" + root}
		_, err := tk.prepareToolchain(context.Background(), []string{"node", "server.js"}, wt, tmp, env, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("an accidentally writable shared cache root must be refused, got %v", err)
		}
	})

	t.Run("writable-inside-release", func(t *testing.T) {
		tk, wt, tmp, _, release := setup(t)
		inner := filepath.Join(release, "writable")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}
		env := []string{"TMPDIR=" + tmp, "CV_ARTIFACT_DIR=" + inner}
		_, err := tk.prepareToolchain(context.Background(), []string{"node", "server.js"}, wt, tmp, env, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("a writable path inside the release must be refused, got %v", err)
		}
	})

	t.Run("worktree-covers-tool-directory", func(t *testing.T) {
		tk, _, tmp, root, _ := setup(t)
		// A checkout that covers the tool directory can never source tools
		// from it: the controlled PATH drops cwd-covered directories, so
		// the command is a typed missing-tool gap instead of exposing the
		// task-writable tree as a toolchain.
		_, err := tk.prepareToolchain(context.Background(), []string{"node", "server.js"}, root, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "no usable host node") {
			t.Fatalf("a worktree covering the tool directory must not supply the toolchain, got %v", err)
		}
	})

	t.Run("stage-dir-covers-release", func(t *testing.T) {
		tk, wt, tmp, _, release := setup(t)
		stage := filepath.Join(release, "stage")
		if err := os.MkdirAll(stage, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := tk.prepareToolchain(context.Background(), []string{"node", "server.js"}, wt, tmp, []string{"TMPDIR=" + tmp}, []string{stage}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("a stage dir inside the release must be refused, got %v", err)
		}
	})

	t.Run("normal-private-tmp-accepted", func(t *testing.T) {
		tk, wt, tmp, _, release := setup(t)
		env := []string{"TMPDIR=" + tmp}
		res, err := tk.prepareToolchain(context.Background(), []string{"node", "server.js"}, wt, tmp, env, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		// The promoted release stays a managed-source selection with the
		// release directory granted read-only, and the validated release
		// binary is the launched entry.
		if len(res.Selections) != 1 || res.Selections[0].Release != release || res.Selections[0].Source != execprep.SourceManaged {
			t.Fatalf("promoted fixture release selection = %+v", res.Selections)
		}
		if want := filepath.Join(release, "bin", "node"); len(res.Launch) > 0 && res.Launch[0] != want {
			t.Fatalf("launch entry %q, want the promoted release binary %q", res.Launch[0], want)
		}
	})
}

func TestToolchainProbeContextAndLocalGo(t *testing.T) {
	t.Run("go-probe-pins-local-environment", func(t *testing.T) {
		clearToolchainTestEnv(t)
		binDir := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		script := `#!/bin/sh
if [ "$GOTOOLCHAIN" = "local" ] && [ "$GOENV" = "off" ] && [ "$GOWORK" = "off" ] && [ "$GO111MODULE" = "off" ]; then
  echo "go version go1.27.5 linux/amd64"
else
  echo "go version go0.0.0 linux/amd64"
fi
`
		if err := os.WriteFile(filepath.Join(binDir, "go"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir)
		t.Setenv("GOTOOLCHAIN", "auto")
		t.Setenv("GOENV", "/host/go/env")
		t.Setenv("GOWORK", "/host/go.work")
		t.Setenv("GO111MODULE", "on")
		got := toolchainProbeVersion(context.Background(), filepath.Join(binDir, "go"), "go", toolenv.Go)
		if got != "1.27.5" {
			t.Fatalf("Go probe did not pin a local toolchain environment, got %q", got)
		}
		// Through the entry, the hostile ambient Go environment must not
		// make the compatible host look unusable: the local-probed host is
		// the selection and there is no download behind the command.
		tk, wt, tmp := unitToolchainTeam(t, "")
		launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeFn()
		if want, _ := filepath.Abs(filepath.Join(binDir, "go")); launch[0] != want {
			t.Fatalf("launch entry %q, want the local-probed host %q", launch[0], want)
		}
		if v, _ := toolEnvLookup(add, "GOTOOLCHAIN"); v != "local" {
			t.Fatalf("host go run must still pin GOTOOLCHAIN=local, got %v", add)
		}
	})

	t.Run("probe-honours-caller-context", func(t *testing.T) {
		binDir := filepath.Join(t.TempDir(), "bin")
		if err := os.MkdirAll(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nexec /bin/sleep 3\n"
		path := filepath.Join(binDir, "node")
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		got := toolchainProbeVersion(ctx, path, "node", toolenv.Node)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("probe ignored the caller context deadline: took %s", elapsed)
		}
		if got != "" {
			t.Fatalf("cancelled probe must report no verified version, got %q", got)
		}
	})
}

// fakeHostFamily writes a silent executable beside a fakeHostBin probe
// binary, as a complete host distribution ships gofmt/npm next to go/node.
func fakeHostFamily(t *testing.T, dir, probe, req string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, req), []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = probe
}

// releaseWithEntry adds an extra executable entry to a fake release bin.
func releaseWithEntry(t *testing.T, release, req string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(toolenv.BinDir(release), req), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestToolchainEntryMatchesRequestedCommand pins the regression: the
// launched entry must be the executable the command actually requested.
// gofmt must not become go, npm/npx/corepack must not become node, and
// nodejs launches as the release's node.
func TestToolchainEntryMatchesRequestedCommand(t *testing.T) {
	t.Run("host-compatible-sibling-entry", func(t *testing.T) {
		clearToolchainTestEnv(t)
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "go", "go version go1.27.5 linux/amd64")
		fakeHostFamily(t, binDir, "go", "gofmt")
		t.Setenv("PATH", binDir)
		tk, wt, tmp := unitToolchainTeam(t, "")
		launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"gofmt", "-l", "."}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeFn()
		if want, _ := filepath.Abs(filepath.Join(binDir, "gofmt")); launch[0] != want {
			t.Fatalf("gofmt must launch gofmt, got %q", launch[0])
		}
	})
	t.Run("host-compatible-npm-entry", func(t *testing.T) {
		clearToolchainTestEnv(t)
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "node", "v26.13.1")
		fakeHostFamily(t, binDir, "node", "npm")
		t.Setenv("PATH", binDir)
		tk, wt, tmp := unitToolchainTeam(t, "")
		launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"npm", "install"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeFn()
		if want, _ := filepath.Abs(filepath.Join(binDir, "npm")); launch[0] != want {
			t.Fatalf("npm must launch npm, got %q", launch[0])
		}
	})
	t.Run("host-missing-sibling-states-prerequisite", func(t *testing.T) {
		clearToolchainTestEnv(t)
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "go", "go version go1.27.5 linux/amd64")
		t.Setenv("PATH", binDir)
		tk, wt, tmp := unitToolchainTeam(t, "")
		_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"gofmt", "-l", "."}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		closeFn()
		if err == nil {
			t.Fatal("expected an error when the compatible host has no gofmt beside it")
		}
		if !strings.Contains(err.Error(), "gofmt") || !strings.Contains(err.Error(), "complete host toolchain distribution") {
			t.Fatalf("error must state the concrete prerequisite, got %v", err)
		}
	})
	t.Run("cached-release-entry-is-requested-command", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Go, Version: defaultGoVersion}
		release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
		// A complete fixture distribution: gofmt lives beside go.
		script := versionProbePrefix(spec)
		tk, wt, tmp, _ := promotedReleaseTeam(t, cachePath, release, spec, script)
		if err := os.WriteFile(filepath.Join(toolenv.BinDir(release), "gofmt"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		res, err := tk.prepareToolchain(context.Background(), []string{"gofmt", "-l", "."}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if want := filepath.Join(release, "bin", "gofmt"); res.Launch[0] != want {
			t.Fatalf("gofmt must launch the promoted release gofmt, got %q", res.Launch[0])
		}
	})
	t.Run("cached-release-nodejs-launches-node", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
		release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
		tk, wt, tmp, _ := promotedReleaseTeam(t, cachePath, release, spec, versionProbePrefix(spec))
		res, err := tk.prepareToolchain(context.Background(), []string{"nodejs", "script.js"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if want := filepath.Join(release, "bin", "node"); res.Launch[0] != want {
			t.Fatalf("nodejs must launch the promoted release node, got %q", res.Launch[0])
		}
	})
	t.Run("cached-release-missing-entry-states-prerequisite", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
		release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
		tk, wt, tmp, _ := promotedReleaseTeam(t, cachePath, release, spec, versionProbePrefix(spec))
		// A split distribution without npm: no silent fallback, a concrete
		// prerequisite instead.
		_, err := tk.prepareToolchain(context.Background(), []string{"npm", "install"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil, nil, nil)
		if err == nil {
			t.Fatal("expected an error when the promoted distribution has no npm entry")
		}
		if !strings.Contains(err.Error(), "no executable npm beside it") {
			t.Fatalf("error must state the concrete prerequisite, got %v", err)
		}
	})
}

func TestToolchainUnrelatedAndPathQualifiedUntouched(t *testing.T) {
	clearToolchainTestEnv(t)
	tk, wt, tmp := unitToolchainTeam(t, "")
	for _, argv := range [][]string{
		{"make", "check"}, {"pytest"}, {"cargo", "build"},
		{"./node", "script.js"}, {"/usr/bin/node", "script.js"}, {"/usr/bin/go", "version"},
	} {
		launch, add, closeFn, err := tk.toolchainEnv(context.Background(), argv, wt, tmp, nil, nil)
		closeFn()
		if err != nil || len(add) != 0 {
			t.Fatalf("%v: command must be untouched, got %v, %v", argv, add, err)
		}
		if !slices.Equal(launch, argv) {
			t.Fatalf("%v: launch argv must stay the complete original argv, got %v", argv, launch)
		}
	}
}

// writeProtectRelease toggles read-only bits over a release tree: on
// (dirs 0o555, executables 0o555, other files 0o444) or back to the
// writable defaults (0o755/0o644).
func writeProtectRelease(root string, protect bool) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if protect {
			if mode.IsDir() || mode.Perm()&0o111 != 0 {
				return os.Chmod(p, 0o555)
			}
			return os.Chmod(p, 0o444)
		}
		if mode.IsDir() {
			return os.Chmod(p, 0o755)
		}
		if mode.Perm()&0o111 != 0 {
			return os.Chmod(p, 0o755)
		}
		return os.Chmod(p, 0o644)
	})
}

// fakeReleaseTreeDigest records relative paths, permission bits and content
// hashes so a test can prove task runs never altered the release.
func fakeReleaseTreeDigest(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if fi.IsDir() {
			lines = append(lines, fmt.Sprintf("%s dir %o", rel, fi.Mode().Perm()))
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		lines = append(lines, fmt.Sprintf("%s file %o %x", rel, fi.Mode().Perm(), sum[:]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// TestToolchainChecksPhaseUsesEntry drives the production configured-check
// loop (t.checks -> runCheckEvidence -> runCheckEvidenceWith), the shared
// phase also used by merge-queue verification and formal reviews.
func TestToolchainChecksPhaseUsesEntry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
	// The fixture distribution answers the probe and runs the configured
	// check; PATH resolves it inside the managed cache layout, so the
	// shared preparation promotes it exactly like the bootstrap Node.
	writeFakeReleaseAt(t, release, spec, versionProbePrefix(spec)+"echo check-entry-marker\n")
	t.Setenv("PATH", toolenv.BinDir(release))
	dir := filepath.Join(base, "claim")
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	tk := &team{dir: dir, cachePath: cachePath, sink: &memSink{}}
	tk.job.Project.Checks = [][]string{{"node", "check.js"}}
	tk.models.TimeoutSeconds = 30
	defer tk.releaseCacheLease()
	if err := tk.checks(context.Background(), wt, "queue-verify"); err != nil {
		t.Fatalf("configured check phase failed: %v", err)
	}
	if !strings.Contains(tk.checksDesc, "check-entry-marker") {
		t.Fatalf("checks phase did not run the managed release entry: %q", tk.checksDesc)
	}
}

func TestToolchainCheckEntrySandboxBoundary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	base := sandboxBoundaryTempDir(t)
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	script := versionProbePrefix(spec) + `set -u
release="$1"
root="$2"
echo "home=$HOME"
echo "xdg=$XDG_CONFIG_HOME"
echo "npmrc=${NPM_CONFIG_USERCONFIG:-$HOME/.npmrc}"
echo "tmp=$TMPDIR"
echo "npmcache=${npm_config_cache:-}"
mkdir -p "$XDG_CONFIG_HOME" "$HOME/.cache" 2>/dev/null && echo config_mkdir=ok || echo config_mkdir=denied
touch "$HOME/home-write" 2>/dev/null && echo home_write=ok || echo home_write=denied
touch "$XDG_CONFIG_HOME/config-write" 2>/dev/null && echo config_write=ok || echo config_write=denied
printf 'private\n' > "${NPM_CONFIG_USERCONFIG:-$HOME/.npmrc}" 2>/dev/null && echo npmrc_write=ok || echo npmrc_write=denied
touch "$release/tamper" 2>/dev/null && echo release_write=ok || echo release_write=denied
mv "$release" "$release.moved" 2>/dev/null && echo release_rename=ok || echo release_rename=denied
touch "$root/tamper" 2>/dev/null && echo ancestor_write=ok || echo ancestor_write=denied
mv "$root" "$root.moved" 2>/dev/null && echo ancestor_rename=ok || echo ancestor_rename=denied
touch sandbox-ok 2>/dev/null && echo workdir_write=ok || echo workdir_write=denied
touch "$XDG_CACHE_HOME/dep-cache-probe" 2>/dev/null && echo dep_cache_write=ok || echo dep_cache_write=denied
`
	release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
	writeFakeReleaseAt(t, release, spec, script)
	before := fakeReleaseTreeDigest(t, release)
	// PATH resolves the fixture distribution inside the managed cache
	// layout: the promoted release selection carries the read-only release
	// grant the boundary test proves.
	t.Setenv("PATH", toolchainPath(toolenv.BinDir(release), "/usr/bin:/bin"))
	teamDir := filepath.Join(base, "claim")
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	tk := &team{dir: teamDir, cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	// Hostile ambient config values must not escape the task-private tree.
	t.Setenv("HOME", "/host/home")
	t.Setenv("TMPDIR", "/host/tmp")
	t.Setenv("XDG_CONFIG_HOME", "/host/config")
	t.Setenv("XDG_CACHE_HOME", "/host/cache")
	t.Setenv("NPM_CONFIG_USERCONFIG", "/host/npmrc")
	t.Setenv("npm_config_userconfig", "/host/npmrc2")
	t.Setenv("COREPACK_HOME", "/host/corepack")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := tk.runCheckEvidence(ctx, []string{"node", release, root}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("sandboxed check failed: %v\n%s", err, out)
	}
	text := out
	privateTmp := filepath.Join(teamDir, "tmp", "@checks")
	privateHome := filepath.Join(teamDir, "home", "@checks")
	// On Linux the boundary pins the managed home at the short box alias,
	// so the environment the boxed command sees spells HOME-derived values
	// with it; elsewhere the host spelling is the only spelling. The file
	// assertions below always read the host backing directory.
	wantHome := privateHome
	if runtime.GOOS == "linux" {
		wantHome = "/home/checks"
	}
	for _, want := range []string{
		"home=" + wantHome,
		"xdg=" + filepath.Join(wantHome, ".config"),
		"npmrc=" + filepath.Join(wantHome, ".npmrc"),
		"tmp=" + privateTmp,
		"npmcache=\n",
		"config_mkdir=ok",
		"home_write=ok",
		"config_write=ok",
		"npmrc_write=ok",
		"release_write=denied",
		"release_rename=denied",
		"ancestor_write=denied",
		"ancestor_rename=denied",
		"workdir_write=ok",
		"dep_cache_write=ok",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("expected %q in sandbox output, got:\n%s", want, text)
		}
	}
	if after := fakeReleaseTreeDigest(t, release); after != before {
		t.Fatalf("release tree changed during task run:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if _, err := os.Lstat(release + ".moved"); !os.IsNotExist(err) {
		t.Fatalf("release must not be renamed: lstat err=%v", err)
	}
	if _, err := os.Lstat(root + ".moved"); !os.IsNotExist(err) {
		t.Fatalf("shared cache root must not be renamed: lstat err=%v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "tamper")); !os.IsNotExist(err) {
		t.Fatalf("shared cache root accepted a write: lstat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(privateHome, "home-write")); err != nil {
		t.Fatalf("private HOME write missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(privateHome, ".cache", "dep-cache-probe")); err != nil {
		t.Fatalf("private dependency cache write missing: %v", err)
	}
}

func TestToolchainTwoProjectsShareReleaseWithPrivateConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	script := versionProbePrefix(spec) + `set -u
marker="$1"
echo "version=fake-26.13.0"
echo "marker=$marker"
echo "home=$HOME"
echo "userconfig=$NPM_CONFIG_USERCONFIG"
echo "xdg=$XDG_CONFIG_HOME"
mkdir -p "$XDG_CONFIG_HOME" 2>/dev/null
printf '%s' "$marker" > "$HOME/state.txt"
printf 'marker=%s\n' "$marker" > "${NPM_CONFIG_USERCONFIG:-$HOME/.npmrc}"
printf '%s' "$marker" > "$XDG_CONFIG_HOME/project-state.txt"
`
	release := filepath.Join(root, "toolchain", string(spec.Tool), runtime.GOOS+"-"+runtime.GOARCH, spec.Version)
	writeFakeReleaseAt(t, release, spec, script)
	before := fakeReleaseTreeDigest(t, release)
	// PATH resolves the fixture distribution inside the managed cache
	// layout; the promoted release keeps the shared-release-immutability
	// and per-project private HOME assertions meaningful.
	t.Setenv("PATH", toolchainPath(toolenv.BinDir(release), "/usr/bin:/bin"))
	t.Setenv("HOME", "/host/home")
	t.Setenv("XDG_CONFIG_HOME", "/host/config")
	t.Setenv("NPM_CONFIG_USERCONFIG", "/host/npmrc")
	t.Setenv("npm_config_userconfig", "/host/npmrc2")

	runProject := func(name, marker string) (string, string) {
		dir := filepath.Join(base, "project-"+name)
		wt := filepath.Join(base, "wt-"+name)
		if err := os.MkdirAll(wt, 0o700); err != nil {
			t.Fatal(err)
		}
		tk := &team{dir: dir, cachePath: cachePath, sink: &memSink{}}
		defer tk.releaseCacheLease()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := tk.runCheckEvidence(ctx, []string{"node", marker}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
		if err != nil {
			t.Fatalf("project %s check failed: %v\n%s", name, err, out)
		}
		// The @checks member home backs each sandbox at its own host path;
		// on Linux the boundary displays it under the same short box alias
		// in every independent sandbox, so the precise spellings below are
		// platform-aware while the marker files are always verified in the
		// host backing directory.
		hostHome := filepath.Join(dir, "home", "@checks")
		wantHome := hostHome
		if runtime.GOOS == "linux" {
			wantHome = "/home/checks"
		}
		home, ok := toolEnvLookupFromOutput(out, "home=")
		if !ok {
			t.Fatalf("project %s output missing home:\n%s", name, out)
		}
		if home != wantHome {
			t.Fatalf("project %s displayed HOME = %q, want %q", name, home, wantHome)
		}
		userconfig, ok := toolEnvLookupFromOutput(out, "userconfig=")
		if !ok {
			t.Fatalf("project %s output missing userconfig:\n%s", name, out)
		}
		if userconfig != filepath.Join(wantHome, ".npmrc") {
			t.Fatalf("project %s displayed user config = %q, want %q", name, userconfig, filepath.Join(wantHome, ".npmrc"))
		}
		xdg, _ := toolEnvLookupFromOutput(out, "xdg=")
		if xdg != filepath.Join(wantHome, ".config") {
			t.Fatalf("project %s displayed XDG config = %q, want %q", name, xdg, filepath.Join(wantHome, ".config"))
		}
		if got, _ := os.ReadFile(filepath.Join(hostHome, "state.txt")); string(got) != marker {
			t.Fatalf("project %s HOME state=%q, want %q", name, got, marker)
		}
		if got, _ := os.ReadFile(filepath.Join(hostHome, ".npmrc")); string(got) != "marker="+marker+"\n" {
			t.Fatalf("project %s user config=%q, want marker %s", name, got, marker)
		}
		if got, _ := os.ReadFile(filepath.Join(hostHome, ".config", "project-state.txt")); string(got) != marker {
			t.Fatalf("project %s XDG config=%q, want marker %s", name, got, marker)
		}
		return hostHome, filepath.Join(hostHome, ".npmrc")
	}

	homeA, cfgA := runProject("a", "project-a")
	homeB, cfgB := runProject("b", "project-b")
	homeC, cfgC := runProject("c", "project-c")
	// Three independent sandboxes may display the same box alias, but the
	// backing HOME directories and npmrc files must be disjoint host paths.
	if homeA == homeB || homeA == homeC || homeB == homeC {
		t.Fatalf("projects must not share a HOME backing directory: %q %q %q", homeA, homeB, homeC)
	}
	if cfgA == cfgB || cfgA == cfgC || cfgB == cfgC {
		t.Fatalf("projects must not share a user config backing file: %q %q %q", cfgA, cfgB, cfgC)
	}
	if after := fakeReleaseTreeDigest(t, release); after != before {
		t.Fatalf("shared release changed across projects:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func toolEnvLookupFromOutput(out, prefix string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), prefix); ok {
			return v, true
		}
	}
	return "", false
}
