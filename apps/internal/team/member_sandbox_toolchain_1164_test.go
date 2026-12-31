package team

// Member sandbox toolchain acceptance tests for issue #1164: a repository
// whose project.checks name no build command (git diff --check only) but
// whose declaration files declare a JDK (nested Gradle build files, Gradle
// wrapper) must still resolve a managed JDK for member sandbox launches,
// with PATH/JAVA_HOME supplied, the shared tool cache refused as
// task-writable, a second task on the same Runner reusing the published
// release without re-downloading, and declaration/supply failures
// producing bounded diagnostics that never block unrelated commands.
//
// Evidence layers (stated per test):
//   - Real Acquire: every JDK acquisition below drives the production
//     provisionAcquire seam delegating to provision.Acquire itself; the
//     releases are pre-published fixture JDKs (controlled supply fixture:
//     real shell executables whose java compiles an artifact javac writes
//     and whose run executes that artifact), so the offline reuse,
//     manifest and completeness validation of the real supply path is
//     exercised without network. A re-download attempt would fail these
//     tests: the pre-published release directory makes real Acquire
//     refuse to overwrite instead of downloading.
//   - The member model-CLI launch boundary that should derive these
//     families from declarations alone (wave 2) does not exist yet in
//     this base: the launch preparation below runs through the existing
//     per-command entry (toolchainEnv, the same preparation execution.go
//     composes sandboxCommandReadOnly from). The declaration source is
//     proven through checkenv.DiscoverDeclarations. Full member-launch
//     integration and the Docker availability fact are unverified here;
//     the Docker fact seam is explicitly recorded as absent by
//     Test1164DockerEnvironmentFactSeamAbsentOnBase below.
//   - REAL ISOLATION IS NOT CLAIMED HERE. The tests in this file prove
//     toolchain content and preparation; when the host denies
//     sandbox-exec they log "sandbox boundary NOT exercised here" and
//     still pass because the boundary itself is out of scope for them.
//     The host-file isolation assertions (write into a host path from
//     inside the sandbox, then read the file back unchanged) live in
//     member_sandbox_toolchain_1164_accept_test.go behind the
//     CV1164_SANDBOX_ACCEPT gate: they probe the boundary first and FAIL
//     explicitly on a host that denies sandbox-exec, so a rerun outside
//     a real sandbox can never satisfy the isolation assertion.

import (
	"context"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
	"github.com/ai-daming/clickvibe/apps/internal/gocache"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv/provision"
)

// acceptGate is the environment gate separating the always-runnable unit
// tests in this file from the truly restricted acceptance tests in
// member_sandbox_toolchain_1164_accept_test.go: the latter assert the real
// sandbox boundary and must fail loudly on a host that denies it instead
// of passing a fallback run.
const acceptGate = "CV1164_SANDBOX_ACCEPT"

// stagingPrefix mirrors provision's staging prefix: reuse must leave none.
const test1164StagingPrefix = ".toolchain-staging-"

// countAcquire wraps the production supply seam with a counter while
// delegating to the real provision.Acquire: every launch prepares through
// the genuine cache-first supply path, and the counter proves how many
// task launches asked for a release.
func countAcquire(t *testing.T) *int {
	t.Helper()
	calls := 0
	saved := provisionAcquire
	provisionAcquire = func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		calls++
		return provision.Acquire(ctx, layout, spec)
	}
	t.Cleanup(func() { provisionAcquire = saved })
	return &calls
}

// publishFixtureJDK writes a complete fixture JDK release (bin/java,
// bin/javac, manifest) for the exact version. java handles `-version` and
// executes the class file given as its first argument; javac writes an
// artifact into the -d directory. Real executables, controlled content.
func publishFixtureJDK(t *testing.T, root, version string) string {
	t.Helper()
	spec := toolenv.Spec{Tool: toolenv.JDK, Version: version}
	dir := toolenv.HostDir(root, spec)
	bin := toolenv.BinDir(dir)
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	java := "#!/bin/sh\n" +
		`if [ "$1" = "-version" ]; then echo 'openjdk version "` + version + `"'; exit 0; fi` + "\n" +
		`if [ -f "$1" ]; then cat "$1"; exit 0; fi` + "\n" +
		"echo \"fixture java unexpected args: $*\" >&2; exit 1\n"
	javac := "#!/bin/sh\n" +
		`if [ "$1" = "-d" ]; then mkdir -p "$2" && printf 'compiled by fixture javac ` + version + `\n' > "$2/Probe.class"; exit 0; fi` + "\n" +
		"exit 1\n"
	for name, body := range map[string]string{"java": java, "javac": javac} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := toolenv.WriteManifest(dir, toolenv.Manifest{Tool: toolenv.JDK, Version: version, OS: runtime.GOOS, Arch: runtime.GOARCH}); err != nil {
		t.Fatal(err)
	}
	return dir
}

