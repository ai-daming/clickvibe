//go:build darwin || linux

package team

// The real formal-check entry acceptance for the shared candidate strategy
// (#1198 wave 3). The exact configured check argv `./gradlew compileJava
// compileTestJava --no-daemon` is driven through the Team's real formal
// check entry (runCheckEvidence — the same entry the checks loop calls) and
// through the shared toolchainEnv selection entry for a member command in a
// second working directory. The wrapper is the real Gradle Wrapper, the
// build is the real Gradle distribution and the compiler is the real JDK.
//
// Stand-in boundary, stated explicitly:
//   - REAL: runCheckEvidence (full sandbox + evidence entry), the real
//     session-member launch entry (newSession(...).run — the same entry
//     the dispatch loop calls, including the real sandbox boundary and
//     the member's development-tool assembly), toolchainEnv (the shared
//     selection entry), ./gradlew, the Gradle distribution, the JDK
//     compilation and its artifacts.
//   - STAND-IN: only the member's model CLI itself is replaced — a locally
//     controlled script that runs the exact configured Gradle argv inside
//     the real launch and records the raw exit. The fixture project itself
//     is a fixture, not a business repository.
//
// Preconditions, each reported precisely when unmet (unexecuted stays
// visibly unexecuted):
//   - CV_TOOLENTRY_REAL_GRADLE=1 opts in (the wrapper bootstrap and the
//     check download a Gradle distribution: network is required);
//   - a real complete host JDK 17+ (a real java and javac that run) to
//     compile with;
//   - a real host `gradle` executable on the ambient PATH to bootstrap the
//     wrapper (bounded, in an isolated staging project).
//
// cv_platform_verify argv (from apps/, bounded, opt-in):
//
//	env CV_TOOLENTRY_REAL_GRADLE=1 go test ./internal/team/ \
//	  -run TestRealGradleWrapperCompileCheckFromConfiguredJDKDir -v -timeout 45m
//
// When CV_TOOLENTRY_REAL_GRADLE is unset the test skips and names the
// unexecuted scope; when it is set but a precondition is missing, the
// failure names exactly which one is missing.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fixtureJDK is the expected real JDK the fixture discovered from an
// independent trusted complete-JDK entry, verified by bounded real runs of
// java and javac. The fixture never derives a home from LookPath("java"):
// on macOS /usr/bin/java is the system launcher and deriving a home from it
// yields /usr — the exact #1198 defect. The launcher default candidate
// /usr/bin stays in the configured directories as a candidate and the
// fixture never launches it; the shared strategy must skip it without
// executing it and select the real home instead.
type fixtureJDK struct {
	home     string // resolved real installation home
	version  string // the version bin/java reported
	javacVer string // the version bin/javac reported
}

// boundedHostRun runs one bounded host command with a process group that is
// killed on deadline, returning its combined output.
func boundedHostRun(t *testing.T, argv []string, dir string, env []string, bound time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	if env != nil {
		cmd.Env = env
	}
	setProbeProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProbeGroup(cmd)
		return nil
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bounded host run %s: %v\n%s", strings.Join(argv, " "), err, out)
	}
	return string(out)
}

// verifyFixtureJDK proves one candidate home is a complete working JDK by
// running its own java and javac bounded, and records their versions.
func verifyFixtureJDK(t *testing.T, home string) (fixtureJDK, bool) {
	t.Helper()
	bin := filepath.Join(home, "bin")
	javaPath := filepath.Join(bin, "java"+exeSuffix())
	javacPath := filepath.Join(bin, "javac"+exeSuffix())
	if _, err := os.Stat(javaPath); err != nil {
		return fixtureJDK{}, false
	}
	if _, err := os.Stat(javacPath); err != nil {
		return fixtureJDK{}, false
	}
	env := []string{"JAVA_HOME=" + home, "PATH=" + bin + ":/usr/bin:/bin"}
	javaOut := boundedHostRun(t, []string{javaPath, "-version"}, t.TempDir(), env, 2*time.Minute)
	javaVersion := parseJDKProbe(javaOut)
	if javaVersion == "" {
		return fixtureJDK{}, false
	}
	javacOut := boundedHostRun(t, []string{javacPath, "-version"}, t.TempDir(), env, 2*time.Minute)
	javacVersion := parseJDKProbe(javacOut)
	if javacVersion == "" || javacVersion != javaVersion {
		return fixtureJDK{}, false
	}
	return fixtureJDK{home: home, version: javaVersion, javacVer: javacVersion}, true
}

