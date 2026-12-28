package team

// Toolchain execution entry tests (#1019 wave 2). Unit tests use an
// overridden provisionAcquire seam to publish fixture releases without
// network access. The two real provision tests are gated behind
// CV_TOOLENTRY_REAL_PROVISION=1 because they download official Go and
// Node.js distributions; both drive the real project-check entry
// (runCheckEvidence -> sandboxCommand) and are recorded separately:
//   - TestToolchainRealProvisionDefault: default config (no version env),
//     empty PATH, Go 1.27.4 build/run plus Node.js 26.13.0 script/npm install.
//   - TestToolchainRealProvisionExplicitVersions: explicit Node.js 22.14.0 and
//     26.13.0 coexist/reuse with two projects sharing one release, plus an
//     explicit Go 1.27.4 run.

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// clearToolchainTestEnv isolates the ambient Runner/tool-cache environment
// from a test that drives memberEnv and the toolchain entry.
func clearToolchainTestEnv(t *testing.T) {
	t.Helper()
	for _, spec := range gocache.ToolCacheSpecs {
		t.Setenv(spec.Env, "")
	}
	for _, k := range []string{
		"MAVEN_OPTS", "GOCACHE", "GOENV", "GOTOOLCHAIN", "GOPATH", "GOBIN", "GOTMPDIR",
		"GOWORK", "GO111MODULE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME",
		"XDG_STATE_HOME", "NPM_CONFIG_USERCONFIG", "npm_config_userconfig",
		"NPM_CONFIG_PREFIX", "npm_config_prefix", "COREPACK_HOME",
		ToolEnvGoVersion, ToolEnvNodeVersion,
	} {
		t.Setenv(k, "")
	}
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

func fakeRelease(t *testing.T, root string, spec toolenv.Spec) string {
	t.Helper()
	return writeFakeRelease(t, root, spec, "#!/bin/sh\n")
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

func stubProvision(t *testing.T, fn func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error)) {
	t.Helper()
	saved := provisionAcquire
	provisionAcquire = fn
	t.Cleanup(func() { provisionAcquire = saved })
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

func TestToolchainFamilies(t *testing.T) {
	goExeWant := []toolenv.Tool(nil)
	if runtime.GOOS == "windows" {
		goExeWant = []toolenv.Tool{toolenv.Go}
	}
	cases := []struct {
		argv []string
		want []toolenv.Tool
	}{
		{[]string{"go", "test", "./..."}, []toolenv.Tool{toolenv.Go}},
		{[]string{"gofmt", "-l", "."}, []toolenv.Tool{toolenv.Go}},
		{[]string{"node", "script.js"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"nodejs", "script.js"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"npm", "install"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"npx", "vitest"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"corepack", "enable"}, []toolenv.Tool{toolenv.Node}},
		{[]string{"make", "check"}, nil},
		{[]string{"sh", "-c", "go test"}, nil}, // only the explicit argv entry counts
		{[]string{"go.exe", "version"}, goExeWant},
		{[]string{"./node", "script.js"}, nil}, // path-qualified: PATH cannot replace it
		{[]string{"/usr/bin/node", "script.js"}, nil},
		{[]string{"bin/go", "test"}, nil},
		{[]string{`C:\tools\node.exe`, "script.js"}, nil},
		{[]string{"C:node.exe", "script.js"}, nil},
		{nil, nil},
	}
	for _, tc := range cases {
		got := toolchainFamilies(tc.argv)
		if len(got) != len(tc.want) {
			t.Fatalf("toolchainFamilies(%v) = %v, want %v", tc.argv, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("toolchainFamilies(%v) = %v, want %v", tc.argv, got, tc.want)
			}
		}
	}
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
			acquired := false
			stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				acquired = true
				return nil, errors.New("must not provision when a compatible host toolchain exists")
			})
			tk, wt, tmp := unitToolchainTeam(t, "")
			add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			if acquired {
				t.Fatal("a compatible host toolchain must never trigger provisioning")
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

func TestToolchainDefaultHostIncompatibleProvisionsDefaults(t *testing.T) {
	cases := []struct {
		name       string
		tool       toolenv.Tool
		bin        string
		host       string
		argv       []string
		wantSpec   toolenv.Spec
		wantGoTool bool
	}{
		{"go-old", toolenv.Go, "go", "go version go1.22.0 linux/amd64", []string{"go", "test"}, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}, true},
		{"go-prerelease", toolenv.Go, "go", "go version go1.27.5-rc1 linux/amd64", []string{"go", "test"}, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}, true},
		{"go-next-major", toolenv.Go, "go", "go version go2.0.0 linux/amd64", []string{"go", "test"}, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}, true},
		{"node-old", toolenv.Node, "node", "v26.12.9", []string{"node", "script.js"}, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, false},
		{"node-next-major", toolenv.Node, "node", "v27.0.0", []string{"node", "script.js"}, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			binDir := filepath.Join(t.TempDir(), "bin")
			fakeHostBin(t, binDir, tc.bin, tc.host)
			t.Setenv("PATH", binDir)
			base := t.TempDir()
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			release := fakeRelease(t, root, tc.wantSpec)
			acquired := 0
			stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				acquired++
				if spec != tc.wantSpec {
					t.Fatalf("Acquire spec = %+v, want %+v", spec, tc.wantSpec)
				}
				if layout.Path != root || !layout.Managed {
					t.Fatalf("Acquire layout = %+v, want managed root %s", layout, root)
				}
				return &provision.Installation{Dir: release}, nil
			})
			tk, wt, tmp := unitToolchainTeam(t, cachePath)
			defer tk.releaseCacheLease()
			add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			if acquired != 1 {
				t.Fatalf("Acquire called %d times, want 1", acquired)
			}
			path, ok := toolEnvLookup(add, "PATH")
			if !ok || !strings.HasPrefix(path, filepath.Join(release, "bin")+string(os.PathListSeparator)) {
				t.Fatalf("the provisioned release must lead PATH, got %q (%v)", path, add)
			}
			if tc.wantGoTool {
				if v, ok := toolEnvLookup(add, "GOTOOLCHAIN"); !ok || v != "local" {
					t.Fatalf("provisioned go must pin GOTOOLCHAIN=local, got %v", add)
				}
			}
		})
	}
}

