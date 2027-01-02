//go:build darwin || linux

package team

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
	if javaVersion == "" {
		return fixtureJDK{}, false
	}
	if runtime.GOOS == "darwin" {
		// The macOS fixture copies the pinned Gradle Wrapper 8.11.1, whose
		// supported Java runtime window is 17–23. The Linux acceptance drives
		// an external CV_GRADLE_FIXTURE project that may use another wrapper
		// version, so it only requires a working java+javac pair reporting one
		// matching nonempty version.
		// https://docs.gradle.org/8.11.1/userguide/compatibility.html#java_runtime
		major, _ := strconv.Atoi(strings.SplitN(javaVersion, ".", 2)[0])
		if major < 17 || major > 23 {
			return fixtureJDK{}, false
		}
	}
	javacOut, err := boundedHostRun(t, []string{javacPath, "-version"}, t.TempDir(), env, 10*time.Second)
	if err != nil || parseJDKProbe(javacOut) != javaVersion {
		t.Logf("JDK javac probe for %s: %v\n%s", home, err, javacOut)
		return fixtureJDK{}, false
	}
	return fixtureJDK{home: home, version: javaVersion}, true
}

// discoverFixtureJDK finds the expected real JDK from an independent
// trusted complete-JDK entry. macOS: the standard-installation discovery
// (the production trusted source, which also covers symlinked and
// IDE-managed installs); a host without a working complete JDK is the
// fixture's one genuine missing prerequisite, so it skips and names the
// unexecuted scope. Linux: LookPath("javac") — a javac only exists in a
// complete JDK, never in a JRE or a launcher-only install — resolved to its
// real installation home; an opted-in Linux acceptance without a working
// supported JDK fails with a precise prerequisite diagnostic instead of
// silently skipping.
func discoverFixtureJDK(t *testing.T) fixtureJDK {
	t.Helper()
	if runtime.GOOS == "darwin" {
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
	javac, err := exec.LookPath("javac")
	if err != nil {
		t.Fatalf("the opted-in Linux Gradle acceptance (CV_GRADLE_FIXTURE) requires a real complete host JDK: "+
			"no javac on PATH (%v). "+
			"Install a real JDK (for example Temurin 21) or name it through the configured development-tool directories; "+
			"the fixture does not derive a home from a java launcher", err)
	}
	real := javac
	if r, err := filepath.EvalSymlinks(javac); err == nil {
		real = r
	}
	home := jdkHomeFromBinary(real)
	if home == "" {
		t.Fatalf("the opted-in Linux Gradle acceptance (CV_GRADLE_FIXTURE) requires a real complete host JDK: "+
			"javac at %s does not name an installation home", real)
	}
	jdk, ok := verifyFixtureJDK(t, home)
	if !ok {
		t.Fatalf("the opted-in Linux Gradle acceptance (CV_GRADLE_FIXTURE) requires a real complete host JDK: "+
			"the discovered home %s (from javac %s) does not offer a working java+javac pair", home, real)
	}
	return jdk
}
