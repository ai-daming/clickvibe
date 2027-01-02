package team

// Entry-wave tests for #1030, host-only per #1222: bare javac/java,
// python/python3, pnpm with its selected Node, npm/npx on the selected
// Node, the preserved Gradle Wrapper plus its JDK/Python declarations, and
// the cv_exec worker entry. Every fixture is a fake host toolchain on the
// controlled PATH; nothing is downloaded and no managed supply exists
// behind a command. Missing tools are bounded pre-start gaps naming the
// Runner's toolchain_paths configuration and the project's declared
// checks.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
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

// publishFamilyFixture writes a fake host distribution directory for one
// family: the given bin entries live directly in dir, the way a trusted
// development-tool directory carries them. The returned dir is the JDK
// home / tool root a selection derives JAVA_HOME and read grants from.
func publishFamilyFixture(t *testing.T, base, name string, entries map[string]string) string {
	t.Helper()
	dir := filepath.Join(base, name)
	for entry, body := range entries {
		writeHostTool(t, dir, entry, body)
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

func TestEntryBareJavacAndJavaUsesVerifiedHostJDK(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := canonicalFixtureDir(t)
	jdk := publishFamilyFixture(t, base, "jdk-21", map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
		"javac": "#!/bin/sh\necho 'javac 21.0.5'\necho javac-fixture:$JAVA_HOME\n",
	})
	t.Setenv("PATH", jdk)
	tk, wt, tmp := unitToolchainTeam(t, "")
	writeTextFile(t, filepath.Join(wt, "build.gradle"), testGradleBuild, 0o644)

	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "-d", "out", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	wantEntry := filepath.Join(jdk, "javac")
	if launch[0] != wantEntry {
		t.Fatalf("javac launch entry = %q, want %q", launch[0], wantEntry)
	}
	if got := strings.Join(launch[1:], " "); got != "-d out Main.java" {
		t.Fatalf("javac arguments changed: %q", got)
	}
	realJDK, err := filepath.EvalSymlinks(jdk)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || v != realJDK {
		t.Fatalf("JAVA_HOME = %q (%v), want the host JDK home %q", v, ok, realJDK)
	}

	// Bare java follows the same selected host JDK and keeps its args.
	launch, _, closeJava, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeJava()
	if want := filepath.Join(jdk, "java"); launch[0] != want {
		t.Fatalf("java launch entry = %q, want %q", launch[0], want)
	}
}

func TestEntryJREOnlyHostRejected(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	jre := publishFamilyFixture(t, base, "jre-21", map[string]string{
		"java": "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
	})
	t.Setenv("PATH", jre)
	tk, wt, tmp := unitToolchainTeam(t, "")

	if _, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil); err == nil {
		closeFn()
		t.Fatal("a JRE-only host must not satisfy the JDK entry")
	} else {
		closeFn()
		if !strings.Contains(err.Error(), "javac") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("JRE refusal must name javac and the toolchain_paths repair, got %v", err)
		}
	}
	if _, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "Main.java"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil); err == nil {
		closeFn()
		t.Fatal("javac on a JRE-only host must fail")
	} else {
		closeFn()
		if !strings.Contains(err.Error(), "javac") {
			t.Fatalf("javac refusal must name the missing compiler, got %v", err)
		}
	}
}

func TestEntryHostJDKCompatibilityAndJRERefused(t *testing.T) {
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
	tk, wt, tmp := unitToolchainTeam(t, "")
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"javac", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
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

	// Host JRE (java without javac): not a full JDK, so the command is a
	// bounded pre-start gap — nothing is downloaded behind it.
	if err := os.Remove(filepath.Join(hostBin, "javac")); err != nil {
		t.Fatal(err)
	}
	tk2, wt2, tmp2 := unitToolchainTeam(t, "")
	_, _, close2, err := tk2.toolchainEnv(context.Background(), []string{"java", "-version"}, wt2, tmp2, []string{"TMPDIR=" + tmp2}, nil)
	close2()
	if err == nil {
		t.Fatal("a host JRE without javac must not satisfy the JDK entry")
	}
	if !strings.Contains(err.Error(), "javac") || !strings.Contains(err.Error(), "toolchain_paths") {
		t.Fatalf("JRE host gap must name javac and the toolchain_paths repair, got %v", err)
	}
}

