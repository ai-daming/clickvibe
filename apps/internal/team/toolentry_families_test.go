package team

// Entry-wave tests for #1030: bare javac/java, python/python3, pnpm with
// its selected Node, npm/npx on Node releases, the preserved Gradle
// Wrapper plus its JDK/Python declarations, and the cv_exec worker entry.
// All provisioning is fixture-based through the existing provisionAcquire
// seam; host probes are fixture scripts. The real official-source run is
// separate (CV_TOOLENTRY_REAL_PROVISION) and no test here claims it.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

const testGradleBuild = `plugins {
    id 'java'
}

tasks.register('preparePosterFonts', Exec) {
    workingDir rootDir.parentFile.parentFile
    commandLine 'python3', 'scripts/prepare-poster-fonts.py'
}

processResources {
    dependsOn tasks.named('preparePosterFonts')
}

java {
    sourceCompatibility = JavaVersion.toVersion("21")
    targetCompatibility = JavaVersion.toVersion("21")
}
`

// publishFamilyRelease writes a fixture release at the exact published
// version with a valid manifest and the given bin entries.
func publishFamilyRelease(t *testing.T, root string, tool toolenv.Tool, version string, entries map[string]string) string {
	t.Helper()
	spec := toolenv.Spec{Tool: tool, Version: version}
	dir := toolenv.HostDir(root, spec)
	if err := os.MkdirAll(toolenv.BinDir(dir), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range entries {
		if err := os.WriteFile(filepath.Join(toolenv.BinDir(dir), name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: tool, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func writeHostTool(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestEntryBareJavacAndJavaProvisionVerifiedJDK(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := canonicalFixtureDir(t)
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	release := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java":  "#!/bin/sh\necho java-fixture\n",
		"javac": "#!/bin/sh\necho javac-fixture:$JAVA_HOME\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		if layout.Path != root || !layout.Managed {
			t.Fatalf("layout = %+v, want managed %s", layout, root)
		}
		return &provision.Installation{Dir: release}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt, "build.gradle"), testGradleBuild, 0o644)

	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "-d", "out", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	wantEntry := filepath.Join(toolenv.BinDir(release), "javac")
	if launch[0] != wantEntry {
		t.Fatalf("javac launch entry = %q, want %q", launch[0], wantEntry)
	}
	if got := strings.Join(launch[1:], " "); got != "-d out Main.java" {
		t.Fatalf("javac arguments changed: %q", got)
	}
	if v, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || v != release {
		t.Fatalf("JAVA_HOME = %q (%v), want release %q", v, ok, release)
	}
	if home, ok := toolEnvLookup(add, "HOME"); !ok || !strings.HasPrefix(home, tmp+string(filepath.Separator)) {
		t.Fatalf("managed JDK run needs task-private HOME under tmp, got %q", home)
	}
	if path, ok := toolEnvLookup(add, "PATH"); !ok || !strings.HasPrefix(path, toolenv.BinDir(release)+string(os.PathListSeparator)) {
		t.Fatalf("release bin must lead PATH, got %q", path)
	}
	if len(specs) != 1 || specs[0] != (toolenv.Spec{Tool: toolenv.JDK, Version: "21"}) {
		t.Fatalf("Acquire specs = %+v, want JDK compatibility line 21", specs)
	}

	// Bare java follows the same selected release and keeps its args.
	launch, _, closeJava, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeJava()
	if want := filepath.Join(toolenv.BinDir(release), "java"); launch[0] != want {
		t.Fatalf("java launch entry = %q, want %q", launch[0], want)
	}
}

func TestEntryJREOnlyReleaseRejected(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	jre := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java": "#!/bin/sh\necho JRE only\n",
	})
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		return &provision.Installation{Dir: jre}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)

	if _, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil); err == nil {
		closeFn()
		t.Fatal("a JRE-only release must not satisfy the JDK entry")
	} else {
		closeFn()
		if !strings.Contains(err.Error(), "javac") || !strings.Contains(err.Error(), "JRE") {
			t.Fatalf("JRE refusal must name javac and JRE, got %v", err)
		}
	}
	if _, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil); err == nil {
		closeFn()
		t.Fatal("javac on a JRE-only release must fail")
	} else {
		closeFn()
		if !strings.Contains(err.Error(), "no executable javac") {
			t.Fatalf("javac refusal must name the missing executable, got %v", err)
		}
	}
}