func TestToolchainEmptyPathPreparesDefaults(t *testing.T) {
	for _, tc := range []struct {
		name     string
		tool     toolenv.Tool
		argv     []string
		wantSpec toolenv.Spec
	}{
		{"go", toolenv.Go, []string{"go", "test"}, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}},
		{"node", toolenv.Node, []string{"node", "script.js"}, toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearToolchainTestEnv(t)
			t.Setenv("PATH", "") // truly empty: host LookPath sees no Go/Node
			base := t.TempDir()
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			release := fakeRelease(t, root, tc.wantSpec)
			stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
				if spec != tc.wantSpec {
					t.Fatalf("Acquire spec = %+v, want %+v", spec, tc.wantSpec)
				}
				return &provision.Installation{Dir: release}, nil
			})
			tk, wt, tmp := unitToolchainTeam(t, cachePath)
			defer tk.releaseCacheLease()
			add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			path, ok := toolEnvLookup(add, "PATH")
			if !ok || !strings.HasPrefix(path, filepath.Join(release, "bin")) {
				t.Fatalf("release bin must lead PATH, got %q", path)
			}
			// Empty PATH keeps fixed system entries after the managed bin
			// so a minimal Go build still finds system tools.
			if runtime.GOOS != "windows" && !strings.HasSuffix(path, string(os.PathListSeparator)+"/usr/bin:/bin") {
				t.Fatalf("empty PATH fallback lost fixed system entries: %q", path)
			}
			if home, ok := toolEnvLookup(add, "HOME"); !ok || !strings.HasPrefix(home, filepath.Join(tk.dir, "tmp", "@checks")+string(filepath.Separator)) {
				t.Fatalf("managed run needs a task-private HOME under the member tmp, got %q", home)
			}
		})
	}
}

func TestToolchainExplicitVersionExactMatch(t *testing.T) {
	t.Run("accepts-exact-host", func(t *testing.T) {
		clearToolchainTestEnv(t)
		binDir := filepath.Join(t.TempDir(), "bin")
		fakeHostBin(t, binDir, "go", "go version go1.27.5 linux/amd64")
		fakeHostBin(t, binDir, "node", "v26.13.1")
		t.Setenv("PATH", binDir)
		t.Setenv(ToolEnvGoVersion, "go1.27.5")
		t.Setenv(ToolEnvNodeVersion, "v26.13.1")
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("exact matching host must be reused")
		})
		tk, wt, tmp := unitToolchainTeam(t, "")
		if _, closeGo, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, nil); err != nil {
			t.Fatal(err)
		} else {
			closeGo()
		}
		if add, closeNode, err := tk.toolchainEnv(context.Background(), []string{"node", "x.js"}, wt, tmp, nil); err != nil {
			t.Fatal(err)
		} else {
			closeNode()
			if len(add) != 0 {
				t.Fatalf("exact host node must leave env untouched, got %v", add)
			}
		}
		if acquired {
			t.Fatal("exact matching host versions must not provision")
		}
	})

	t.Run("provisions-exact-request", func(t *testing.T) {
		cases := []struct {
			name     string
			tool     toolenv.Tool
			bin      string
			host     string
			envVal   string
			argv     []string
			wantSpec toolenv.Spec
		}{
			{"go-explicit-older", toolenv.Go, "go", "go version go1.27.5 linux/amd64", "1.27.4", []string{"go", "test"}, toolenv.Spec{Tool: toolenv.Go, Version: "1.27.4"}},
			{"node-explicit-older", toolenv.Node, "node", "v26.13.1", "22.14.0", []string{"node", "script.js"}, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}},
			{"node-explicit-v-prefix", toolenv.Node, "node", "v26.13.1", "v22.14.0", []string{"node", "script.js"}, toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearToolchainTestEnv(t)
				binDir := filepath.Join(t.TempDir(), "bin")
				fakeHostBin(t, binDir, tc.bin, tc.host)
				t.Setenv("PATH", binDir)
				if tc.tool == toolenv.Go {
					t.Setenv(ToolEnvGoVersion, tc.envVal)
				} else {
					t.Setenv(ToolEnvNodeVersion, tc.envVal)
				}
				base := t.TempDir()
				cachePath := filepath.Join(base, "go-build")
				root := ensureToolsLayout(t, cachePath)
				release := fakeRelease(t, root, tc.wantSpec)
				stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
					if spec != tc.wantSpec {
						t.Fatalf("Acquire spec = %+v, want %+v", spec, tc.wantSpec)
					}
					return &provision.Installation{Dir: release}, nil
				})
				tk, wt, tmp := unitToolchainTeam(t, cachePath)
				defer tk.releaseCacheLease()
				add, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp})
				if err != nil {
					t.Fatal(err)
				}
				defer closeFn()
				if path, _ := toolEnvLookup(add, "PATH"); !strings.HasPrefix(path, filepath.Join(release, "bin")) {
					t.Fatalf("provisioned release must lead PATH, got %q", path)
				}
			})
		}
	})
}

