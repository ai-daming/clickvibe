//go:build darwin || linux

package team

// The real formal check entry acceptance for the shared candidate strategy
// (#1198 wave 3): the exact configured check argv `./gradlew compileJava
// compileTestJava --no-daemon` is driven through the Team's formal check
// entry (runCheckEvidence) — the real wrapper, the real Gradle distribution
// and the real JDK compilation, never a `java -version` or another Gradle
// argv stand-in. The wrapper's JDK resolves through the one shared
// candidate strategy from the run's frozen development-tool directories,
// and the selected real home is asserted before the compile runs.
//
// Preconditions, each reported when unmet (unexecuted stays visibly
// unexecuted):
//   - CV_TOOLENTRY_REAL_GRADLE=1 opts in: the fixture bootstraps a real
//     Gradle Wrapper and the wrapper downloads its distribution (network);
//   - a real JDK 17+ on the host (java and javac) to compile with;
//   - a real gradle executable on the host to bootstrap the wrapper;
//   - network access for the distribution download.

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

func TestRealGradleWrapperCompileCheckFromConfiguredJDKDir(t *testing.T) {
	if os.Getenv("CV_TOOLENTRY_REAL_GRADLE") != "1" {
		t.Skip("CV_TOOLENTRY_REAL_GRADLE=1 not set; the real Gradle formal check was not executed here")
	}
	if runtime.GOOS == "windows" {
		t.Skip("this fixture drives the Unix bubblewrap/sandbox-exec boundary")
	}
	gradle, err := exec.LookPath("gradle")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real host gradle to bootstrap the wrapper: %v", err)
	}
	java, err := exec.LookPath("java")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a real host JDK: %v", err)
	}
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Fatalf("CV_TOOLENTRY_REAL_GRADLE=1 requires a complete host JDK with javac: %v", err)
	}
	javaHome := ""
	if resolved, err := filepath.EvalSymlinks(java); err == nil {
		javaHome = filepath.Dir(filepath.Dir(resolved))
	}
	javaVersion, err := exec.Command(java, "-version").CombinedOutput()
	if err != nil {
		t.Fatalf("host java -version: %v\n%s", err, javaVersion)
	}
	t.Logf("real host JDK evidence: java=%s javac=%s home=%s\n%s", java, javac, javaHome, javaVersion)

	clearToolchainTestEnv(t)
	useRealSandboxProbe(t)
	t.Setenv("PATH", emptyHostPath(t))
	jdkBinDir := filepath.Dir(java)

	// The team first: its own worktree is the fixture project.
	tk, wt, tmp := unitToolchainTeamWithDirs(t, "", []string{jdkBinDir})

	// The project fixture: a minimal Java library with main and test source
	// sets, so compileJava and compileTestJava both have real work.
	writeTextFile(t, filepath.Join(wt, "settings.gradle"), "rootProject.name = 'gradle-check-fixture'\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "build.gradle"), "plugins { id 'java' }\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "main", "java", "Fixture.java"),
		"public class Fixture { public static String hello() { return \"compiled\"; } }\n", 0o644)
	writeTextFile(t, filepath.Join(wt, "src", "test", "java", "FixtureTest.java"),
		"public class FixtureTest { public void unused() { Fixture.hello(); } }\n", 0o644)

	// Bootstrap the real wrapper from the host gradle (bounded).
	wrapCtx, wrapCancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer wrapCancel()
	wrapCmd := exec.CommandContext(wrapCtx, gradle, "wrapper", "--gradle-version", "8.10", "--no-daemon")
	wrapCmd.Dir = wt
	wrapOut, err := wrapCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gradle wrapper bootstrap: %v\n%s", err, wrapOut)
	}
	for _, f := range []string{"gradlew", "gradle/wrapper/gradle-wrapper.properties"} {
		if _, err := os.Stat(filepath.Join(wt, f)); err != nil {
			t.Fatalf("wrapper bootstrap did not produce %s: %v", f, err)
		}
	}

	// The wrapper's JDK selection: the same candidate strategy selects the
	// real configured JDK home for the wrapper flow before the compile.
	launch, additions, closeFn, err := tk.toolchainEnv(context.Background(), []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	if err != nil {
		t.Fatalf("wrapper JDK resolution failed: %v", err)
	}
	_ = launch
	javaHomeAdd := ""
	for _, a := range additions {
		if strings.HasPrefix(a, "JAVA_HOME=") {
			javaHomeAdd = strings.TrimPrefix(a, "JAVA_HOME=")
		}
	}
	if realHome, err := filepath.EvalSymlinks(javaHome); err != nil || javaHomeAdd != realHome {
		t.Fatalf("wrapper JAVA_HOME = %q, want the real configured JDK home %q (err %v)", javaHomeAdd, realHome, err)
	}
	closeFn()

	// The real formal check entry with the exact configured argv.
	sink := &memSink{}
	sink.artifactRoot = t.TempDir()
	tk.sink = sink
	res, err := tk.runCheckEvidence(context.Background(), []string{"./gradlew", "compileJava", "compileTestJava", "--no-daemon"}, wt, nil, EvidenceIdent{}, checkEvidenceRun{})
	if err != nil {
		t.Fatalf("real Gradle formal check failed: %v\n%s", err, res)
	}
	if !strings.Contains(res, "BUILD SUCCESSFUL") {
		t.Fatalf("real Gradle formal check output missing BUILD SUCCESSFUL:\n%s", res)
	}
	t.Logf("real Gradle formal check raw output:\n%s", res)
}