func TestEntryHostJDKCompatibilityAndJREFallback(t *testing.T) {
	clearToolchainTestEnv(t)
	base := canonicalFixtureDir(t)
	hostRoot := filepath.Join(base, "jdk")
	hostBin := filepath.Join(hostRoot, "bin")
	writeHostTool(t, hostBin, "java", "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n")
	// The fixture javac must report its version: the #1198 host selection
	// probes javac functionally (a launcher that executes but never reports
	// a compiler version is exactly the failure this fix refuses).
	writeHostTool(t, hostBin, "javac", "#!/bin/sh\necho 'javac 21.0.5'\n")
	t.Setenv("PATH", hostBin)
	acquired := false
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("compatible host JDK must be reused")
	})
	tk, wt, tmp := unitToolchainTeam(t, "")
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if acquired {
		t.Fatal("compatible host JDK must not provision")
	}
	if want := filepath.Join(hostBin, "javac"); launch[0] != want {
		t.Fatalf("host javac launch = %q, want %q", launch[0], want)
	}
	// JAVA_HOME is derived from the resolved real java path, so on a host
	// whose temporary root sits behind a symlink the expected value is the
	// resolved directory (#1198: /usr must never be derived instead).
	realHostRoot, err := filepath.EvalSymlinks(hostRoot)
	if err != nil {
		t.Fatal(err)
	}
	if home, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || home != realHostRoot {
		t.Fatalf("host JAVA_HOME = %q (%v), want %q", home, ok, realHostRoot)
	}

	// Host JRE (java without javac): not a full JDK, so a managed JDK is
	// provisioned when a cache is configured.
	if err := os.Remove(filepath.Join(hostBin, "javac")); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	managed := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java":  "#!/bin/sh\necho managed-java\n",
		"javac": "#!/bin/sh\necho managed-javac\n",
	})
	acquired = false
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		if spec != (toolenv.Spec{Tool: toolenv.JDK, Version: "21"}) {
			t.Fatalf("spec = %+v, want JDK 21", spec)
		}
		return &provision.Installation{Dir: managed}, nil
	})
	tk2, wt2, tmp2 := unitToolchainTeam(t, cachePath)
	launch, add, close2, err := tk2.toolchainEnv(context.Background(), []string{"java", "-version"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	if !acquired {
		t.Fatal("a host JRE without javac must not satisfy the JDK entry")
	}
	if want := filepath.Join(toolenv.BinDir(managed), "java"); launch[0] != want {
		t.Fatalf("managed java launch = %q, want %q", launch[0], want)
	}
	if home, _ := toolEnvLookup(add, "JAVA_HOME"); home != managed {
		t.Fatalf("managed JAVA_HOME = %q, want %q", home, managed)
	}
}

func TestEntryPythonVersionAndHostCompatibility(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	hostBin := filepath.Join(base, "hostbin")
	writeHostTool(t, hostBin, "python3", "#!/bin/sh\necho 'Python 3.14.4'\n")
	t.Setenv("PATH", hostBin)
	acquired := false
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		acquired = true
		return nil, errors.New("compatible host Python must be reused")
	})
	tk, wt, tmp := unitToolchainTeam(t, "")
	writeTextFile(t, filepath.Join(wt, "script.py"), "print('ok')\n", 0o644)
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"python3", "script.py"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if acquired {
		t.Fatal("compatible host Python 3 must not provision")
	}
	if want := filepath.Join(hostBin, "python3"); launch[0] != want {
		t.Fatalf("host python3 launch = %q, want %q", launch[0], want)
	}
	if strings.Join(launch[1:], " ") != "script.py" {
		t.Fatalf("python args changed: %v", launch)
	}
	if len(add) != 0 {
		t.Fatalf("compatible pinned host Python should need no env additions, got %v", add)
	}

	// An explicit .python-version changes the request and host 3.14.4 is
	// not compatible with 3.12.
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12\n", 0o644)
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	release := publishFamilyRelease(t, root, toolenv.Python, "3.12.16", map[string]string{
		"python3": "#!/bin/sh\necho managed-python\n",
	})
	var gotSpec toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		gotSpec = spec
		return &provision.Installation{Dir: release}, nil
	})
	tk2, wt2, tmp2 := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt2, ".python-version"), "3.12\n", 0o644)
	launch, _, close2, err := tk2.toolchainEnv(context.Background(), []string{"python", "script.py"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	if gotSpec != (toolenv.Spec{Tool: toolenv.Python, Version: "3.12"}) {
		t.Fatalf("Acquire spec = %+v, want Python 3.12", gotSpec)
	}
	if want := filepath.Join(toolenv.BinDir(release), "python3"); launch[0] != want {
		t.Fatalf("managed python launch = %q, want %q", launch[0], want)
	}
}

func TestEntryPnpmSelectedNodeAndHostOrManaged(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	hostBin := filepath.Join(base, "hostbin")
	writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.0\n")
	// The host pnpm probe must run with the selected Node first on PATH.
	writeHostTool(t, hostBin, "pnpm", "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 10.34.10\n")
	t.Setenv("PATH", hostBin)
	stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
		return nil, errors.New("compatible host Node and pnpm must be reused")
	})
	tk, wt, tmp := unitToolchainTeam(t, "")
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "typecheck"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(hostBin, "pnpm"); launch[0] != want {
		t.Fatalf("host pnpm launch = %q, want %q", launch[0], want)
	}
	if strings.Join(launch[1:], " ") != "typecheck" {
		t.Fatalf("pnpm args changed: %v", launch)
	}
	if path, ok := toolEnvLookup(add, "PATH"); !ok || !strings.HasPrefix(path, hostBin) {
		t.Fatalf("selected Node bin must lead PATH for pnpm, got %q", path)
	}

	// Host pnpm with a different version: provision pnpm 10.34.10 while
	// reusing compatible host Node, and keep Node bin on PATH.
	writeHostTool(t, hostBin, "pnpm", "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 10.0.0\n")
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	pnpmRelease := publishFamilyRelease(t, root, toolenv.Pnpm, "10.34.10", map[string]string{
		"pnpm": "#!/bin/sh\nexec node pnpm.cjs \"$@\"\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		if spec != (toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}) {
			t.Fatalf("Acquire spec = %+v, want pnpm 10.34.10", spec)
		}
		return &provision.Installation{Dir: pnpmRelease}, nil
	})
	tk2, wt2, tmp2 := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt2, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt2, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
	writeTextFile(t, filepath.Join(wt2, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
	var pnpmNodeArg string
	restoreNodeRuntime := withPnpmNodeRuntime
	withPnpmNodeRuntime = func(ctx context.Context, nodeExe string) context.Context {
		pnpmNodeArg = nodeExe
		return restoreNodeRuntime(ctx, nodeExe)
	}
	t.Cleanup(func() { withPnpmNodeRuntime = restoreNodeRuntime })
	launch, add, close2, err := tk2.toolchainEnv(context.Background(), []string{"pnpm", "typecheck"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	if len(specs) != 1 {
		t.Fatalf("Acquire specs = %+v, want only pnpm (host Node reused)", specs)
	}
	if want := filepath.Join(hostBin, "node"); pnpmNodeArg != want {
		t.Fatalf("pnpm supply selected Node = %q, want the actual host Node entry %q", pnpmNodeArg, want)
	}
	if want := filepath.Join(toolenv.BinDir(pnpmRelease), "pnpm"); launch[0] != want {
		t.Fatalf("managed pnpm launch = %q, want %q", launch[0], want)
	}
	path, ok := toolEnvLookup(add, "PATH")
	if !ok {
		t.Fatalf("managed pnpm needs PATH with selected Node, got %v", add)
	}
	wantPrefix := toolenv.BinDir(pnpmRelease) + string(os.PathListSeparator) + hostBin
	if !strings.HasPrefix(path, wantPrefix) {
		t.Fatalf("PATH = %q, want prefix %q (pnpm bin then selected host Node bin)", path, wantPrefix)
	}
	if home, _ := toolEnvLookup(add, "HOME"); !strings.HasPrefix(home, tmp2+string(filepath.Separator)) {
		t.Fatalf("managed pnpm needs private HOME, got %q", home)
	}
}

func TestEntryPnpmAcquiresNodeBeforePnpm(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "26.13.0", map[string]string{
		"node": "#!/bin/sh\necho node-release\n",
		"npm":  "#!/bin/sh\necho npm-release\n",
	})
	pnpmRelease := publishFamilyRelease(t, root, toolenv.Pnpm, "10.34.10", map[string]string{
		"pnpm": "#!/bin/sh\nexec node pnpm.cjs \"$@\"\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		switch spec.Tool {
		case toolenv.Node:
			return &provision.Installation{Dir: nodeRelease}, nil
		case toolenv.Pnpm:
			return &provision.Installation{Dir: pnpmRelease}, nil
		}
		return nil, fmt.Errorf("unexpected spec %+v", spec)
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
	var pnpmNodeArg string
	restoreNodeRuntime := withPnpmNodeRuntime
	withPnpmNodeRuntime = func(ctx context.Context, nodeExe string) context.Context {
		pnpmNodeArg = nodeExe
		return restoreNodeRuntime(ctx, nodeExe)
	}
	t.Cleanup(func() { withPnpmNodeRuntime = restoreNodeRuntime })
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "typecheck"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if len(specs) != 2 || specs[0] != (toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}) || specs[1] != (toolenv.Spec{Tool: toolenv.Pnpm, Version: "10.34.10"}) {
		t.Fatalf("Acquire order/specs = %+v, want Node 26.13.0 then pnpm 10.34.10", specs)
	}
	if want := filepath.Join(toolenv.BinDir(nodeRelease), "node"); pnpmNodeArg != want {
		t.Fatalf("pnpm supply selected Node = %q, want the actual selected managed Node entry %q", pnpmNodeArg, want)
	}
	if path, _ := toolEnvLookup(add, "PATH"); !strings.Contains(path, toolenv.BinDir(nodeRelease)) {
		t.Fatalf("pnpm task PATH must carry the same selected Node bin %q: %q", toolenv.BinDir(nodeRelease), path)
	}
	if want := filepath.Join(toolenv.BinDir(pnpmRelease), "pnpm"); launch[0] != want {
		t.Fatalf("launch = %q, want %q", launch[0], want)
	}
	wantPath := toolenv.BinDir(pnpmRelease) + string(os.PathListSeparator) + toolenv.BinDir(nodeRelease) + string(os.PathListSeparator)
	if path, _ := toolEnvLookup(add, "PATH"); !strings.HasPrefix(path, wantPath) {
		t.Fatalf("PATH = %q, want prefix %q", path, wantPath)
	}
}

func TestEntryWebSubdirNpmUsesNodeNotRootPnpm(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "26.13.0", map[string]string{
		"node": "#!/bin/sh\necho node\n",
		"npm":  "#!/bin/sh\necho npm:$*\n",
		"npx":  "#!/bin/sh\necho npx:$*\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		if spec.Tool != toolenv.Node {
			t.Fatalf("root pnpm declaration must not select pnpm for apps/web npm: spec=%+v", spec)
		}
		return &provision.Installation{Dir: nodeRelease}, nil
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@12.4.1"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web", "package.json"), `{"name":"web"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web", "package-lock.json"), `{"lockfileVersion":3}`, 0o644)
	argv := []string{"sh", "-c", "cd apps/web && npm ci --no-fund --no-audit"}
	res, err := prepareEntryNormal(context.Background(), tk, argv, wt, tmp, []string{"TMPDIR=" + tmp})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	if len(specs) != 1 || specs[0] != (toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}) {
		t.Fatalf("Acquire specs = %+v, want only Node 26.13.0", specs)
	}
	if strings.Join(res.Launch, "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("sh -c launch argv must stay the exact original, got %v want %v", res.Launch, argv)
	}
	if path, ok := toolEnvLookup(res.Additions, "PATH"); !ok || !strings.HasPrefix(path, toolenv.BinDir(nodeRelease)+string(os.PathListSeparator)) {
		t.Fatalf("Node release bin must lead PATH, got %q", path)
	}
	if _, ok := toolEnvLookup(res.Additions, "JAVA_HOME"); ok {
		t.Fatalf("npm entry must not receive JAVA_HOME: %v", res.Additions)
	}
	if len(res.Selections) != 1 || res.Selections[0].Tool != toolenv.Node || res.Selections[0].Version != "26.13.0" || res.Selections[0].Source != execprep.SourceManaged || res.Selections[0].Release != nodeRelease {
		t.Fatalf("npm entry selection = %+v, want managed Node 26.13.0 release %s", res.Selections, nodeRelease)
	}
}

func TestEntryGradleWrapperPreservesArgvAndSuppliesJDKPython(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	jdkRelease := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java":  "#!/bin/sh\necho java-21\n",
		"javac": "#!/bin/sh\necho javac-21\n",
	})
	pyRelease := publishFamilyRelease(t, root, toolenv.Python, "3.12.4", map[string]string{
		"python3": "#!/bin/sh\necho python-3.12.4\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		switch spec.Tool {
		case toolenv.JDK:
			if spec.Version != "21" {
				t.Fatalf("jdk request = %q, want 21", spec.Version)
			}
			return &provision.Installation{Dir: jdkRelease}, nil
		case toolenv.Python:
			if spec.Version != "3.12.4" {
				t.Fatalf("python request = %q, want 3.12.4", spec.Version)
			}
			return &provision.Installation{Dir: pyRelease}, nil
		}
		return nil, fmt.Errorf("unexpected spec %+v", spec)
	})
	tk, wt, tmp := unitToolchainTeam(t, cachePath)
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "build.gradle"), testGradleBuild, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "gradlew"), "#!/bin/sh\n", 0o755)
	argv := []string{"sh", "-c", "cd apps/server && ./gradlew test"}
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), argv, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if strings.Join(launch, "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("gradlew launch argv must stay the actual original, got %v want %v", launch, argv)
	}
	if len(specs) != 2 || specs[0] != (toolenv.Spec{Tool: toolenv.JDK, Version: "21"}) || specs[1] != (toolenv.Spec{Tool: toolenv.Python, Version: "3.12.4"}) {
		t.Fatalf("Acquire specs = %+v, want JDK 21 then Python 3.12.4", specs)
	}
	if home, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || home != jdkRelease {
		t.Fatalf("JAVA_HOME = %q (%v), want %q", home, ok, jdkRelease)
	}
	wantPath := toolenv.BinDir(jdkRelease) + string(os.PathListSeparator) + toolenv.BinDir(pyRelease) + string(os.PathListSeparator)
	if path, ok := toolEnvLookup(add, "PATH"); !ok || !strings.HasPrefix(path, wantPath) {
		t.Fatalf("wrapper PATH = %q, want prefix %q", path, wantPath)
	}

	// --version does not trigger processResources, so Python is not pulled.
	specs = nil
	argvVersion := []string{"sh", "-c", "cd apps/server && ./gradlew --version"}
	launch, add, close2, err := tk.toolchainEnv(context.Background(), argvVersion, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	if len(specs) != 1 || specs[0] != (toolenv.Spec{Tool: toolenv.JDK, Version: "21"}) {
		t.Fatalf("--version Acquire specs = %+v, want only JDK 21", specs)
	}
	path, _ := toolEnvLookup(add, "PATH")
	if strings.Contains(path, toolenv.BinDir(pyRelease)) {
		t.Fatalf("--version must not pull Python onto PATH: %q", path)
	}
	if strings.Join(launch, "\x00") != strings.Join(argvVersion, "\x00") {
		t.Fatalf("--version launch argv changed: %v", launch)
	}
}

func TestEntryGradleWrapperRealCheckFixture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	jdkRelease := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
		"java":  "#!/bin/sh\necho java-21\n",
		"javac": "#!/bin/sh\necho javac-21\n",
	})
	pyRelease := publishFamilyRelease(t, root, toolenv.Python, "3.12.4", map[string]string{
		"python3": "#!/bin/sh\necho python-3.12.4\n",
	})
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		switch spec.Tool {
		case toolenv.JDK:
			return &provision.Installation{Dir: jdkRelease}, nil
		case toolenv.Python:
			return &provision.Installation{Dir: pyRelease}, nil
		}
		return nil, fmt.Errorf("unexpected spec %+v", spec)
	})
	wt := filepath.Join(base, "work")
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "build.gradle"), testGradleBuild, 0o644)
	wrapper := `#!/bin/sh
echo "args=$*"
echo "java_home=$JAVA_HOME"
echo "java=$(command -v java)"
echo "python=$(command -v python3)"
`
	writeTextFile(t, filepath.Join(wt, "apps", "server", "gradlew"), wrapper, 0o755)
	tk := &team{dir: filepath.Join(base, "claim"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	// Keep /bin and /usr/bin for the shell; the JDK/Python requests still
	// select the fixtures (host python3 3.x does not satisfy 3.12.4 exactly
	// when it is not that release, and no host JDK is present).
	t.Setenv("PATH", "/usr/bin:/bin")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	argv := []string{"sh", "-c", "cd apps/server && ./gradlew test"}
	out, err := tk.runCheckEvidence(ctx, argv, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("gradle wrapper fixture check failed: %v\n%s", err, out)
	}
	for _, want := range []string{
		"args=test",
		"java_home=" + jdkRelease,
		"java=" + filepath.Join(toolenv.BinDir(jdkRelease), "java"),
		"python=" + filepath.Join(toolenv.BinDir(pyRelease), "python3"),
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("wrapper output missing %q:\n%s", want, out)
		}
	}
}

func TestEntryWorkerExecutionUsesResolvedTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	base := t.TempDir()
	cachePath := filepath.Join(base, "go-build")
	root := ensureToolsLayout(t, cachePath)
	nodeRelease := publishFamilyRelease(t, root, toolenv.Node, "26.13.0", map[string]string{
		"node": "#!/bin/sh\necho worker-entry-node-ok:$*\n",
	})
	var specs []toolenv.Spec
	stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		specs = append(specs, spec)
		return &provision.Installation{Dir: nodeRelease}, nil
	})
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "check.js"), "console.log('x')\n", 0o644)
	tk := &team{dir: filepath.Join(base, "claim"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	env, err := tk.memberEnv(&member{id: "w1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, _, _, err := tk.runExecEvidence(ctx, []string{"sh", "-c", "node check.js"}, wt, env, nil, EvidenceIdent{}, "node check.js", nil, nil)
	if err != nil {
		t.Fatalf("worker cv_exec fixture failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "worker-entry-node-ok:check.js") {
		t.Fatalf("worker command did not run the selected Node release:\n%s", out)
	}
	if len(specs) != 1 || specs[0] != (toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}) {
		t.Fatalf("Acquire specs = %+v, want Node 26.13.0", specs)
	}
}

func TestEntryConflictsMissingAndFailures(t *testing.T) {
	t.Run("conflict-reported-before-acquire", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		base := t.TempDir()
		root := ensureToolsLayout(t, filepath.Join(base, "go-build"))
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return &provision.Installation{Dir: root}, nil
		})
		tk, wt, tmp := unitToolchainTeam(t, filepath.Join(base, "go-build"))
		writeTextFile(t, filepath.Join(wt, ".node-version"), "24.4.0\n", 0o644)
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"engines":{"node":"26.13.0"}}`, 0o644)
		_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"npm", "ci"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		closeFn()
		if err == nil {
			t.Fatal("conflicting Node declarations must fail")
		}
		for _, want := range []string{"conflict", "node", ".node-version", "package.json", "npm ci"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("conflict error missing %q: %v", want, err)
			}
		}
		if acquired {
			t.Fatal("conflict must be reported before any Acquire/download")
		}
	})

	t.Run("jdk-conflict", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, ".java-version"), "17\n", 0o644)
		writeTextFile(t, filepath.Join(wt, "build.gradle"), testGradleBuild, 0o644)
		_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "conflict") || !strings.Contains(err.Error(), ".java-version") || !strings.Contains(err.Error(), "build.gradle") {
			t.Fatalf("jdk conflict error = %v", err)
		}
	})

	t.Run("missing-cache-names-tool-and-recovery", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("must not provision without managed cache")
		})
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
		writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
		for _, tc := range []struct {
			argv []string
			tool string
		}{
			{[]string{"javac", "Main.java"}, "jdk"},
			{[]string{"python3", "script.py"}, "python"},
			{[]string{"pnpm", "install"}, "pnpm"},
		} {
			_, _, closeFn, err := tk.toolchainEnv(context.Background(), tc.argv, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
			closeFn()
			if err == nil {
				t.Fatalf("%v: expected missing-cache error", tc.argv)
			}
			for _, want := range []string{tc.tool, "managed tool cache", "go_build_cache"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("%v error missing %q: %v", tc.argv, want, err)
				}
			}
		}
		if acquired {
			t.Fatal("no Acquire may start without a validated managed cache")
		}
	})

	t.Run("pnpm-without-declaration", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("no authorized pnpm version")
		})
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"x"}`, 0o644)
		_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "install"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "packageManager") || !strings.Contains(err.Error(), "pnpm") {
			t.Fatalf("missing pnpm declaration error = %v", err)
		}
		if acquired {
			t.Fatal("pnpm without a declared version must not Acquire")
		}
	})

	t.Run("acquire-failure-is-specific-and-retryable", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		base := t.TempDir()
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		calls := 0
		stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			calls++
			if calls == 1 {
				return nil, errors.New("official source unavailable")
			}
			release := publishFamilyRelease(t, root, toolenv.JDK, "21.0.5", map[string]string{
				"java":  "#!/bin/sh\necho java\n",
				"javac": "#!/bin/sh\necho javac\n",
			})
			return &provision.Installation{Dir: release}, nil
		})
		tk, wt, tmp := unitToolchainTeam(t, cachePath)
		_, _, close1, err := tk.toolchainEnv(context.Background(), []string{"javac", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		close1()
		if err == nil || !strings.Contains(err.Error(), "jdk") || !strings.Contains(err.Error(), "21") || !strings.Contains(err.Error(), "official source unavailable") {
			t.Fatalf("Acquire failure must name tool/version and cause, got %v", err)
		}
		launch, _, close2, err := tk.toolchainEnv(context.Background(), []string{"javac", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		if err != nil {
			t.Fatalf("retry after provider recovery failed: %v", err)
		}
		defer close2()
		if calls != 2 || !strings.HasSuffix(launch[0], string(filepath.Separator)+"javac") {
			t.Fatalf("retry did not resolve managed javac: calls=%d launch=%v", calls, launch)
		}
	})
}

func TestEntryRequestedVersionsFollowInputs(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	makePlan := func(t *testing.T, argv []string, files map[string]string) (*toolPlan, error) {
		t.Helper()
		tk, wt, _ := unitToolchainTeam(t, "")
		for name, body := range files {
			writeTextFile(t, filepath.Join(wt, filepath.FromSlash(name)), body, 0o644)
		}
		return tk.buildToolchainPlan(context.Background(), argv, wt)
	}
	requestFor := func(p *toolPlan, tool toolenv.Tool) string {
		t.Helper()
		if r, ok := p.byTool[tool]; ok {
			return r.request
		}
		return ""
	}

	cases := []struct {
		name  string
		argv  []string
		files map[string]string
		tool  toolenv.Tool
		want  string
	}{
		{"node-version-22", []string{"node", "x.js"}, map[string]string{".node-version": "22.14.0\n"}, toolenv.Node, "22.14.0"},
		{"node-version-26", []string{"node", "x.js"}, map[string]string{".node-version": "26.13.0\n"}, toolenv.Node, "26.13.0"},
		{"jdk-17", []string{"javac", "A.java"}, map[string]string{"build.gradle": `java { sourceCompatibility = JavaVersion.toVersion("17") targetCompatibility = JavaVersion.toVersion("17") }`}, toolenv.JDK, "17"},
		{"jdk-21", []string{"javac", "A.java"}, map[string]string{"build.gradle": testGradleBuild}, toolenv.JDK, "21"},
		{"python-pin-1", []string{"python3", "s.py"}, map[string]string{".python-version": "3.12.4\n"}, toolenv.Python, "3.12.4"},
		{"python-pin-2", []string{"python3", "s.py"}, map[string]string{".python-version": "3.13.1\n"}, toolenv.Python, "3.13.1"},
		{"python-default", []string{"python3", "s.py"}, nil, toolenv.Python, "3"},
		{"pnpm-1", []string{"pnpm", "i"}, map[string]string{"package.json": `{"packageManager":"pnpm@10.34.10"}`, "pnpm-lock.yaml": "x"}, toolenv.Pnpm, "10.34.10"},
		{"pnpm-2", []string{"pnpm", "i"}, map[string]string{"package.json": `{"packageManager":"pnpm@10.35.0"}`, "pnpm-lock.yaml": "x"}, toolenv.Pnpm, "10.35.0"},
		{"npm-from-root-node-not-pnpm", []string{"npm", "ci"}, map[string]string{".node-version": "26.13.0\n", "package.json": `{"packageManager":"pnpm@12.4.1"}`, "package-lock.json": "x"}, toolenv.Node, "26.13.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := makePlan(t, tc.argv, tc.files)
			if err != nil {
				t.Fatal(err)
			}
			if got := requestFor(p, tc.tool); got != tc.want {
				t.Fatalf("%s request = %q, want %q", tc.tool, got, tc.want)
			}
			if tc.tool != toolenv.Pnpm && p.needs(toolenv.Pnpm) {
				t.Fatalf("unexpected pnpm requirement: %+v", p.required)
			}
		})
	}

	// Node range-only declaration that the default does not satisfy stays
	// an explicit error instead of guessing an unapproved release.
	if _, err := makePlan(t, []string{"node", "x.js"}, map[string]string{"package.json": `{"engines":{"node":">=27"}}`}); err == nil || !strings.Contains(err.Error(), "engines.node") {
		t.Fatalf("unsatisfied range error = %v", err)
	}
	// A range satisfied by the default requests the default.
	p, err := makePlan(t, []string{"node", "x.js"}, map[string]string{"package.json": `{"engines":{"node":">=22"}}`})
	if err != nil || requestFor(p, toolenv.Node) != defaultNodeVersion {
		t.Fatalf("satisfied range plan = %v, %v", p, err)
	}
}

func TestEntryHostNodeCompatibilityTracksDeclaredVersion(t *testing.T) {
	// Through the production normal entry, an exact three-part declaration
	// keeps the shared #1021 exact-pin rule (a newer host patch is not the
	// pin), while a short declaration is a compatibility line that accepts
	// a stable host on the same line and rejects a different major.
	t.Run("exact-pin-refuses-newer-host-patch", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := filepath.Join(base, "hostbin")
		writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.1\n")
		t.Setenv("PATH", hostBin)
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		release := publishFamilyRelease(t, root, toolenv.Node, "26.13.0", map[string]string{
			"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; fi\n",
		})
		var got toolenv.Spec
		stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			got = spec
			return &provision.Installation{Dir: release}, nil
		})
		tk, wt, tmp := unitToolchainTeam(t, cachePath)
		writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if got != (toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}) {
			t.Fatalf("Acquire spec = %+v, want exact pin Node 26.13.0", got)
		}
		if want := filepath.Join(toolenv.BinDir(release), "node"); res.Launch[0] != want {
			t.Fatalf("exact pin launch = %q, want managed %q", res.Launch[0], want)
		}
		if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceManaged || res.Selections[0].Version != "26.13.0" {
			t.Fatalf("exact pin selection = %+v", res.Selections)
		}
	})

	t.Run("line-reuses-same-line-host", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := filepath.Join(base, "hostbin")
		writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.1\n")
		t.Setenv("PATH", hostBin)
		acquired := false
		stubProvision(t, func(context.Context, gocache.Layout, toolenv.Spec) (*provision.Installation, error) {
			acquired = true
			return nil, errors.New("compatible host node line must be reused")
		})
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "26\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if acquired {
			t.Fatal("compatible host 26.13.1 must satisfy compatibility line 26")
		}
		if want := filepath.Join(hostBin, "node"); res.Launch[0] != want {
			t.Fatalf("host node launch = %q, want %q", res.Launch[0], want)
		}
		if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost || res.Selections[0].Version != "26" || res.Selections[0].ActualVersion != "26.13.1" {
			t.Fatalf("line host selection = %+v", res.Selections)
		}
	})

	t.Run("different-major-exact-pin-provisions", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := filepath.Join(base, "hostbin")
		writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.1\n")
		t.Setenv("PATH", hostBin)
		cachePath := filepath.Join(base, "go-build")
		root := ensureToolsLayout(t, cachePath)
		release := publishFamilyRelease(t, root, toolenv.Node, "24.4.0", map[string]string{
			"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v24.4.0; fi\n",
		})
		var got toolenv.Spec
		stubProvision(t, func(_ context.Context, _ gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
			got = spec
			return &provision.Installation{Dir: release}, nil
		})
		tk, wt, tmp := unitToolchainTeam(t, cachePath)
		writeTextFile(t, filepath.Join(wt, ".node-version"), "24.4.0\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if got != (toolenv.Spec{Tool: toolenv.Node, Version: "24.4.0"}) {
			t.Fatalf("Acquire spec = %+v, want Node 24.4.0", got)
		}
		if want := filepath.Join(toolenv.BinDir(release), "node"); res.Launch[0] != want {
			t.Fatalf("managed node launch = %q, want %q", res.Launch[0], want)
		}
	})
}

// TestEntryRealProvisionFamilies drives the production configured-check
// entry against the real official-source provision.Acquire for JDK 21,
// Python 3.12 + pnpm 10.34.10 + Node.js 26.13.0, with project inputs shaped
// like the MamaMate and ClickVibe samples. It is gated like the existing
// #1019 real provision tests because it downloads official distributions:
//
//	CV_TOOLENTRY_REAL_PROVISION=1 go test ./internal/team -run '^TestEntryRealProvisionFamilies$' -v -count=1
//
// Actual execution: real javac compile + java run, real Python script
// execution, real Node/npm for apps/web, real pnpm 10.34.10 under the
// selected managed Node, and a Gradle Wrapper fixture (not a full Gradle
// build) that runs the real selected java and python3 under its preserved
// wrapper argv.
func TestEntryRealProvisionFamilies(t *testing.T) {
	base, cachePath := realProvisionTestBase(t)
	clearToolchainTestEnv(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	wt := filepath.Join(base, "work")
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"private":true,"packageManager":"pnpm@10.34.10"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "build.gradle"), testGradleBuild, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "Main.java"), `public class Main {
    public static void main(String[] args) {
        System.out.println("entry-jdk-ok " + System.getProperty("java.version"));
    }
}
`, 0o644)
	writeTextFile(t, filepath.Join(wt, "scripts", "prepare-poster-fonts.py"), "import sys\nprint('entry-python-ok %d.%d.%d' % sys.version_info[:3])\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web", "package.json"), `{"name":"web","private":true}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web", "package-lock.json"), `{"lockfileVersion":3}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web-admin-dashboard", "package.json"), `{"name":"dashboard","private":true,"scripts":{"probe":"node probe.js"}}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "web-admin-dashboard", "probe.js"), "console.log('entry-pnpm-node=' + process.version)\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "apps", "server", "gradlew"), `#!/bin/sh