// gradleDeclModule is a Gradle build file whose only Java version pin is a
// literal toolchain declaration: exactly the mamamate shape of issue #1164.
const gradleDeclModule = "plugins { id 'java' }\n" +
	"java { toolchain { languageVersion = JavaLanguageVersion.of(21) } }\n" +
	"tasks.processResources { doLast { } }\n"

// writeGitOnlyChecksWorktree lays out a repository whose project.checks
// are `git diff --check` only (no build command anywhere) and whose JDK
// requirement lives solely in declaration files: a nested Gradle module
// with a toolchain pin and a wrapper. checkenv sees only these files —
// project.checks never enters declaration derivation.
func writeGitOnlyChecksWorktree(t *testing.T, root string) string {
	t.Helper()
	mod := filepath.Join(root, "apps", "server")
	if err := os.MkdirAll(filepath.Join(mod, "gradle", "wrapper"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A second module declares the JDK family through a bare wrapper with no
	// version at all: it must stay an explicit unknown, never a silent
	// default.
	if err := os.MkdirAll(filepath.Join(root, "apps", "cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "apps", "cli", "gradlew"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"apps/server/build.gradle":                             gradleDeclModule,
		"apps/server/gradlew":                                  "#!/bin/sh\n",
		"apps/server/gradle/wrapper/gradle-wrapper.properties": "distributionUrl=gradle\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return mod
}

// Test1164GitOnlyChecksWorktreeDeclaresNestedGradleJDK proves the
// declaration source of the member-launch assembly: with project.checks
// carrying no build command, DiscoverDeclarations still derives a hard
// JDK 21 fact from the nested Gradle toolchain pin, and a Gradle project
// without any pin stays an explicit unknown (never a silent default).
func Test1164GitOnlyChecksWorktreeDeclaresNestedGradleJDK(t *testing.T) {
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)

	s := checkenv.DiscoverDeclarations(context.Background(), newWorktreeReader(wt))
	var sawHard bool
	for _, f := range s.Facts {
		if f.Tool == "jdk" && f.Kind == checkenv.FactHard && f.Constraint == "21" && s.Entries[f.Origin.Entry].Dir == "apps/server" {
			sawHard = true
		}
	}
	var sawWrapperUnknown bool
	for _, u := range s.Unknowns {
		if u.Tool == "jdk" && u.Cause == checkenv.UnknownMissing && u.Origin.File == filepath.Join("apps", "cli", "gradlew") {
			sawWrapperUnknown = true
		}
	}
	if !sawHard {
		t.Fatalf("nested Gradle toolchain pin must declare a hard JDK 21 fact, got %+v", s)
	}
	if !sawWrapperUnknown {
		t.Fatalf("the wrapper without its own version must stay an explicit unknown, got %+v", s)
	}
}

// Test1164DeclaredJDKLaunchSuppliesPathJavaHomeAndRunsArtifacts drives the
// member launch preparation for `./gradlew test` in the git-only-checks
// repository with an empty host PATH (no system JDK): the wrapper argv is
// preserved, PATH leads with the managed release bin, JAVA_HOME names the
// release, and the released java/javac actually compile and execute an
// artifact through the sandbox boundary when the platform sandbox tool is
// available (direct exec fallback is recorded as such).
func Test1164DeclaredJDKLaunchSuppliesPathJavaHomeAndRunsArtifacts(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)

	tk, _, tmp := unitToolchainTeam(t, cachePath)
	// The host PATH contains no usable JDK (/usr/bin/java is a shim with no
	// runtime on the acceptance host; on a host without java the PATH probe
	// fails the same way).
	env := []string{"TMPDIR=" + tmp, "PATH=/usr/bin:/bin"}
	launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "test"}, wt, tmp, env, nil)
	if err != nil {
		t.Fatalf("declared JDK launch preparation: %v", err)
	}
	defer closeFn()
	releaseDir := toolenv.HostDir(root, toolenv.Spec{Tool: toolenv.JDK, Version: "21.0.5"})
	if !strings.EqualFold(strings.Join(launch, " "), "./gradlew test") {
		t.Fatalf("wrapper argv must be preserved, got %v", launch)
	}
	path, ok := toolEnvLookup(add, "PATH")
	if !ok || !strings.HasPrefix(path, toolenv.BinDir(releaseDir)+string(os.PathListSeparator)) {
		t.Fatalf("release bin must lead PATH, got %q", path)
	}
	// No usable host JDK: /usr/bin/java resolves but has no runtime, the
	// probe returns no version, and provisioning supplies the release
	// (calls == 1 below proves the host short-circuit did not happen).
	if home, ok := toolEnvLookup(add, "JAVA_HOME"); !ok || filepath.Clean(home) != filepath.Clean(releaseDir) {
		t.Fatalf("JAVA_HOME = %q (found %v), want %q", home, ok, releaseDir)
	}
	// One task launch asked the supply entry once; the release was served
	// from the pre-published cache (any download would be refused by the
	// real Acquire overwrite guard and fail this test).
	if *calls != 1 {
		t.Fatalf("supply entry calls = %d, want 1 for one task launch", *calls)
	}

	finalEnv := append(append([]string{}, env...), add...)
	runJavaToolchain(t, releaseDir, tmp, finalEnv, launch)
}