func TestEntryPythonVersionAndHostCompatibility(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	hostBin := filepath.Join(base, "hostbin")
	writeHostTool(t, hostBin, "python3", "#!/bin/sh\necho 'Python 3.14.4'\n")
	t.Setenv("PATH", hostBin)
	tk, wt, tmp := unitToolchainTeam(t, "")
	writeTextFile(t, filepath.Join(wt, "script.py"), "print('ok')\n", 0o644)
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"python3", "script.py"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(hostBin, "python3"); launch[0] != want {
		t.Fatalf("host python3 launch = %q, want %q", launch[0], want)
	}
	if strings.Join(launch[1:], " ") != "script.py" {
		t.Fatalf("python args changed: %v", launch)
	}
	if len(add) != 0 {
		t.Fatalf("undeclared host Python should need no env additions, got %v", add)
	}

	// An explicit .python-version pins the request: the host 3.14.4 does
	// not satisfy the 3.12 line, so the command is a typed gap naming the
	// declared version and the repair paths — nothing is downloaded.
	writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12\n", 0o644)
	_, _, close2, err := tk.toolchainEnv(context.Background(), []string{"python", "script.py"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	close2()
	if err == nil {
		t.Fatal("host Python 3.14.4 must not satisfy the declared 3.12 line")
	}
	for _, want := range []string{"python", "3.12", "toolchain_paths"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("python gap missing %q: %v", want, err)
		}
	}
}

func TestEntryPnpmSelectedNodeAndHostOrRefused(t *testing.T) {
	clearToolchainTestEnv(t)
	base := t.TempDir()
	hostBin := filepath.Join(base, "hostbin")
	writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.0\n")
	// The host pnpm probe must run with the selected Node first on PATH.
	writeHostTool(t, hostBin, "pnpm", "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 10.34.10\n")
	t.Setenv("PATH", hostBin)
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

	// A host pnpm at a different exact version does not satisfy the
	// declared packageManager pin: the command is a typed gap naming the
	// declared version and the repair paths — no supply exists behind it.
	writeHostTool(t, hostBin, "pnpm", "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 10.0.0\n")
	_, _, close2, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "typecheck"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	close2()
	if err == nil {
		t.Fatal("host pnpm 10.0.0 must not satisfy the declared 10.34.10 pin")
	}
	for _, want := range []string{"pnpm", "10.34.10", "toolchain_paths"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("pnpm gap missing %q: %v", want, err)
		}
	}
}

func TestEntryPnpmResolvesNodeBeforePnpm(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	// Node and pnpm live in separate trusted directories: the pnpm probe
	// and launcher must find the selected Node through PATH, never through
	// an incidental lookup.
	nodeBin := publishFamilyFixture(t, base, "node-26", map[string]string{
		"node": "#!/bin/sh\necho v26.13.0\n",
		"npm":  "#!/bin/sh\necho npm-release\n",
	})
	pnpmBin := publishFamilyFixture(t, base, "pnpm-bin", map[string]string{
		"pnpm": "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 10.34.10\n",
	})
	t.Setenv("PATH", pnpmBin+string(os.PathListSeparator)+nodeBin)
	tk, wt, tmp := unitToolchainTeam(t, "")
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
	writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "typecheck"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if want := filepath.Join(pnpmBin, "pnpm"); launch[0] != want {
		t.Fatalf("launch = %q, want %q", launch[0], want)
	}
	path, _ := toolEnvLookup(add, "PATH")
	if !strings.Contains(path, nodeBin) {
		t.Fatalf("pnpm task PATH must carry the selected Node bin %q: %q", nodeBin, path)
	}
}

