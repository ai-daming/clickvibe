//go:build darwin

package team

// Exercise a pinned Gradle Wrapper through the real macOS formal-check
// and session-member launches. The check downloads the verified distribution
// into its private cache. Only that distribution is copied to the member's
// private cache so the second build starts without another download.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
	home    string // resolved real installation home
	version string // the version bin/java reported
}

// boundedHostRun runs one bounded host command with a process group that is
// killed on deadline, returning its combined output.
func boundedHostRun(t *testing.T, argv []string, dir string, env []string, bound time.Duration) (string, error) {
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
	return string(out), err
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
	javaOut, err := boundedHostRun(t, []string{javaPath, "-version"}, t.TempDir(), env, 10*time.Second)
	if err != nil {
		t.Logf("JDK java probe for %s: %v\n%s", home, err, javaOut)
		return fixtureJDK{}, false
	}
	javaVersion := parseJDKProbe(javaOut)
	major, _ := strconv.Atoi(strings.SplitN(javaVersion, ".", 2)[0])
	// The fixture uses a modern JDK supported by its pinned Gradle 8.11.1.
	// https://docs.gradle.org/8.11.1/userguide/compatibility.html#java_runtime
	if major < 17 || major > 23 {
		return fixtureJDK{}, false
	}
	javacOut, err := boundedHostRun(t, []string{javacPath, "-version"}, t.TempDir(), env, 10*time.Second)
	if err != nil || parseJDKProbe(javacOut) != javaVersion {
		t.Logf("JDK javac probe for %s: %v\n%s", home, err, javacOut)
		return fixtureJDK{}, false
	}
	return fixtureJDK{home: home, version: javaVersion}, true
}

// discoverFixtureJDK finds the expected real JDK through the standard macOS
// installation discovery (the production trusted source, which also covers
// symlinked and IDE-managed installs). A host without a working complete
// JDK is the fixture's one genuine missing prerequisite: it skips and names
// the unexecuted scope instead of failing.
func discoverFixtureJDK(t *testing.T) fixtureJDK {
	t.Helper()
	homes := jdkHostHomes()
	var seen []string
	for _, h := range homes {
		if jdk, ok := verifyFixtureJDK(t, h.Real); ok {
			return jdk
		}
		seen = append(seen, h.Real)
	}
	t.Skipf("real macOS Gradle Wrapper regression requires a complete JDK 17–23 in the standard installation locations (found %v)", seen)
	return fixtureJDK{}
}

func copyPinnedWrapper(t *testing.T, work string) {
	t.Helper()
	if err := os.CopyFS(work, os.DirFS("testdata/gradle-wrapper-8.11.1")); err != nil {
		t.Fatalf("copy Gradle Wrapper fixture: %v", err)
	}
}