// runJavaToolchain executes the fixture java/javac of the release through
// the sandbox boundary when available (the real member sandbox entry uses
// the same construction), otherwise directly, and verifies java/javac
// compile and run an artifact.
// runJavaToolchain executes the fixture java/javac of the release through
// the sandbox boundary when available (the real member sandbox entry uses
// the same construction), otherwise directly, and verifies java/javac
// compile and run an artifact. It never asserts host-file isolation: that
// belongs to the gated acceptance tests, which fail loudly when the host
// denies the boundary instead of accepting this direct-exec fallback.
func runJavaToolchain(t *testing.T, releaseDir, tmp string, env, launch []string) {
	t.Helper()
	bin := toolenv.BinDir(releaseDir)
	out := filepath.Join(tmp, "classes")
	run := func(argv []string) string {
		c, waitStarted, sandboxErr := sandboxCommand(context.Background(), argv, tmp, []string{tmp}, env, false)
		if sandboxErr != nil {
			t.Fatalf("sandbox launch construction %v: %v", argv, sandboxErr)
		}
		_ = waitStarted
		outBytes, err := c.CombinedOutput()
		if err != nil && isSandboxDenied(fmt.Errorf("%v %s", err, outBytes)) {
			// This host denies sandbox-exec (sandbox_apply: Operation not
			// permitted): the isolation boundary itself is unexercised in
			// this environment; the toolchain content proof still runs.
			t.Logf("platform sandbox refused by the host (%v: %s); ran %v directly — sandbox boundary NOT exercised here", err, outBytes, argv)
			fallback := exec.Command(argv[0], argv[1:]...)
			fallback.Env = env
			outBytes, err = fallback.CombinedOutput()
		}
		if err != nil {
			t.Fatalf("run %v: %v\n%s", argv, err, outBytes)
		}
		return string(outBytes)
	}
	run([]string{filepath.Join(bin, "javac"), "-d", out})
	run([]string{filepath.Join(bin, "java"), filepath.Join(out, "Probe.class")})
	run([]string{filepath.Join(bin, "java"), "-version"})
}

// isSandboxDenied reports whether the platform sandbox boundary itself is
// denied by the host (as in restricted macOS runners), as opposed to the
// launch construction being wrong.
func isSandboxDenied(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "sandbox_apply") || strings.Contains(msg, "Operation not permitted")
}

// Test1164SharedToolCacheWriteFromTaskEnvIsRefused proves the read-only
// isolation of the shared JDK cache: a task environment pointing a managed
// tool cache directory (GRADLE_USER_HOME, the Gradle home of the very
// module that declared the JDK) inside the release must refuse the launch
// before any download, keeping the toolchain read-only for the task.
func Test1164SharedToolCacheWriteFromTaskEnvIsRefused(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)

	tk, _, tmp := unitToolchainTeam(t, cachePath)
	gradleHome := filepath.Join(releaseDir, "gradle-home")
	if err := os.MkdirAll(gradleHome, 0o755); err != nil {
		t.Fatal(err)
	}
	env := []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t), "GRADLE_USER_HOME=" + gradleHome}
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "test"}, wt, tmp, env, nil)
	closeFn()
	if err == nil || !strings.Contains(err.Error(), "covers the managed release") {
		t.Fatalf("a task-writable GRADLE_USER_HOME inside the managed JDK release must refuse the launch, got %v", err)
	}
	if *calls != 0 {
		t.Fatalf("refusal must happen before any supply call, got %d", *calls)
	}
}