func TestEntryWebSubdirNpmUsesNodeNotRootPnpm(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	nodeBin := publishFamilyFixture(t, base, "node-26", map[string]string{
		"node": "#!/bin/sh\necho v26.13.0\n",
		"npm":  "#!/bin/sh\necho npm:$*\n",
		"npx":  "#!/bin/sh\necho npx:$*\n",
	})
	t.Setenv("PATH", nodeBin)
	tk, wt, tmp := unitToolchainTeam(t, "")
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
	if strings.Join(res.Launch, "\x00") != strings.Join(argv, "\x00") {
		t.Fatalf("sh -c launch argv must stay the exact original, got %v want %v", res.Launch, argv)
	}
	if path, ok := toolEnvLookup(res.Additions, "PATH"); !ok || !strings.HasPrefix(path, nodeBin+string(os.PathListSeparator)) {
		t.Fatalf("selected Node bin must lead PATH, got %q", path)
	}
	if _, ok := toolEnvLookup(res.Additions, "JAVA_HOME"); ok {
		t.Fatalf("npm entry must not receive JAVA_HOME: %v", res.Additions)
	}
	if len(res.Selections) != 1 || res.Selections[0].Tool != toolenv.Node {
		t.Fatalf("npm entry selection = %+v, want the Node family only", res.Selections)
	}
	if sel := res.Selections[0]; sel.Version != "26.13.0" || sel.Source != execprep.SourceHost || sel.Entry != filepath.Join(nodeBin, "npm") {
		t.Fatalf("npm entry selection = %+v, want host Node 26.13.0 launching npm", sel)
	}
}

func TestEntryGradleWrapperPreservesArgvAndSuppliesJDKPython(t *testing.T) {
	clearToolchainTestEnv(t)
	t.Setenv("PATH", emptyHostPath(t))
	base := t.TempDir()
	jdkBin := publishFamilyFixture(t, base, "jdk-21", map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
		"javac": "#!/bin/sh\necho 'javac 21.0.5'\n",
	})
	pyBin := publishFamilyFixture(t, base, "py-3124", map[string]string{
		"python3": "#!/bin/sh\necho python-3.12.4\n",
	})
	t.Setenv("PATH", jdkBin+string(os.PathListSeparator)+pyBin)
	tk, wt, tmp := unitToolchainTeam(t, "")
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
	realJDK, err := filepath.EvalSymlinks(jdkBin)
	if err != nil {
		t.Fatal(err)
	}
	if home, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || home != realJDK {
		t.Fatalf("JAVA_HOME = %q (%v), want %q", home, ok, realJDK)
	}
	path, ok := toolEnvLookup(add, "PATH")
	if !ok || strings.Index(path, jdkBin) > strings.Index(path, pyBin) || strings.Contains(path, pyBin+"/x") {
		t.Fatalf("wrapper PATH = %q (%v), want the selected JDK bin before the selected Python bin", path, add)
	}

	// --version does not trigger processResources, so Python is not pulled:
	// the launch env carries only the JDK fixture directory.
	argvVersion := []string{"sh", "-c", "cd apps/server && ./gradlew --version"}
	launch, add, close2, err := tk.toolchainEnv(context.Background(), argvVersion, wt, tmp, []string{"PATH=" + jdkBin, "TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer close2()
	path2, _ := toolEnvLookup(add, "PATH")
	if strings.Contains(path2, pyBin) {
		t.Fatalf("--version must not pull Python onto PATH: %q", path2)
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
	useRealSandboxProbe(t)
	base := canonicalFixtureDir(t)
	jdkBin := publishFamilyFixture(t, base, "jdk-21", map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"21.0.5\" 2025-04-15' >&2\n",
		"javac": "#!/bin/sh\necho 'javac 21.0.5'\n",
	})
	pyBin := publishFamilyFixture(t, base, "py-3124", map[string]string{
		"python3": "#!/bin/sh\necho python-3.12.4\n",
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
	tk := &team{dir: filepath.Join(base, "claim"), sink: &memSink{}}
	tk.job.ToolchainDirs = &protocol.ToolchainDirs{Dirs: []string{jdkBin, pyBin}}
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
		"java_home=" + jdkBin,
		"java=" + filepath.Join(jdkBin, "java"),
		"python=" + filepath.Join(pyBin, "python3"),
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
	useRealSandboxProbe(t)
	base := t.TempDir()
	nodeBin := publishFamilyFixture(t, base, "node-26", map[string]string{
		"node": "#!/bin/sh\nif [ \"$1\" = --version ]; then echo v26.13.0; exit 0; fi\necho worker-entry-node-ok:$*\n",
	})
	t.Setenv("PATH", nodeBin+string(os.PathListSeparator)+"/usr/bin:/bin")
	wt := filepath.Join(base, "work")
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "check.js"), "console.log('x')\n", 0o644)
	tk := &team{dir: filepath.Join(base, "claim"), sink: &memSink{}}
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
		t.Fatalf("worker command did not run the selected Node:\n%s", out)
	}
}