func TestToolchainExplicitInvalidVersionFailsBeforeDownload(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	acquired := false
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("must not acquire an invalid version")
	})
	tk, wt, tmp := unitToolchainTeam(t, filepath.Join(t.TempDir(), "go-build"))
	for _, tc := range []struct {
		tool  toolenv.Tool
		value string
		argv0 string
	}{
		{toolenv.Go, "../bad", "go"},
		{toolenv.Node, "22.14.0/evil", "node"},
	} {
		if tc.tool == toolenv.Go {
			t.Setenv(ToolEnvGoVersion, tc.value)
			t.Setenv(ToolEnvNodeVersion, "")
		} else {
			t.Setenv(ToolEnvGoVersion, "")
			t.Setenv(ToolEnvNodeVersion, tc.value)
		}
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{tc.argv0, "x"}, wt, tmp, nil)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "not a usable release version") {
			t.Fatalf("%s %q: expected invalid-version error, got %v", tc.tool, tc.value, err)
		}
	}
	if acquired {
		t.Fatal("an invalid configured version must not start a download")
	}
}

func TestToolchainNoManagedCacheFails(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	acquired := false
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("must not provision without a managed tool cache")
	})
	tk, wt, tmp := unitToolchainTeam(t, "")
	_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, nil)
	closeFn()
	if err == nil {
		t.Fatal("expected an error when no managed tool cache is configured")
	}
	if !strings.Contains(err.Error(), "managed tool cache") || !strings.Contains(err.Error(), "go_build_cache") {
		t.Fatalf("error must state the missing prerequisite, got %v", err)
	}
	if acquired {
		t.Fatal("no download may start without a validated managed tool cache")
	}
}

func TestToolchainCacheRefusedBeforeDownload(t *testing.T) {
	t.Run("overlaps-repo", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		base := t.TempDir()
		repo := base
		cachePath := filepath.Join(base, "go-build")
		root := gocache.ToolCacheRoot(cachePath)
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("must not download when the tool cache overlaps the repo")
		})
		dir := filepath.Join(base, "claim")
		wt := filepath.Join(base, "work")
		tmp := filepath.Join(dir, "tmp", "@checks")
		for _, d := range []string{dir, wt, tmp} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		tk := &team{dir: dir, repo: repo, cachePath: cachePath}
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, []string{"TMPDIR=" + tmp})
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "managed tool cache") {
			t.Fatalf("overlapping tool cache must be refused, got %v", err)
		}
		if acquired {
			t.Fatal("Acquire must not run for an overlapping cache")
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("an overlapping cache root must not be created, lstat err=%v", err)
		}
	})

	t.Run("foreign-unmarked-cache", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := gocache.ToolCacheRoot(cachePath)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "foreign.txt"), []byte("not ours\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("must not download into a foreign tool cache")
		})
		tk, wt, tmp := unitToolchainTeam(t, cachePath)
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, []string{"TMPDIR=" + tmp})
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "managed tool cache") {
			t.Fatalf("foreign tool cache must be refused, got %v", err)
		}
		if acquired {
			t.Fatal("Acquire must not run for a foreign cache")
		}
		if _, err := os.Lstat(filepath.Join(root, "toolchain")); !os.IsNotExist(err) {
			t.Fatalf("a foreign cache must not gain toolchain content, lstat err=%v", err)
		}
	})
}