// Test1164SecondMemberTaskReusesCachedJDKRelease proves cross-task reuse
// on one Runner: a second team instance with the same managed cache
// resolves the identical published release without any download (the
// pre-published release makes a re-download attempt fail loudly through
// the real Acquire overwrite guard) and without staging leftovers.
func Test1164SecondMemberTaskReusesCachedJDKRelease(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	writeGitOnlyChecksWorktree(t, wt)
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)
	releaseDir := publishFixtureJDK(t, root, "21.0.5")
	calls := countAcquire(t)

	env := func(tmp string) []string { return []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t)} }
	for i, taskTmp := range []string{filepath.Join(t.TempDir(), "t1"), filepath.Join(t.TempDir(), "t2")} {
		if err := os.MkdirAll(taskTmp, 0o700); err != nil {
			t.Fatal(err)
		}
		tk, _, tmp := unitToolchainTeam(t, cachePath)
		launch, add, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "test"}, wt, tmp, env(tmp), nil)
		if err != nil {
			t.Fatalf("task %d: declared JDK launch: %v", i+1, err)
		}
		closeFn()
		_ = launch
		if path, ok := toolEnvLookup(add, "PATH"); !ok || !strings.HasPrefix(path, toolenv.BinDir(releaseDir)) {
			t.Fatalf("task %d: release bin must lead PATH, got %q", i+1, path)
		}
	}
	if *calls != 2 {
		t.Fatalf("two task launches must ask the supply entry exactly twice, got %d", *calls)
	}
	parent := filepath.Dir(releaseDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	var releaseEntries []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			continue
		}
		if strings.HasPrefix(e.Name(), ".staging-") {
			t.Fatalf("reuse must leave no staging directory, found %s", e.Name())
		}
		releaseEntries = append(releaseEntries, e.Name())
	}
	if len(releaseEntries) != 1 || releaseEntries[0] != "21.0.5" {
		t.Fatalf("reuse must serve the single published release, found %+v", releaseEntries)
	}
}

// Test1164ConflictingDeclarationsDiagnoseWithoutBlockingOthers proves the
// failure path for provably conflicting version constraints: a java
// command refuses with a bounded diagnostic naming every source file,
// while a command needing a different family still launches normally.
func Test1164ConflictingDeclarationsDiagnoseWithoutBlockingOthers(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".java-version"), []byte("17\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "build.gradle"), []byte("sourceCompatibility = 21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	ensureToolsLayout(t, cachePath)

	tk, _, tmp := unitToolchainTeam(t, cachePath)
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t)}, nil)
	closeFn()
	if err == nil {
		t.Fatal("a provable JDK conflict must refuse the java command")
	}
	for _, name := range []string{".java-version", "build.gradle"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("conflict diagnostic must name source file %s, got %v", name, err)
		}
	}

	// The unrelated command is not blocked: node (no node declaration, so
	// the compatibility default) resolves through the controlled fixture
	// and launches.
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec.Tool != toolenv.Node {
			return nil, toolenv.ErrMismatch
		}
		script := "#!/bin/sh\n[ \"$1\" = \"--version\" ] && echo v26.13.0 && exit 0\nexit 1\n"
		dir := writeFakeRelease(t, layout.Path, spec, script)
		return &provision.Installation{Dir: dir}, nil
	})
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, wt, tmp, []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t)}, nil)
	if err != nil {
		t.Fatalf("unrelated command must launch despite the JDK conflict: %v", err)
	}
	closeFn()
	if filepath.Base(launch[0]) != "node" {
		t.Fatalf("node launch must select the managed entry, got %v", launch)
	}
}