func TestEntryConflictsAndMissingGaps(t *testing.T) {
	t.Run("conflict-reported-before-any-selection", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		tk, wt, tmp := unitToolchainTeam(t, "")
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
	})

	t.Run("missing-host-names-tool-and-recovery", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"packageManager":"pnpm@10.34.10"}`, 0o644)
		writeTextFile(t, filepath.Join(wt, "pnpm-lock.yaml"), "lockfileVersion: 9\n", 0o644)
		writeTextFile(t, filepath.Join(wt, ".python-version"), "3.12.4\n", 0o644)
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
				t.Fatalf("%v: expected a missing-tool gap", tc.argv)
			}
			wantTool := tc.tool
			if wantTool == "jdk" {
				wantTool = "java"
			}
			for _, want := range []string{wantTool, "toolchain_paths"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("%v error missing %q: %v", tc.argv, want, err)
				}
			}
		}
	})

	t.Run("pnpm-without-declaration-uses-actual-host", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := publishFamilyFixture(t, base, "pnpm-bin", map[string]string{
			"node": "#!/bin/sh\necho v26.13.0\n",
			"pnpm": "#!/bin/sh\n[ \"$(node --version)\" = \"v26.13.0\" ] || exit 1\necho 9.7.1\n",
		})
		t.Setenv("PATH", hostBin)
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"x"}`, 0o644)
		launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "install"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer closeFn()
		// No packageManager declaration: the actual host pnpm is the
		// choice (#1222); no version is invented and nothing is refused.
		if want := filepath.Join(hostBin, "pnpm"); launch[0] != want {
			t.Fatalf("launch = %q, want the actual host pnpm %q", launch[0], want)
		}
	})

	t.Run("pnpm-without-declaration-and-without-host-is-a-gap", func(t *testing.T) {
		clearToolchainTestEnv(t)
		t.Setenv("PATH", emptyHostPath(t))
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, "package.json"), `{"name":"x"}`, 0o644)
		_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"pnpm", "install"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
		closeFn()
		if err == nil || !strings.Contains(err.Error(), "pnpm") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("pnpm without declaration or host must be a toolchain_paths gap, got %v", err)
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
		// Build-file JDK declarations are no longer parsed (#1222): the JDK
		// request is undeclared and the actual host JDK is the choice.
		{"jdk-build-file-no-longer-guessed", []string{"javac", "A.java"}, map[string]string{"build.gradle": `java { sourceCompatibility = JavaVersion.toVersion("17") targetCompatibility = JavaVersion.toVersion("17") }`}, toolenv.JDK, ""},
		{"jdk-gradle-no-companion-inference", []string{"javac", "A.java"}, map[string]string{"build.gradle": testGradleBuild}, toolenv.JDK, ""},
		{"python-pin-1", []string{"python3", "s.py"}, map[string]string{".python-version": "3.12.4\n"}, toolenv.Python, "3.12.4"},
		{"python-pin-2", []string{"python3", "s.py"}, map[string]string{".python-version": "3.13.1\n"}, toolenv.Python, "3.13.1"},
		// The interpreter name itself is the declared fact: a bare python3
		// command stays on the compatibility line "3" (any stable host 3).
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

	// A Node range-only declaration keeps the ranges as deterministic
	// constraints on the concrete host instead of collapsing to a default
	// release (#1222).
	p, err := makePlan(t, []string{"node", "x.js"}, map[string]string{"package.json": `{"engines":{"node":">=27"}}`})
	if err != nil {
		t.Fatalf("range-only declaration must not fail planning: %v", err)
	}
	if r := p.byTool[toolenv.Node]; r == nil || r.request != "" || len(r.ranges) != 1 || r.ranges[0] != ">=27" {
		t.Fatalf("range-only node requirement = %+v, want empty request with the >=27 constraint", r)
	}
	// A declaration whose ranges cannot live on any declared line stays an
	// explicit conflict, never a silent side choice (checkenv names the
	// provably disjoint facts).
	if _, err := makePlan(t, []string{"node", "x.js"}, map[string]string{".node-version": "22\n", "package.json": `{"engines":{"node":">=27"}}`}); err == nil || !strings.Contains(err.Error(), "conflict") {
		t.Fatalf("disjoint line/range error = %v", err)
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
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "26.13.0\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err == nil {
			res.Close()
			t.Fatal("host 26.13.1 must not satisfy the exact pin 26.13.0")
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || missing.Tool != "node" {
			t.Fatalf("exact pin refusal must be the typed node gap, got %v", err)
		}
		if !strings.Contains(err.Error(), "26.13.0") {
			t.Fatalf("refusal must name the declared pin, got %v", err)
		}
	})

	t.Run("line-reuses-same-line-host", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := filepath.Join(base, "hostbin")
		writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.1\n")
		t.Setenv("PATH", hostBin)
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "26\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err != nil {
			t.Fatal(err)
		}
		defer res.Close()
		if want := filepath.Join(hostBin, "node"); res.Launch[0] != want {
			t.Fatalf("host node launch = %q, want %q", res.Launch[0], want)
		}
		if len(res.Selections) != 1 || res.Selections[0].Source != execprep.SourceHost || res.Selections[0].Version != "26" || res.Selections[0].ActualVersion != "26.13.1" {
			t.Fatalf("line host selection = %+v", res.Selections)
		}
	})

	t.Run("different-major-exact-pin-is-a-gap", func(t *testing.T) {
		clearToolchainTestEnv(t)
		base := t.TempDir()
		hostBin := filepath.Join(base, "hostbin")
		writeHostTool(t, hostBin, "node", "#!/bin/sh\necho v26.13.1\n")
		t.Setenv("PATH", hostBin)
		tk, wt, tmp := unitToolchainTeam(t, "")
		writeTextFile(t, filepath.Join(wt, ".node-version"), "24.4.0\n", 0o644)
		res, err := prepareEntryNormal(context.Background(), tk, []string{"node", "x.js"}, wt, tmp, []string{"TMPDIR=" + tmp})
		if err == nil {
			res.Close()
			t.Fatal("host 26.13.1 must not satisfy the exact pin 24.4.0")
		}
		var missing *execprep.MissingError
		if !errors.As(err, &missing) || !strings.Contains(err.Error(), "24.4.0") || !strings.Contains(err.Error(), "toolchain_paths") {
			t.Fatalf("different-major pin gap must name the declaration and the repair, got %v", err)
		}
	})
}