// discoverFixtureJDK finds the expected real JDK from an independent
// trusted complete-JDK entry. macOS: the standard-installation discovery
// (the production trusted source, which also covers symlinked and
// IDE-managed installs). Other Unix: LookPath("javac") — a javac only
// exists in a complete JDK, never in a JRE or a launcher-only install.
func discoverFixtureJDK(t *testing.T) fixtureJDK {
	t.Helper()
	if runtime.GOOS == "darwin" {
		homes := jdkHostHomes()
		for _, h := range homes {
			if jdk, ok := verifyFixtureJDK(t, h.Real); ok {
				return jdk
			}
		}
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real complete JDK 17+ on this macOS host: "+
			"the standard installation discovery found %d installation(s) %v and none offered a working java+javac pair. "+
			"Install a real JDK (for example Temurin 21) or name it through the configured development-tool directories; "+
			"the fixture does not derive a home from /usr/bin/java", len(homes), homes)
	}
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real complete host JDK: no javac on PATH (%v). "+
			"Install a real JDK or name it through the configured development-tool directories", err)
	}
	real := javac
	if r, err := filepath.EvalSymlinks(javac); err == nil {
		real = r
	}
	home := jdkHomeFromBinary(real)
	if home == "" {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real complete host JDK: javac at %s does not name an installation home", real)
	}
	jdk, ok := verifyFixtureJDK(t, home)
	if !ok {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real complete host JDK: the discovered home %s (from javac %s) does not offer a working java+javac pair", home, real)
	}
	return jdk
}