echo "gradlew-args=$*"
echo "java_home=$JAVA_HOME"
java -version 2>&1
python3 --version
`, 0o755)

	tk := &team{dir: filepath.Join(base, "claim"), cachePath: cachePath, sink: &memSink{}}
	defer tk.releaseCacheLease()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	seq := 0
	run := func(name string, argv []string) (string, checkReport) {
		t.Helper()
		seq++
		journal := &capturingJournal{}
		ident := EvidenceIdent{Kind: EvidenceCheck, Session: "real-families", Member: "@checks", Seq: seq}
		meta := normalCheckMeta(t, wt, 0, argv)
		out, err := tk.runCheckEvidence(ctx, argv, wt, journal, ident, meta)
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", name, err, out)
		}
		if len(journal.reports) != 1 {
			t.Fatalf("%s evidence reports = %d, want 1", name, len(journal.reports))
		}
		t.Logf("%s output:\n%s", name, out)
		return out, journal.reports[0]
	}

	// Real JDK: compile and run via bare javac/java in the declared project
	// directory (effective cwd apps/server reads build.gradle JDK 21).
	run("real javac", []string{"sh", "-c", "cd apps/server && javac -d out Main.java"})
	javaOut, javaReport := run("real java", []string{"sh", "-c", "cd apps/server && java -cp out Main"})
	if !strings.Contains(javaOut, "entry-jdk-ok 21.") {
		t.Fatalf("real java output missing entry-jdk-ok 21.x: %s", javaOut)
	}
	if len(javaReport.Tools) == 0 || javaReport.Tools[0].Tool != "jdk" || javaReport.Tools[0].Source != execprep.SourceManaged {
		t.Fatalf("real java tool selection = %+v, want managed JDK", javaReport.Tools)
	}

	// Real Python script execution.
	pyOut, pyReport := run("real python", []string{"python3", "scripts/prepare-poster-fonts.py"})
	if !strings.Contains(pyOut, "entry-python-ok 3.12.") {
		t.Fatalf("real python output missing entry-python-ok 3.12.x: %s", pyOut)
	}
	if len(pyReport.Tools) != 1 || pyReport.Tools[0].Tool != "python" || pyReport.Tools[0].Source != execprep.SourceManaged {
		t.Fatalf("real python tool selection = %+v, want managed Python", pyReport.Tools)
	}

	// ClickVibe apps/web npm uses the root Node declaration and its own
	// directory entry, never the root pnpm declaration.
	npmOut, npmReport := run("real web npm", []string{"sh", "-c", "cd apps/web && npm --version"})
	if strings.TrimSpace(npmOut) == "" {
		t.Fatal("real web npm --version returned nothing")
	}
	if len(npmReport.Tools) != 1 || npmReport.Tools[0].Tool != "node" || npmReport.Tools[0].Source != execprep.SourceManaged || npmReport.Tools[0].NPM == "" {
		t.Fatalf("real web npm tool selection = %+v, want managed Node with companion npm evidence", npmReport.Tools)
	}

	// MamaMate pnpm 10.34.10 runs under the selected Node 26.13.0.
	pnpmOut, pnpmReport := run("real pnpm version", []string{"sh", "-c", "cd apps/web-admin-dashboard && pnpm --version"})
	if got := strings.TrimSpace(pnpmOut); got != "10.34.10" {
		t.Fatalf("real pnpm --version = %q, want 10.34.10", got)
	}
	pnpmTools := map[string]checkToolFact{}
	for _, tool := range pnpmReport.Tools {
		pnpmTools[tool.Tool] = tool
	}
	if nodeTool := pnpmTools["node"]; nodeTool.Source != execprep.SourceManaged || nodeTool.Version != "26.13.0" || nodeTool.NPM == "" {
		t.Fatalf("real pnpm Node selection = %+v, want managed Node 26.13.0 with npm evidence", nodeTool)
	}
	if pnpmTool := pnpmTools["pnpm"]; pnpmTool.Source != execprep.SourceManaged || pnpmTool.Version != "10.34.10" {
		t.Fatalf("real pnpm selection = %+v, want managed pnpm 10.34.10", pnpmTool)
	}
	scriptOut, _ := run("real pnpm script", []string{"sh", "-c", "cd apps/web-admin-dashboard && pnpm run probe"})
	if !strings.Contains(scriptOut, "entry-pnpm-node=v26.13.0") {
		t.Fatalf("real pnpm package script did not run under selected Node 26.13.0:\n%s", scriptOut)
	}

	// Gradle Wrapper fixture: preserved argv + real selected JDK/Python on
	// PATH/JAVA_HOME. This is a lightweight wrapper fixture, not a full
	// Gradle build.
	gradleOut, gradleReport := run("gradle wrapper fixture", []string{"sh", "-c", "cd apps/server && ./gradlew test"})
	for _, want := range []string{"gradlew-args=test", "openjdk version \"21.", "Python 3.12."} {
		if !strings.Contains(gradleOut, want) {
			t.Fatalf("wrapper fixture output missing %q:\n%s", want, gradleOut)
		}
	}
	gradleTools := map[string]bool{}
	for _, tool := range gradleReport.Tools {
		if tool.Source == execprep.SourceManaged {
			gradleTools[tool.Tool] = true
		}
	}
	if !gradleTools["jdk"] || !gradleTools["python"] {
		t.Fatalf("gradle wrapper tools = %+v, want managed jdk and python", gradleReport.Tools)
	}

	// Inspect the exact published releases and prove reuse: one release per
	// family, exact manifests, and the same JDK release on a second java run.
	root := gocache.ToolsLayout(cachePath).Path
	releaseDirs := func(tool toolenv.Tool) []string {
		t.Helper()
		family := filepath.Join(root, gocache.ToolchainTopDir, string(tool), runtime.GOOS+"-"+runtime.GOARCH)
		entries, err := os.ReadDir(family)
		if err != nil {
			t.Fatalf("list %s releases: %v", tool, err)
		}
		var out []string
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".staging-") {
				out = append(out, e.Name())
			}
		}
		sort.Strings(out)
		return out
	}
	for _, tool := range []toolenv.Tool{toolenv.JDK, toolenv.Python, toolenv.Node, toolenv.Pnpm} {
		versions := releaseDirs(tool)
		if len(versions) != 1 {
			t.Fatalf("%s releases = %v, want one exact published release", tool, versions)
		}
		spec := toolenv.Spec{Tool: tool, Version: versions[0]}
		dir := toolenv.HostDir(root, spec)
		if err := toolenv.Validate(dir, spec, runtime.GOOS, runtime.GOARCH); err != nil {
			t.Fatalf("%s release %s invalid: %v", tool, versions[0], err)
		}
		m, err := toolenv.ReadManifest(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("published %s=%s dir=%s", tool, m.Version, dir)
	}
	jdkBefore := releaseDirs(toolenv.JDK)
	run("real java reuse", []string{"sh", "-c", "cd apps/server && java -cp out Main"})
	if jdkAfter := releaseDirs(toolenv.JDK); strings.Join(jdkAfter, ",") != strings.Join(jdkBefore, ",") {
		t.Fatalf("second java run changed published JDK releases: before=%v after=%v", jdkBefore, jdkAfter)
	}
	// The pnpm release is exactly the declared 10.34.10; Python satisfies 3.12.
	if got := releaseDirs(toolenv.Pnpm); len(got) != 1 || got[0] != "10.34.10" {
		t.Fatalf("pnpm releases = %v, want exact 10.34.10", got)
	}
	if name := releaseDirs(toolenv.Node); len(name) != 1 || name[0] != "26.13.0" {
		t.Fatalf("node releases = %v, want exact 26.13.0", name)
	}
}