func TestToolchainReleaseWriteRefused(t *testing.T) {
	setup := func(t *testing.T) (*team, string, string, string, string) {
		t.Helper()
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		t.Setenv(ToolEnvNodeVersion, "22.14.0")
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
		release := fakeRelease(t, root, spec)
		stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
			if got != spec {
				t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
			}
			return &provision.Installation{Dir: release}, nil
		})
		tk, wt, tmp := unitToolchainTeam(t, cachePath)
		t.Cleanup(tk.releaseCacheLease)
		return tk, wt, tmp, root, release
	}

	t.Run("whole-shared-cache-writable", func(t *testing.T) {
		tk, wt, tmp, root, _ := setup(t)
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("must refuse before download when the cache root is writable")
		})
		env := []string{"TMPDIR=" + root}
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, wt, tmp, env)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("an accidentally writable shared cache root must be refused, got %v", err)
		}
		if acquired {
			t.Fatal("writable cache root must be refused before Acquire/download")
		}
	})

	t.Run("writable-inside-release", func(t *testing.T) {
		tk, wt, tmp, _, release := setup(t)
		inner := filepath.Join(release, "writable")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}
		env := []string{"TMPDIR=" + tmp, "npm_config_cache=" + inner}
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, wt, tmp, env)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("a writable path inside the release must be refused, got %v", err)
		}
	})

	t.Run("worktree-covers-release", func(t *testing.T) {
		tk, _, tmp, root, _ := setup(t)
		// The checkout working directory itself covers the release ancestor.
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, root, tmp, []string{"TMPDIR=" + tmp})
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("a worktree covering the release must be refused, got %v", err)
		}
	})

	t.Run("post-acquire-real-dir-refused", func(t *testing.T) {
		tk, _, tmp, _, _ := setup(t)
		base := t.TempDir()
		altRoot := ensureToolsLayout(t, filepath.Join(base, "go-build"))
		spec := toolenv.Spec{Tool: toolenv.Node, Version: "22.14.0"}
		altRelease := fakeRelease(t, altRoot, spec)
		acquired := 0
		stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
			acquired++
			return &provision.Installation{Dir: altRelease}, nil
		})
		// wt is altRoot, which is a renameable ancestor of the Dir Acquire
		// actually returned; only the post-Acquire real-Dir guard catches it.
		_, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, altRoot, tmp, []string{"TMPDIR=" + tmp})
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
			t.Fatalf("the real Acquire Dir covered by wt must be refused, got %v", err)
		}
		if acquired != 1 {
			t.Fatalf("expected Acquire to run once before the real-Dir guard, got %d", acquired)
		}
	})

	t.Run("normal-private-tmp-accepted", func(t *testing.T) {
		tk, wt, tmp, _, release := setup(t)
		env := []string{"TMPDIR=" + tmp}
		add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, wt, tmp, env)
		if err != nil {
			closeFn()
			t.Fatal(err)
		}
		defer closeFn()
		path, _ := toolEnvLookup(add, "PATH")
		if !strings.HasPrefix(path, filepath.Join(release, "bin")) {
			t.Fatalf("release bin must lead PATH, got %q", path)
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
		// make a compatible host look incompatible (which would provision).
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("must reuse the local-probed host")
		})
		tk, wt, tmp := unitToolchainTeam(t, "")
		add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"go", "test"}, wt, tmp, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeFn()
		if acquired {
			t.Fatal("host Go 1.27.5 must be reused once probed with the local toolchain environment")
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

func TestToolchainPrivateEnvOverridesAmbientConfig(t *testing.T) {
	for _, tool := range []toolenv.Tool{toolenv.Go, toolenv.Node} {
		t.Run(string(tool), func(t *testing.T) {
			clearToolchainTestEnv(t)
			t.Setenv("PATH", emptyHostPath(t))
			base := t.TempDir()
			cachePath := filepath.Join(base, "go-build")
			root := ensureToolsLayout(t, cachePath)
			version := defaultGoVersion
			if tool == toolenv.Node {
				version = defaultNodeVersion
			}
			spec := toolenv.Spec{Tool: tool, Version: version}
			release := fakeRelease(t, root, spec)
			stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
				return &provision.Installation{Dir: release}, nil
			})
			tk, wt, tmp := unitToolchainTeam(t, cachePath)
			defer tk.releaseCacheLease()
			sharedDirs := []string{
				filepath.Join(base, "shared", "go-mod"),
				filepath.Join(base, "shared", "npm"),
				filepath.Join(base, "shared", "go-build"),
			}
			for _, d := range sharedDirs {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			env := []string{
				"TMPDIR=" + tmp,
				"GOMODCACHE=" + sharedDirs[0],
				"npm_config_cache=" + sharedDirs[1],
				"GOCACHE=" + sharedDirs[2],
			}
			argv := []string{"go", "test"}
			if tool == toolenv.Node {
				argv = []string{"node", "script.js"}
			}
			add, closeFn, err := tk.toolchainEnv(context.Background(), argv, wt, tmp, env)
			if err != nil {
				t.Fatal(err)
			}
			defer closeFn()
			home, ok := toolEnvLookup(add, "HOME")
			if !ok || !strings.HasPrefix(home, tmp+string(filepath.Separator)) {
				t.Fatalf("HOME is not task-private under tmp: %q", home)
			}
			if fi, err := os.Stat(home); err != nil || !fi.IsDir() {
				t.Fatalf("private HOME must exist: %v", err)
			}
			for _, key := range []string{"TMPDIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
				if v, ok := toolEnvLookup(add, key); !ok || v == "" {
					t.Fatalf("%s missing from managed additions: %v", key, add)
				}
			}
			for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
				v, _ := toolEnvLookup(add, key)
				if !strings.HasPrefix(v, home+string(filepath.Separator)) {
					t.Fatalf("%s=%q escapes private HOME %q", key, v, home)
				}
			}
			if v, _ := toolEnvLookup(add, "TMPDIR"); v != tmp {
				t.Fatalf("TMPDIR=%q, want task tmp %q", v, tmp)
			}
			if tool == toolenv.Go {
				for _, key := range []string{"GOENV", "GOPATH", "GOBIN"} {
					v, ok := toolEnvLookup(add, key)
					if !ok || !strings.HasPrefix(v, home+string(filepath.Separator)) {
						t.Fatalf("%s=%q escapes private HOME %q", key, v, home)
					}
				}
				if v, _ := toolEnvLookup(add, "GOTMPDIR"); v != tmp {
					t.Fatalf("GOTMPDIR=%q, want task tmp %q", v, tmp)
				}
			} else {
				for _, key := range []string{"NPM_CONFIG_USERCONFIG", "npm_config_userconfig", "NPM_CONFIG_PREFIX", "npm_config_prefix", "COREPACK_HOME"} {
					v, ok := toolEnvLookup(add, key)
					if !ok || !strings.HasPrefix(v, home+string(filepath.Separator)) {
						t.Fatalf("%s=%q escapes private HOME %q", key, v, home)
					}
				}
			}
			// Existing dependency cache variables are not overridden by the
			// additions; ambient hostile config values are stripped.
			hostile := []string{
				"HOME=/host/home",
				"PATH=/host/bin",
				"TMPDIR=/host/tmp",
				"XDG_CONFIG_HOME=/host/config",
				"XDG_CACHE_HOME=/host/cache",
				"XDG_DATA_HOME=/host/data",
				"XDG_STATE_HOME=/host/state",
				"GOENV=/host/go/env",
				"GOTOOLCHAIN=auto",
				"GOPATH=/host/gopath",
				"GOBIN=/host/gobin",
				"GOTMPDIR=/host/gotmp",
				"NPM_CONFIG_USERCONFIG=/host/npmrc",
				"npm_config_userconfig=/host/npmrc2",
				"NPM_CONFIG_PREFIX=/host/prefix",
				"npm_config_prefix=/host/prefix2",
				"COREPACK_HOME=/host/corepack",
			}
			composed := append(overrideEnv(hostile, add), append(overrideEnv(env, add), add...)...)
			for _, kv := range add {
				k, _, _ := strings.Cut(kv, "=")
				if n := toolEnvCount(composed, k); n != 1 {
					t.Fatalf("%s appears %d times in composed env, want 1", k, n)
				}
				if got, _ := toolEnvLookup(composed, k); got != strings.TrimPrefix(kv, k+"=") {
					t.Fatalf("%s resolved to %q, want addition %q", k, got, kv)
				}
			}
			for key, want := range map[string]string{
				"GOMODCACHE":       sharedDirs[0],
				"npm_config_cache": sharedDirs[1],
				"GOCACHE":          sharedDirs[2],
			} {
				if got, ok := toolEnvLookup(composed, key); !ok || got != want {
					t.Fatalf("dependency cache %s=%q, want preserved %q", key, got, want)
				}
			}
			for _, w := range writableDirs(composed) {
				if containsPath(w, release) || containsPath(release, w) {
					t.Fatalf("writable %s covers managed release %s", w, release)
				}
			}
		})
	}
}