// fixtureGradleProject writes a minimal Java library whose configuration
// phase prints the JDK home and version the build JVM actually runs with,
// so the formal check's own output proves the actual selection.
func fixtureGradleProject(t *testing.T, wt string) {
	t.Helper()
	writeTextFile(t, filepath.Join(wt, "settings.gradle"), "rootProject.name = 'gradle-check-fixture'\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "build.gradle"), `plugins { id 'java' }
println 'FIXTURE_JDK_HOME=' + System.getProperty('java.home')
println 'FIXTURE_JDK_VERSION=' + System.getProperty('java.version')
`, 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "main", "java", "Fixture.java"),
		"public class Fixture { public static String hello() { return \"compiled\"; } }\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "test", "java", "FixtureTest.java"),
		"public class FixtureTest { public void unused() { Fixture.hello(); } }\n", 0o644)
}

// bootstrapRealWrapper bootstraps a real Gradle Wrapper once, in an
// isolated staging project with an isolated HOME and GRADLE_USER_HOME, an
// explicit JAVA_HOME pointing at the verified real JDK and a bounded
// deadline — never the ambient environment, never unbounded. The wrapper
// files are then copied into every project worktree.
func bootstrapRealWrapper(t *testing.T, gradle string, jdk fixtureJDK, wt string) {
	t.Helper()
	stage := t.TempDir()
	stageHome := filepath.Join(stage, "home")
	stageGradle := filepath.Join(stage, "gradle-user-home")
	for _, d := range []string{stageHome, stageGradle} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(jdk.home, "bin")
	env := []string{
		"PATH=" + bin + ":/usr/bin:/bin",
		"JAVA_HOME=" + jdk.home,
		"HOME=" + stageHome,
		"GRADLE_USER_HOME=" + stageGradle,
	}
	bootstrapCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(bootstrapCtx, gradle, "wrapper", "--gradle-version", "8.10", "--no-daemon")
	cmd.Dir = stage
	cmd.Env = env
	setProbeProcessGroup(cmd)
	cmd.Cancel = func() error {
		killProbeGroup(cmd)
		return nil
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bounded isolated gradle wrapper bootstrap (gradle=%s JAVA_HOME=%s): %v\n%s", gradle, jdk.home, err, out)
	}
	for _, f := range []string{"gradlew", "gradle/wrapper/gradle-wrapper.jar", "gradle/wrapper/gradle-wrapper.properties"} {
		src := filepath.Join(stage, f)
		if _, err := os.Stat(src); err != nil {
			t.Fatalf("wrapper bootstrap did not produce %s: %v", f, err)
		}
		body, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(wt, f)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o755)
		if filepath.Base(f) != "gradlew" {
			mode = 0o644
		}
		if err := os.WriteFile(dst, body, mode); err != nil {
			t.Fatal(err)
		}
	}
}

// assertRealBuildOutput asserts the actual Gradle output of one real run:
// the exact tasks, success, and the JDK home/version the build JVM
// actually ran with — the real selection evidence, not a precheck.
func assertRealBuildOutput(t *testing.T, out string, jdk fixtureJDK, what string) {
	t.Helper()
	for _, task := range []string{":compileJava", ":compileTestJava"} {
		if !strings.Contains(out, "> Task "+task) {
			t.Fatalf("%s output does not show the real task %s executed:\n%s", what, task, out)
		}
	}
	if !strings.Contains(out, "BUILD SUCCESSFUL") {
		t.Fatalf("%s output missing BUILD SUCCESSFUL:\n%s", what, out)
	}
	if !strings.Contains(out, "FIXTURE_JDK_HOME=") || !strings.Contains(out, "FIXTURE_JDK_VERSION=") {
		t.Fatalf("%s output missing the fixture JDK evidence lines:\n%s", what, out)
	}
	home := ""
	version := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if v, ok := strings.CutPrefix(line, "FIXTURE_JDK_HOME="); ok {
			home = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "FIXTURE_JDK_VERSION="); ok {
			version = strings.TrimSpace(v)
		}
	}
	realHome, err := filepath.EvalSymlinks(jdk.home)
	if err != nil {
		t.Fatal(err)
	}
	gotHome, herr := filepath.EvalSymlinks(home)
	if herr != nil || gotHome != realHome {
		t.Fatalf("%s actually ran with java.home=%q (err %v), want the verified real JDK home %q", what, home, herr, realHome)
	}
	if version != jdk.version {
		t.Fatalf("%s actually ran with java.version=%q, want the verified JDK version %q (home %s)", what, version, jdk.version, realHome)
	}
}

// assertCompiledArtifacts proves the compilation produced real class files.
func assertCompiledArtifacts(t *testing.T, wt string, what string) {
	t.Helper()
	for _, f := range []string{"build/classes/java/main/Fixture.class", "build/classes/java/test/FixtureTest.class"} {
		if _, err := os.Stat(filepath.Join(wt, f)); err != nil {
			t.Fatalf("%s did not produce the real artifact %s: %v", what, f, err)
		}
	}
}

// memberGradleCLI writes the locally controlled model CLI stand-in for the
// real session-member launch: its script runs the exact Gradle argv given
// after the member id and worktree, records the combined output and the
// raw exit code into the member's own CV_ARTIFACT_DIR, and exits with the
// build's own exit code. The model network is never touched; the product
// startup, environment composition, development-tool selection and sandbox
// boundary around it are real.
func memberGradleCLI(t *testing.T) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		`id="$1"` + "\n" +
		`wt="$2"` + "\n" +
		"shift 2\n" +
		`report="$CV_ARTIFACT_DIR/gradle-member-$id.txt"` + "\n" +
		`cd "$wt" || exit 97` + "\n" +
		`"./gradlew" "$@" > "$report" 2>&1` + "\n" +
		"code=$?\n" +
		`echo "gradle_exit=$code" >> "$report"` + "\n" +
		`echo '{"type":"result","is_error":false,"result":"gradle member build finished"}'` + "\n" +
		"exit $code\n"
	path := filepath.Join(t.TempDir(), "gradle-member-cli")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// memberGradleReport reads the report one member's stand-in CLI wrote
// inside the real sandboxed launch.
func memberGradleReport(t *testing.T, tk *team, id string) string {
	t.Helper()
	path := filepath.Join(tk.dir, "artifacts", id, "gradle-member-"+id+".txt")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("member %s Gradle report: %v", id, err)
	}
	return string(b)
}

// memberGradleExit extracts the raw exit code the stand-in recorded.
func memberGradleExit(report string) string {
	for _, line := range strings.Split(report, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "gradle_exit="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func TestRealGradleWrapperCompileCheckFromConfiguredJDKDir(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_GRADLE") != "1" {
		t.Skip("CV_TOOLENTRY_REAL_GRADLE=1 not set: the real Gradle formal check was not executed here " +
			"(run with env CV_TOOLENTRY_REAL_GRADLE=1 go test ./internal/team/ -run TestRealGradleWrapperCompileCheckFromConfiguredJDKDir -v)")
	}
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	// The host gradle is resolved from the ambient PATH before it is
	// cleared: it only bootstraps the wrapper, isolated and bounded.
	gradle, err := exec.LookPath("gradle")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real host gradle on PATH to bootstrap the wrapper: %v", err)
	}
	jdk := discoverFixtureJDK(t)
	t.Logf("independently verified real JDK: home=%s java=%s javac=%s version=%s", jdk.home, filepath.Join(jdk.home, "bin", "java"), filepath.Join(jdk.home, "bin", "javac"), jdk.version)

	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))

	// The configured development-tool directories: the real JDK's bin first
	// in value, and on macOS the actual system launcher default candidate
	// /usr/bin stays configured as a candidate the fixture never launches —
	// the shared strategy must reject it without executing it and select
	// the real home. On Linux no launcher default exists and /usr/bin stays
	// out of the configuration.
	dirs := []string{filepath.Join(jdk.home, "bin")}
	if runtime.GOOS == "darwin" {
		if _, err := os.Stat("/usr/bin/java"); err == nil {
			dirs = []string{"/usr/bin", filepath.Join(jdk.home, "bin")}
		}
	}

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", dirs)

	// Precheck of the shared selection (also the member-command environment
	// source): JAVA_HOME must be the verified real home, never /usr.
	_, additions, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("wrapper JDK resolution failed: %v", err)
	}
	javaHomeAdd := ""
	for _, a := range additions {
		if v, ok := strings.CutPrefix(a, "JAVA_HOME="); ok {
			javaHomeAdd = v
		}
	}
	if realHome, err := filepath.EvalSymlinks(jdk.home); err != nil || javaHomeAdd != realHome {
		closeFn()
		t.Fatalf("selection JAVA_HOME = %q, want the verified real JDK home %q (err %v)", javaHomeAdd, realHome, err)
	}
	closeFn()

	// Two fixture projects in two working directories: the formal check
	// runs in wt, the member-command scenario in a second cwd.
	memberWt := filepath.Join(t.TempDir(), "member-wt")
	if err := os.MkdirAll(memberWt, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureGradleProject(t, wt)
	fixtureGradleProject(t, memberWt)
	bootstrapRealWrapper(t, gradle, jdk, wt)
	bootstrapRealWrapper(t, gradle, jdk, memberWt)

	// The real formal check entry with the exact configured argv, bounded:
	// the wrapper downloads its distribution here (network), which is the
	// preconditions the opt-in names.
	journal := &capturingJournal{}
	checkCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	res, err := tk.runCheckEvidence(checkCtx, []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, journal, EvidenceIdent{Kind: EvidenceCheck, Session: "real-gradle-check", Member: "@checks", Seq: 1}, checkEvidenceRun{
		Phase:    "real-gradle-check",
		StageEnv: []string{"GRADLE_USER_HOME=" + filepath.Join(tmp, "gradle-user-home")},
	})
	if err != nil {
		t.Fatalf("real Gradle formal check failed: %v\n%s", err, res)
	}
	assertRealBuildOutput(t, res, jdk, "real Gradle formal check")
	assertCompiledArtifacts(t, wt, "real Gradle formal check")

	// The formal check's recorded tool facts name the entry the run actually
	// selected: the JDK entry must live under the verified real home and
	// never be the macOS launcher /usr/bin/java.
	if len(journal.reports) == 0 {
		t.Fatalf("the formal check recorded no evidence report to assert the actual selection against:\n%s", res)
	}
	var jdkEntry string
	for _, r := range journal.reports {
		for _, tool := range r.Tools {
			if tool.Tool == "jdk" {
				jdkEntry = tool.Entry
			}
			if tool.Entry == "/usr/bin/java" || tool.Entry == "/usr/bin/javac" {
				t.Fatalf("the formal check recorded the macOS system launcher %s as a selected tool entry; the launcher must never be selected or executed:\n%s", tool.Entry, res)
			}
		}
	}
	if jdkEntry == "" {
		t.Fatalf("the formal check recorded no jdk tool fact; the actual selection is not provable:\n%s", res)
	}
	if realHome, err := filepath.EvalSymlinks(jdk.home); err != nil || filepath.Dir(filepath.Dir(jdkEntry)) != realHome {
		t.Fatalf("the formal check's recorded jdk entry %q is not under the verified real home %q (err %v)", jdkEntry, realHome, err)
	}

	// The member scenario (#1198 real launch boundary): the same Java build
	// in a second working directory, driven through the real session-member
	// launch entry (newSession(...).run — the same entry the dispatch loop
	// calls for every member turn, including the real sandbox boundary and
	// the member's frozen development-tool assembly) with only the model
	// CLI replaced by a locally controlled stand-in whose script runs the
	// exact configured argv ./gradlew compileJava compileTestJava
	// --no-daemon inside the launch. The stand-in records the build output
	// and the raw exit into its own CV_ARTIFACT_DIR (a directory the real
	// launch boundary grants writable) and exits with the build's own exit
	// code, so the raw exit propagates through the real boundary untouched.
	const (
		memberID   = "gradle-worker"
		memberFail = "gradle-fail"
	)
	tk.sink = &memSink{}
	tk.session = "real-gradle-member"
	tk.members = map[string]*member{
		memberID:   {id: memberID, role: "worker"},
		memberFail: {id: memberFail, role: "worker"},
	}
	tk.inbox = map[string][]msg{}

	cliBin := memberGradleCLI(t)
	memberCtx, memberCancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer memberCancel()

	// The successful member build in the second cwd.
	memberArgv := append([]string{cliBin, memberID, memberWt},
		"compileJava", "compileTestJava", "--no-daemon")
	if _, _, err := newSession(memberCtx, tk, tk.members[memberID], false).run(memberArgv, memberWt, "", launchSwitch{}); err != nil {
		t.Fatalf("member real Gradle build (second cwd, real session-member launch) failed: %v", err)
	}
	memberReport := memberGradleReport(t, tk, memberID)
	if code := memberGradleExit(memberReport); code != "0" {
		t.Fatalf("member build raw exit = %q, want 0; report:\n%s", code, memberReport)
	}
	assertRealBuildOutput(t, memberReport, jdk, "member real Gradle build")
	assertCompiledArtifacts(t, memberWt, "member real Gradle build")

	// The raw-exit propagation proof: a failing Gradle invocation through
	// the same real launch boundary exits with the build's own non-zero
	// code — the boundary neither swallows nor rewrites it.
	failArgv := append([]string{cliBin, memberFail, memberWt},
		"nonexistent-fixture-task", "--no-daemon")
	if _, _, err := newSession(memberCtx, tk, tk.members[memberFail], false).run(failArgv, memberWt, "", launchSwitch{}); err == nil {
		t.Fatalf("the failing member build must propagate a non-zero raw exit, not succeed")
	}
	failReport := memberGradleReport(t, tk, memberFail)
	if !strings.Contains(failReport, "BUILD FAILED") {
		t.Fatalf("the failing member build report must show the real Gradle failure:\n%s", failReport)
	}
	if code := memberGradleExit(failReport); code == "" || code == "0" {
		t.Fatalf("the failing member build raw exit = %q, want the build's own non-zero code; report:\n%s", code, failReport)
	}

	t.Logf("real Gradle formal check raw output:\n%s", res)
	t.Logf("member real Gradle build raw output (second cwd, real launch):\n%s", memberReport)
	t.Logf("failing member build raw output:\n%s", failReport)
}