// fixtureGradleProject writes a minimal Java library whose configuration
// phase prints the JDK home/version the build JVM actually runs with and
// proves the runtime temp contract end to end (#1217): the JVM's
// java.io.tmpdir, the TMPDIR the process environment carries, and a real
// Java temp file created through the JVM's own temp machinery — written and
// left in the managed tmp, where the Go assertions find it.
func fixtureGradleProject(t *testing.T, wt string) {
	t.Helper()
	writeTextFile(t, filepath.Join(wt, "settings.gradle"), "rootProject.name = 'gradle-check-fixture'\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "build.gradle"), `plugins { id 'java' }
println 'FIXTURE_JDK_HOME=' + System.getProperty('java.home')
println 'FIXTURE_JDK_VERSION=' + System.getProperty('java.version')
println 'FIXTURE_TMPDIR=' + System.getProperty('java.io.tmpdir')
println 'FIXTURE_ENV_TMPDIR=' + System.getenv('TMPDIR')
def fixtureTemp = File.createTempFile('cvfixture', '.txt')
fixtureTemp.text = 'written by the real build JVM in its managed temp dir'
println 'FIXTURE_TMPFILE=' + fixtureTemp.canonicalPath
`, 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "main", "java", "Fixture.java"),
		"public class Fixture { public static String hello() { return \"compiled\"; } }\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "test", "java", "FixtureTest.java"),
		"public class FixtureTest { public void unused() { Fixture.hello(); } }\n", 0o644)
}

// assertRealTmpContract asserts the actual temp facts of one real run: the
// JVM's java.io.tmpdir and the process TMPDIR name the task-private tmp,
// and the real Java temp file the build created exists inside it.
func assertRealTmpContract(t *testing.T, out, wantTmp, what string) {
	t.Helper()
	fixtureTmpdir := ""
	envTmpdir := ""
	tmpfile := ""
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if v, ok := strings.CutPrefix(line, "FIXTURE_TMPDIR="); ok {
			fixtureTmpdir = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "FIXTURE_ENV_TMPDIR="); ok {
			envTmpdir = strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(line, "FIXTURE_TMPFILE="); ok {
			tmpfile = strings.TrimSpace(v)
		}
	}
	if envTmpdir != wantTmp {
		t.Fatalf("%s process TMPDIR = %q, want the task-private tmp %q:\n%s", what, envTmpdir, wantTmp, out)
	}
	wantReal, err := filepath.EvalSymlinks(wantTmp)
	if err != nil {
		t.Fatalf("task tmp %s: %v", wantTmp, err)
	}
	if fixtureTmpdir == "" {
		t.Fatalf("%s output missing the JVM java.io.tmpdir evidence line:\n%s", what, out)
	}
	gotReal, serr := filepath.EvalSymlinks(fixtureTmpdir)
	if serr != nil || gotReal != wantReal {
		t.Fatalf("%s JVM java.io.tmpdir = %q, want the task-private tmp %q:\n%s", what, fixtureTmpdir, wantTmp, out)
	}
	if tmpfile == "" {
		t.Fatalf("%s output missing the real Java temp file evidence line:\n%s", what, out)
	}
	realFile, ferr := filepath.EvalSymlinks(tmpfile)
	if ferr != nil {
		t.Fatalf("%s did not leave the real Java temp file it created: %v:\n%s", what, ferr, out)
	}
	if realFile != wantReal && !strings.HasPrefix(realFile, wantReal+string(filepath.Separator)) {
		t.Fatalf("%s created its Java temp file at %q, outside the task-private tmp %q", what, realFile, wantReal)
	}
}

// assertRealBuildOutput asserts the actual Gradle output of one real run:
// the exact tasks, success, the JDK home/version the build JVM actually ran
// with, and the runtime temp contract (#1217) — the real selection and
// isolation evidence, not a precheck.
func assertRealBuildOutput(t *testing.T, out string, jdk fixtureJDK, wantTmp, what string) {
	t.Helper()
	for _, task := range []string{":compileJava", ":compileTestJava"} {
		if !strings.Contains(out, "> Task "+task) {
			t.Fatalf("%s output does not show the real task %s executed:\n%s", what, task, out)
		}
	}
	if !strings.Contains(out, "BUILD SUCCESSFUL") {
		t.Fatalf("%s output missing BUILD SUCCESSFUL:\n%s", what, out)
	}
	assertRealTmpContract(t, out, wantTmp, what)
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
	jdk := discoverFixtureJDK(t)
	t.Logf("independently verified real JDK: home=%s java=%s javac=%s version=%s", jdk.home, filepath.Join(jdk.home, "bin", "java"), filepath.Join(jdk.home, "bin", "javac"), jdk.version)

	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	// The run's PATH keeps the standard absolute system directories the
	// production controlled PATH always carries (shell utilities the
	// wrapper script itself needs: uname, xargs, sed) while carrying no
	// java: the only JDK source is the configured directory, and the
	// /usr/bin system launcher stays a candidate the shared strategy must
	// reject without executing.
	t.Setenv("PATH", emptyHostPath(t)+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")

	// The configured development-tool directories: the real JDK's bin first
	// in value, and the actual system launcher default candidate /usr/bin
	// stays configured as a candidate the fixture never launches — the
	// shared strategy must reject it without executing it and select the
	// real home.
	dirs := []string{filepath.Join(jdk.home, "bin")}
	if _, err := os.Stat("/usr/bin/java"); err == nil {
		dirs = []string{"/usr/bin", filepath.Join(jdk.home, "bin")}
	}

	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", dirs)
	// The run's event sink: every launch records its session group through
	// it; without a sink a start/record failure would panic the fixture
	// harness instead of naming the raw failure.
	tk.sink = &memSink{}

	// The real task environment the formal check composes (the same
	// additions runCheckEvidence builds through memberEnv → procenv.Prepare,
	// carrying the managed HOME/TMPDIR and the JVM user.home/temp pins) is
	// also the environment the shared selection entry verifies candidates
	// under — exactly the composition a task runs with.
	env, err := tk.memberEnv(&member{id: "@checks"})
	if err != nil {
		t.Fatalf("macOS task preparation failed: %v", err)
	}

	// Precheck of the shared selection (also the member-command environment
	// source): JAVA_HOME must be the verified real home, never /usr, and
	// the JVM candidate probe must start inside the real sandbox boundary —
	// the first place the macOS runtime temp contract proves itself.
	_, additions, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, tmp, env, nil)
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

	// The two launches compile independently from different worktrees.
	memberWt := filepath.Join(t.TempDir(), "member-wt")
	if err := os.MkdirAll(memberWt, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureGradleProject(t, wt)
	fixtureGradleProject(t, memberWt)
	copyPinnedWrapper(t, wt)
	copyPinnedWrapper(t, memberWt)

	journal := &capturingJournal{}
	checkCtx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	res, err := tk.runCheckEvidence(checkCtx, []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, journal, EvidenceIdent{Kind: EvidenceCheck, Session: "real-gradle-check", Member: "@checks", Seq: 1}, checkEvidenceRun{
		Phase: "real-gradle-check",
	})
	if err != nil {
		t.Fatalf("real Gradle formal check failed: %v\n%s", err, res)
	}
	assertRealBuildOutput(t, res, jdk, tmp, "real Gradle formal check")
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
	const memberID = "gradle-worker"
	tk.sink = &memSink{}
	tk.session = "real-gradle-member"
	tk.members = map[string]*member{
		memberID: {id: memberID, role: "worker"},
	}
	tk.inbox = map[string][]msg{}

	memberEnvAdd, err := tk.memberEnv(tk.members[memberID])
	if err != nil {
		t.Fatalf("macOS member task preparation failed: %v", err)
	}
	memberTmp := envEntryValue(memberEnvAdd, "TMPDIR")
	checkDists := filepath.Join(envEntryValue(env, "GRADLE_USER_HOME"), "wrapper", "dists")
	memberDists := filepath.Join(envEntryValue(memberEnvAdd, "GRADLE_USER_HOME"), "wrapper", "dists")
	if err := os.CopyFS(memberDists, os.DirFS(checkDists)); err != nil {
		t.Fatalf("copy verified Gradle distribution into the member's private cache: %v", err)
	}

	cliBin := memberGradleCLI(t)
	memberCtx, memberCancel := context.WithTimeout(context.Background(), 3*time.Minute)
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
	assertRealBuildOutput(t, memberReport, jdk, memberTmp, "member real Gradle build")
	assertCompiledArtifacts(t, memberWt, "member real Gradle build")

	// The raw-exit propagation proof: a failing Gradle invocation through
	// the same real launch boundary exits with the build's own non-zero
	// code — the boundary neither swallows nor rewrites it.
	failArgv := append([]string{cliBin, memberID, memberWt},
		"nonexistent-fixture-task", "--no-daemon")
	if _, _, err := newSession(memberCtx, tk, tk.members[memberID], false).run(failArgv, memberWt, "", launchSwitch{}); err == nil {
		t.Fatalf("the failing member build must propagate a non-zero raw exit, not succeed")
	}
	failReport := memberGradleReport(t, tk, memberID)
	if !strings.Contains(failReport, "BUILD FAILED") || !strings.Contains(failReport, "Task 'nonexistent-fixture-task' not found") {
		t.Fatalf("the failing member build report must show the real Gradle failure:\n%s", failReport)
	}
	if code := memberGradleExit(failReport); code == "" || code == "0" {
		t.Fatalf("the failing member build raw exit = %q, want the build's own non-zero code; report:\n%s", code, failReport)
	}

	t.Logf("real Gradle formal check raw output:\n%s", res)
	t.Logf("member real Gradle build raw output (second cwd, real launch):\n%s", memberReport)
	t.Logf("failing member build raw output:\n%s", failReport)
}