func TestToolchainUnrelatedAndPathQualifiedUntouched(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv(ToolEnvGoVersion, "1.27.4")
	t.Setenv(ToolEnvNodeVersion, "22.14.0")
	acquired := false
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("unrelated or path-qualified commands must never provision")
	})
	tk, wt, tmp := unitToolchainTeam(t, "")
	for _, argv := range [][]string{
		{"make", "check"}, {"pytest"}, {"cargo", "build"},
		{"./node", "script.js"}, {"/usr/bin/node", "script.js"}, {"/usr/bin/go", "version"},
	} {
		add, closeFn, err := tk.toolchainEnv(context.Background(), argv, wt, tmp, nil)
		closeFn()
		if err != nil || len(add) != 0 {
			t.Fatalf("%v: command must be untouched, got %v, %v", argv, add, err)
		}
	}
	if acquired {
		t.Fatal("unrelated/path-qualified commands must not trigger provisioning")
	}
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
	t.Setenv("PATH", "")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	release := writeFakeRelease(t, root, spec, "#!/bin/sh\necho check-entry-marker\n")
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
		if got != spec {
			t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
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
	t.Setenv("PATH", "") // empty PATH: entry resolution sees no host Go/Node
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	script := `#!/bin/sh
set -u
release="$1"
root="$2"
echo "home=$HOME"
echo "xdg=$XDG_CONFIG_HOME"
echo "npmrc=$NPM_CONFIG_USERCONFIG"
echo "tmp=$TMPDIR"
echo "npmcache=$npm_config_cache"
mkdir -p "$XDG_CONFIG_HOME" "$HOME/.cache" 2>/dev/null && echo config_mkdir=ok || echo config_mkdir=denied
touch "$HOME/home-write" 2>/dev/null && echo home_write=ok || echo home_write=denied
touch "$XDG_CONFIG_HOME/config-write" 2>/dev/null && echo config_write=ok || echo config_write=denied
printf 'private\n' > "$NPM_CONFIG_USERCONFIG" 2>/dev/null && echo npmrc_write=ok || echo npmrc_write=denied
touch "$release/tamper" 2>/dev/null && echo release_write=ok || echo release_write=denied
mv "$release" "$release.moved" 2>/dev/null && echo release_rename=ok || echo release_rename=denied
touch "$root/tamper" 2>/dev/null && echo ancestor_write=ok || echo ancestor_write=denied
mv "$root" "$root.moved" 2>/dev/null && echo ancestor_rename=ok || echo ancestor_rename=denied
touch sandbox-ok 2>/dev/null && echo workdir_write=ok || echo workdir_write=denied
touch "$npm_config_cache/dep-cache-probe" 2>/dev/null && echo dep_cache_write=ok || echo dep_cache_write=denied
`
	release := writeFakeRelease(t, root, spec, script)
	before := fakeReleaseTreeDigest(t, release)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
		if got != spec {
			t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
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
	privateHome := filepath.Join(privateTmp, "home")
	for _, want := range []string{
		"home=" + privateHome,
		"xdg=" + filepath.Join(privateHome, ".config"),
		"npmrc=" + filepath.Join(privateHome, ".npmrc"),
		"tmp=" + privateTmp,
		"npmcache=" + filepath.Join(root, "npm"),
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
	if _, err := os.Stat(filepath.Join(privateHome, "home-write")); err != nil {
		t.Fatalf("private HOME write missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "npm", "dep-cache-probe")); err != nil {
		t.Fatalf("shared dependency cache write missing: %v", err)
	}
}

func TestToolchainTwoProjectsShareReleaseWithPrivateConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	spec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	script := `#!/bin/sh
set -u
marker="$1"
echo "version=fake-26.13.0"
echo "marker=$marker"
echo "home=$HOME"
echo "userconfig=$NPM_CONFIG_USERCONFIG"
echo "xdg=$XDG_CONFIG_HOME"
mkdir -p "$XDG_CONFIG_HOME" 2>/dev/null
printf '%s' "$marker" > "$HOME/state.txt"
printf 'marker=%s\n' "$marker" > "$NPM_CONFIG_USERCONFIG"
printf '%s' "$marker" > "$XDG_CONFIG_HOME/project-state.txt"
`
	release := writeFakeRelease(t, root, spec, script)
	before := fakeReleaseTreeDigest(t, release)
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, got toolenv.Spec) (*provision.Installation, error) {
		if got != spec {
			t.Fatalf("Acquire spec = %+v, want %+v", got, spec)
		}
		return &provision.Installation{Dir: release}, nil
	})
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
		home, ok := toolEnvLookupFromOutput(out, "home=")
		if !ok {
			t.Fatalf("project %s output missing home:\n%s", name, out)
		}
		userconfig, ok := toolEnvLookupFromOutput(out, "userconfig=")
		if !ok {
			t.Fatalf("project %s output missing userconfig:\n%s", name, out)
		}
		if got, _ := os.ReadFile(filepath.Join(home, "state.txt")); string(got) != marker {
			t.Fatalf("project %s HOME state=%q, want %q", name, got, marker)
		}
		if got, _ := os.ReadFile(userconfig); string(got) != "marker="+marker+"\n" {
			t.Fatalf("project %s user config=%q, want marker %s", name, got, marker)
		}
		xdg, _ := toolEnvLookupFromOutput(out, "xdg=")
		if got, _ := os.ReadFile(filepath.Join(xdg, "project-state.txt")); string(got) != marker {
			t.Fatalf("project %s XDG config=%q, want marker %s", name, got, marker)
		}
		return home, userconfig
	}

	homeA, cfgA := runProject("a", "project-a")
	homeB, cfgB := runProject("b", "project-b")
	homeC, cfgC := runProject("c", "project-c")
	if homeA == homeB || homeA == homeC || homeB == homeC {
		t.Fatalf("projects must not share HOME: %q %q %q", homeA, homeB, homeC)
	}
	if cfgA == cfgB || cfgA == cfgC || cfgB == cfgC {
		t.Fatalf("projects must not share user config: %q %q %q", cfgA, cfgB, cfgC)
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

// removeReadOnlyTree makes directories writable before RemoveAll so a
// fixture cache containing read-only published releases is cleaned up.
func removeReadOnlyTree(path string) {
	_ = filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(path)
}

func realProvisionTestBase(t *testing.T) (string, string) {
	t.Helper()
	if os.Getenv("CV_TOOLENTRY_REAL_PROVISION") != "1" {
		t.Skip("real official-source download acceptance; set CV_TOOLENTRY_REAL_PROVISION=1 to run")
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("official provisioning in this wave supports linux and darwin hosts")
	}
	base := t.TempDir()
	t.Cleanup(func() { removeReadOnlyTree(base) })
	return base, filepath.Join(base, "go-build")
}

func writeTextFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// TestToolchainRealProvisionDefault exercises the default configuration
// (no version env), truly empty PATH, and the real check entry + native
// sandbox: Go 1.27.4 build/run and Node.js 26.13.0 script + offline local
// npm dependency install. Run with:
//
//	CV_TOOLENTRY_REAL_PROVISION=1 go test ./internal/team -run '^TestToolchainRealProvisionDefault$' -v -count=1
func TestToolchainRealProvisionDefault(t *testing.T) {
	base, cachePath := realProvisionTestBase(t)
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "")
	wt := filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	tk := &team{dir: filepath.Join(base, "claim-default"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// Go: minimal module compile and run inside the real sandbox.
	writeTextFile(t, filepath.Join(wt, "go.mod"), "module example.test/toolentry\n\ngo 1.27.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "main.go"), `package main

import (
	"fmt"
	"os"
	"runtime"
)

func main() {
	fmt.Printf("go-ok=%s\n", runtime.Version())
	fmt.Printf("gotoolchain=%s\n", os.Getenv("GOTOOLCHAIN"))
	fmt.Printf("home=%s\n", os.Getenv("HOME"))
	fmt.Printf("goenv=%s\n", os.Getenv("GOENV"))
	fmt.Printf("gotmpdir=%s\n", os.Getenv("GOTMPDIR"))
	fmt.Printf("gomodcache=%s\n", os.Getenv("GOMODCACHE"))
	fmt.Printf("gocache=%s\n", os.Getenv("GOCACHE"))
}
`, 0o644)
	goOut, err := tk.runCheckEvidence(ctx, []string{"go", "run", "."}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("real Go check failed: %v\n%s", err, goOut)
	}
	t.Logf("default Go check output:\n%s", goOut)
	for _, want := range []string{
		"go-ok=go1.27.4",
		"gotoolchain=local",
		"home=" + filepath.Join(tk.dir, "tmp", "@checks", "home"),
		"goenv=" + filepath.Join(tk.dir, "tmp", "@checks", "home", ".config", "go", "env"),
		"gotmpdir=" + filepath.Join(tk.dir, "tmp", "@checks"),
		"gomodcache=" + filepath.Join(cachePath, "..", "tools", "go-mod"),
		"gocache=" + cachePath,
	} {
		if !strings.Contains(goOut, want) {
			t.Fatalf("Go output missing %q:\n%s", want, goOut)
		}
	}
	goSpec := toolenv.Spec{Tool: toolenv.Go, Version: defaultGoVersion}
	goRelease := toolenv.HostDir(filepath.Join(base, "tools"), goSpec)
	if err := toolenv.Validate(goRelease, goSpec, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("published Go release invalid: %v", err)
	}
	if fi, err := os.Stat(goRelease); err != nil || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("Go release dir missing/not traversable: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(goRelease)); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".staging-") {
				t.Fatalf("Go provisioning left staging residue %s", e.Name())
			}
		}
	}

	// Go task config writes stay in the task-private GOENV, never in the
	// release or host home.
	if _, err := tk.runCheckEvidence(ctx, []string{"go", "env", "-w", "GOPRIVATE=example.test/private"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{}); err != nil {
		t.Fatalf("go env -w failed: %v", err)
	}
	goEnvPath := filepath.Join(tk.dir, "tmp", "@checks", "home", ".config", "go", "env")
	if data, err := os.ReadFile(goEnvPath); err != nil || !strings.Contains(string(data), "GOPRIVATE=example.test/private") {
		t.Fatalf("Go task config did not land in private GOENV %s: data=%q err=%v", goEnvPath, data, err)
	}

	// Node.js: script execution using the managed default version.
	writeTextFile(t, filepath.Join(wt, "hello.js"), `const fs = require('fs');
console.log('node-ok=' + process.version);
console.log('home=' + process.env.HOME);
console.log('xdg=' + process.env.XDG_CONFIG_HOME);
console.log('npmrc=' + process.env.NPM_CONFIG_USERCONFIG);
console.log('npmcache=' + process.env.npm_config_cache);
fs.mkdirSync(process.env.XDG_CONFIG_HOME, {recursive: true});
fs.writeFileSync(process.env.HOME + '/node-state.txt', 'default-node');
fs.writeFileSync(process.env.NPM_CONFIG_USERCONFIG, 'default-node\n');
`, 0o644)
	nodeOut, err := tk.runCheckEvidence(ctx, []string{"node", "hello.js"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("real Node check failed: %v\n%s", err, nodeOut)
	}
	t.Logf("default Node check output:\n%s", nodeOut)
	nodePrivate := filepath.Join(tk.dir, "tmp", "@checks", "home")
	for _, want := range []string{
		"node-ok=v26.13.0",
		"home=" + nodePrivate,
		"xdg=" + filepath.Join(nodePrivate, ".config"),
		"npmrc=" + filepath.Join(nodePrivate, ".npmrc"),
		"npmcache=" + filepath.Join(base, "tools", "npm"),
	} {
		if !strings.Contains(nodeOut, want) {
			t.Fatalf("Node output missing %q:\n%s", want, nodeOut)
		}
	}
	nodeSpec := toolenv.Spec{Tool: toolenv.Node, Version: defaultNodeVersion}
	nodeRelease := toolenv.HostDir(filepath.Join(base, "tools"), nodeSpec)
	if err := toolenv.Validate(nodeRelease, nodeSpec, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("published Node release invalid: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(nodeRelease)); err != nil {
		t.Fatal(err)
	} else {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".staging-") {
				t.Fatalf("Node provisioning left staging residue %s", e.Name())
			}
		}
	}

	// Dependency restoration keeps running the original command: npm install
	// through the managed Node/npm, writing node_modules in the worktree and
	// using the preserved shared npm cache, never the release.
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"toolentry-fixture","version":"1.0.0","private":true,"dependencies":{"dep":"file:./dep"}}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "dep", "package.json"), `{"name":"dep","version":"1.0.0"}`, 0o644)
	npmOut, err := tk.runCheckEvidence(ctx, []string{"npm", "install", "--offline", "--no-audit", "--no-fund"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("managed npm install failed: %v\n%s", err, npmOut)
	}
	t.Logf("default npm install output:\n%s", npmOut)
	if _, err := os.Stat(filepath.Join(wt, "node_modules", "dep", "package.json")); err != nil {
		t.Fatalf("npm install did not restore the worktree dependency: %v", err)
	}
	requireOut, err := tk.runCheckEvidence(ctx, []string{"node", "-e", "console.log(require('dep/package.json').name)"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil || strings.TrimSpace(requireOut) != "dep" {
		t.Fatalf("restored dependency not usable by managed node: out=%q err=%v", requireOut, err)
	}
}

// TestToolchainRealProvisionExplicitVersions records explicit process-level
// selection separately: Node.js 22.14.0 and 26.13.0 coexist, two projects
// share the 22.14.0 release with isolated HOME/config and denied release
// writes/renames, and an explicit Go 1.27.4 run also goes through the real
// check entry. Run with:
//
//	CV_TOOLENTRY_REAL_PROVISION=1 go test ./internal/team -run '^TestToolchainRealProvisionExplicitVersions$' -v -count=1
func TestToolchainRealProvisionExplicitVersions(t *testing.T) {
	base, cachePath := realProvisionTestBase(t)
	clearToolchainTestEnv(t)
	origPath := os.Getenv("PATH")
	hostNode, hostNodeErr := exec.LookPath("node")
	var hostVersionBefore string
	if hostNodeErr == nil {
		if out, err := exec.Command(hostNode, "--version").CombinedOutput(); err == nil {
			hostVersionBefore = strings.TrimSpace(string(out))
		}
	}
	t.Setenv("PATH", "")
	toolsRoot := filepath.Join(base, "tools")

	script := `const fs = require('fs');
const path = require('path');
const marker = process.argv[2];
const release = process.argv[3];
console.log('version=' + process.version);
console.log('marker=' + marker);
console.log('home=' + process.env.HOME);
console.log('userconfig=' + process.env.NPM_CONFIG_USERCONFIG);
console.log('xdg=' + process.env.XDG_CONFIG_HOME);
console.log('npmcache=' + process.env.npm_config_cache);
try { fs.writeFileSync(path.join(release, 'task-tamper'), 'x'); console.log('release_write=ok'); } catch (e) { console.log('release_write=denied'); }
try { fs.renameSync(release, release + '.moved'); console.log('release_rename=ok'); } catch (e) { console.log('release_rename=denied'); }
try { const parent = path.dirname(release); fs.renameSync(parent, parent + '.moved'); console.log('ancestor_rename=ok'); } catch (e) { console.log('ancestor_rename=denied'); }
try {
  const cache = process.env.npm_config_cache;
  fs.mkdirSync(cache, {recursive: true});
  fs.writeFileSync(path.join(cache, 'probe-' + marker), 'ok');
  console.log('depcache_write=ok');
} catch (e) { console.log('depcache_write=denied'); }
fs.mkdirSync(process.env.XDG_CONFIG_HOME, {recursive: true});
fs.writeFileSync(path.join(process.env.HOME, 'state.txt'), marker);
fs.writeFileSync(process.env.NPM_CONFIG_USERCONFIG, 'marker=' + marker + '\n');
fs.writeFileSync(path.join(process.env.XDG_CONFIG_HOME, 'state.txt'), marker);
`
	writeProject := func(name string) (string, string, string) {
		wt := filepath.Join(base, "wt-"+name)
		if err := os.MkdirAll(wt, 0o700); err != nil {
			t.Fatal(err)
		}
		scriptPath := filepath.Join(wt, "version.js")
		writeTextFile(t, scriptPath, script, 0o644)
		return wt, scriptPath, filepath.Join(base, "claim-"+name)
	}

	runNode := func(name, version, marker string) string {
		t.Helper()
		t.Setenv(ToolEnvNodeVersion, version)
		wt, scriptPath, dir := writeProject(name)
		release := toolenv.HostDir(toolsRoot, toolenv.Spec{Tool: toolenv.Node, Version: version})
		tk := &team{dir: dir, cachePath: cachePath, sink: &memSink{}}
		defer tk.releaseCacheLease()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		out, err := tk.runCheckEvidence(ctx, []string{"node", scriptPath, marker, release}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
		if err != nil {
			t.Fatalf("project %s node %s check failed: %v\n%s", name, version, err, out)
		}
		t.Logf("explicit project %s node %s output:\n%s", name, version, out)
		for _, want := range []string{
			"version=v" + version,
			"marker=" + marker,
			"home=" + filepath.Join(dir, "tmp", "@checks", "home"),
			"userconfig=" + filepath.Join(dir, "tmp", "@checks", "home", ".npmrc"),
			"xdg=" + filepath.Join(dir, "tmp", "@checks", "home", ".config"),
			"npmcache=" + filepath.Join(toolsRoot, "npm"),
			"release_write=denied",
			"release_rename=denied",
			"ancestor_rename=denied",
			"depcache_write=ok",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("project %s output missing %q:\n%s", name, want, out)
			}
		}
		spec := toolenv.Spec{Tool: toolenv.Node, Version: version}
		if err := toolenv.Validate(release, spec, runtime.GOOS, runtime.GOARCH); err != nil {
			t.Fatalf("project %s release %s invalid: %v", name, release, err)
		}
		home := filepath.Join(dir, "tmp", "@checks", "home")
		if got, _ := os.ReadFile(filepath.Join(home, "state.txt")); string(got) != marker {
			t.Fatalf("project %s HOME state=%q, want %q", name, got, marker)
		}
		if got, _ := os.ReadFile(filepath.Join(home, ".npmrc")); string(got) != "marker="+marker+"\n" {
			t.Fatalf("project %s npmrc=%q, want marker %s", name, got, marker)
		}
		if got, _ := os.ReadFile(filepath.Join(home, ".config", "state.txt")); string(got) != marker {
			t.Fatalf("project %s XDG config=%q, want %q", name, got, marker)
		}
		if _, err := os.Lstat(release + ".moved"); !os.IsNotExist(err) {
			t.Fatalf("project %s release must not be renamed: %v", name, err)
		}
		return release
	}

	release22 := runNode("a", "22.14.0", "project-a")
	release26 := runNode("b", "26.13.0", "project-b")
	if release22 == release26 {
		t.Fatalf("different Node versions must occupy distinct release dirs: %s", release22)
	}
	if _, err := os.Stat(release22); err != nil {
		t.Fatalf("22.14.0 release missing after 26.13.0 ran: %v", err)
	}
	// A third project reuses the already-published 22.14.0 release with its
	// own private HOME/config; the other version and the release tree stay intact.
	reused := runNode("c", "22.14.0", "project-c")
	if reused != release22 {
		t.Fatalf("project c release=%s, want reused %s", reused, release22)
	}
	entries, err := os.ReadDir(filepath.Dir(release22))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-") {
			t.Fatalf("explicit Node provisioning left staging residue %s", e.Name())
		}
	}

	// Explicit Go 1.27.4 through the same real entry.
	t.Setenv(ToolEnvNodeVersion, "")
	t.Setenv(ToolEnvGoVersion, defaultGoVersion)
	goWt := filepath.Join(base, "wt-go")
	writeTextFile(t, filepath.Join(goWt, "go.mod"), "module example.test/toolentry-explicit\n\ngo 1.27.4\n", 0o644)
	writeTextFile(t, filepath.Join(goWt, "main.go"), `package main
import ("fmt"; "runtime")
func main() { fmt.Printf("go-explicit=%s\n", runtime.Version()) }
`, 0o644)
	tk := &team{dir: filepath.Join(base, "claim-go"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	goCtx, goCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer goCancel()
	goOut, err := tk.runCheckEvidence(goCtx, []string{"go", "run", "."}, goWt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil || !strings.Contains(goOut, "go-explicit=go1.27.4") {
		t.Fatalf("explicit Go check failed: out=%q err=%v", goOut, err)
	}
	t.Logf("explicit Go check output:\n%s", goOut)
	goRelease := toolenv.HostDir(toolsRoot, toolenv.Spec{Tool: toolenv.Go, Version: defaultGoVersion})
	if err := toolenv.Validate(goRelease, toolenv.Spec{Tool: toolenv.Go, Version: defaultGoVersion}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("explicit Go release invalid: %v", err)
	}

	// The host default node is untouched (same path/version under the
	// original PATH; the test never installed or linked anything beside it).
	if hostNodeErr == nil && hostVersionBefore != "" {
		cmd := exec.Command(hostNode, "--version")
		cmd.Env = append(overrideEnv(os.Environ(), []string{"PATH=" + origPath}), "PATH="+origPath)
		if out, err := cmd.CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != hostVersionBefore {
			t.Fatalf("host default node changed: before=%q after=%q err=%v", hostVersionBefore, strings.TrimSpace(string(out)), err)
		}
	}
}