// Test1164ProvisionFailureLeavesBoundedDiagnosticAndCleanCache proves the
// failure path for an unresolvable supply request: the error surfaces with
// the tool and requested version, the managed cache gains no release
// directory, and the diagnostics stay bounded and redacted.
func Test1164ProvisionFailureLeavesBoundedDiagnosticAndCleanCache(t *testing.T) {
	clearToolchainTestEnv(t)
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, ".java-version"), []byte("99\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(t.TempDir(), "tools")
	root := ensureToolsLayout(t, cachePath)

	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		return nil, &boundedError{tool: string(spec.Tool), version: spec.Version}
	})
	tk, _, tmp := unitToolchainTeam(t, cachePath)
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t)}, nil)
	closeFn()
	if err == nil {
		t.Fatal("an unresolvable supply request must fail the java command")
	}
	const maxDiagnostic = 500
	if len(err.Error()) > maxDiagnostic {
		t.Fatalf("diagnostic must stay bounded (%d chars), got %d: %v", maxDiagnostic, len(err.Error()), err)
	}
	if !strings.Contains(err.Error(), "official source lists no release for jdk") {
		t.Fatalf("diagnostic must surface the supply failure and name the tool, got %v", err)
	}
	if entries, rerr := os.ReadDir(filepath.Join(root, "jdk")); rerr == nil && len(entries) != 0 {
		t.Fatalf("a failed supply must leave no release directory, found %+v", entries)
	}

	// The same member instance continues running after the failure: the
	// next launch on this very team (not a fresh one) resolves normally.
	stubProvision(t, func(ctx context.Context, layout gocache.Layout, spec toolenv.Spec) (*provision.Installation, error) {
		if spec.Tool != toolenv.Node {
			return nil, toolenv.ErrMismatch
		}
		dir := writeFakeRelease(t, layout.Path, spec, "#!/bin/sh\n[ \"$1\" = \"--version\" ] && echo v26.13.0 && exit 0\nexit 1\n")
		return &provision.Installation{Dir: dir}, nil
	})
	launch, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"node", "server.js"}, wt, tmp, []string{"TMPDIR=" + tmp, "PATH=" + emptyHostPath(t)}, nil)
	if err != nil {
		t.Fatalf("the member must keep launching after a supply failure: %v", err)
	}
	closeFn()
	if filepath.Base(launch[0]) != "node" {
		t.Fatalf("post-failure launch must select the managed node entry, got %v", launch)
	}
}

// Test1164DockerEnvironmentFactSeamAbsentOnBase records, as an explicit
// result rather than silence, that the Docker availability fact seam of
// the member sandbox model (wave 2) does not exist in this base: no
// production symbol composes it and nothing below may claim the fact was
// verified. (Windows' ProbeMXCContainer predates this wave and is out of
// scope; the check names the wave-2 member seam, and will fail loudly once
// assembly lands it.) When the seam lands, this test must be replaced by
// a real assertion against that entry.
func Test1164DockerEnvironmentFactSeamAbsentOnBase(t *testing.T) {
	for _, name := range []string{"dockerFact", "dockerEnvironment", "containerFact", "memberDockerFact", "dockerEnvironmentFact"} {
		if symbolExists(name) {
			t.Fatalf("a Docker fact seam (%s) now exists on this base: replace this recording test with a real acceptance assertion", name)
		}
	}
	t.Skip("Docker environment fact seam is absent on this base (wave 2); recorded explicitly — NOT verified, not claimed")
}

// symbolExists reports whether a top-level declaration with this name
// exists in the team package sources on disk (excluding tests), so the
// Docker-fact recording test fails loudly once wave 2 lands the seam.
func symbolExists(name string) bool {
	entries, err := os.ReadDir(".")
	if err != nil {
		return false
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		file := e.Name()
		if e.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, perr := parser.ParseFile(fset, file, nil, 0)
		if perr != nil {
			continue
		}
		for _, d := range f.Decls {
			for _, ident := range declNames(d) {
				if ident == name {
					return true
				}
			}
		}
	}
	return false
}

// declNames lists the names a top-level declaration introduces.
func declNames(d goast.Decl) []string {
	switch d := d.(type) {
	case *goast.FuncDecl:
		if d.Recv == nil {
			return []string{d.Name.Name}
		}
	case *goast.GenDecl:
		names := make([]string, 0, len(d.Specs))
		for _, s := range d.Specs {
			switch s := s.(type) {
			case *goast.TypeSpec:
				names = append(names, s.Name.Name)
			case *goast.ValueSpec:
				for _, n := range s.Names {
					names = append(names, n.Name)
				}
			}
		}
		return names
	}
	return nil
}

type boundedError struct{ tool, version string }

func (e *boundedError) Error() string {
	return "official source lists no release for " + e.tool + " " + e.version
}
