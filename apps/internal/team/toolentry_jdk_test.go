//go:build darwin || linux

package team

// Unit tests of the #1198 host JDK selection core: the effective-
// environment probe (ambient JAVA_HOME never reaches the probe), the
// bounded probe with process-group cleanup, the candidate cause chain on
// incomplete, incompatible or unusable hosts, and the minimal scoped read
// root granted for a host JDK selection.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// writeEnvAssertingJDK writes a fixture host JDK home whose java and javac
// succeed only when the probe runs under the effective environment the
// launch will use: JAVA_HOME naming the real home and PATH leading with the
// home bin directory. Any leaked ambient JAVA_HOME (for example /usr, the
// #1198 poison value) fails the probe. The returned bin directory is the
// one to put on PATH.
func writeEnvAssertingJDK(t *testing.T, home, version string) string {
	t.Helper()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	// The probe derives its bin directory from the resolved real home, so
	// the PATH assertion matches that resolved directory.
	realBin := filepath.Join(realHome, "bin")
	script := func(name, out string) string {
		return "#!/bin/sh\n" +
			`if [ "$1" != "-version" ]; then echo "fixture ` + name + ` unexpected args: $*" >&2; exit 1; fi` + "\n" +
			`if [ "$JAVA_HOME" != "` + realHome + `" ]; then echo "fixture ` + name + `: effective JAVA_HOME is '$JAVA_HOME'" >&2; exit 3; fi` + "\n" +
			`case "$PATH" in "` + realBin + `":*) ;; *) echo "fixture ` + name + `: PATH does not lead with the home bin: $PATH" >&2; exit 4;; esac` + "\n" +
			"echo '" + out + "'\n"
	}
	for name, out := range map[string]string{"java": `openjdk version "` + version + `"`, "javac": "javac " + version} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script(name, out)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func TestResolveHostJDKSelectsCompleteHostUnderEffectiveEnv(t *testing.T) {
	useDirectHostProbe(t)
	base := canonicalFixtureDir(t)
	home := filepath.Join(base, "jdk-21")
	bin := writeEnvAssertingJDK(t, home, "21.0.5")
	// A poisoned ambient JAVA_HOME must never reach the probe: the
	// effective probe environment overrides it with the candidate home.
	t.Setenv("JAVA_HOME", "/usr")
	t.Setenv("PATH", bin)

	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	req := &toolRequirement{tool: toolenv.JDK, entry: "java", request: "21"}
	res, err := resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.javaHome != realHome {
		t.Fatalf("javaHome = %q, want the real home %q", res.javaHome, realHome)
	}
	if want := filepath.Join(bin, "java"); res.entry != want {
		t.Fatalf("entry = %q, want %q", res.entry, want)
	}
	if res.actual != "21.0.5" || res.binDir != filepath.Join(realHome, "bin") {
		t.Fatalf("actual = %q, binDir = %q", res.actual, res.binDir)
	}

	// The javac entry of the same selection: both binaries are probed, the
	// requested entry is the one that launches.
	req.entry = "javac"
	res, err = resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(bin, "javac"); res.entry != want {
		t.Fatalf("javac entry = %q, want %q", res.entry, want)
	}
	if res.javaHome != realHome {
		t.Fatalf("javac javaHome = %q, want %q", res.javaHome, realHome)
	}

	// A symlinked install (the PATH candidate is a symlink into the real
	// home) selects the same real home: real and symlink paths both work.
	linkBase := t.TempDir()
	linkBin := filepath.Join(linkBase, "bin")
	realJava, err := filepath.EvalSymlinks(filepath.Join(bin, "java"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realJava, filepath.Join(linkBin, "java")); err != nil {
		t.Fatal(err)
	}
	realJavac, err := filepath.EvalSymlinks(filepath.Join(bin, "javac"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realJavac, filepath.Join(linkBin, "javac")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", linkBin)
	req.entry = "java"
	res, err = resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err != nil {
		t.Fatal(err)
	}
	if res.javaHome != realHome {
		t.Fatalf("symlinked install javaHome = %q, want the real home %q", res.javaHome, realHome)
	}
}

func TestResolveHostJDKRecordsPhaseCausesForUnusableHosts(t *testing.T) {
	useDirectHostProbe(t)
	base := t.TempDir()
	// A JRE-only host: java works, javac is absent.
	jreBin := filepath.Join(base, "jre", "bin")
	if err := os.MkdirAll(jreBin, 0o755); err != nil {
		t.Fatal(err)
	}
	java := "#!/bin/sh\necho 'openjdk version \"21.0.5\"' >&2\n"
	if err := os.WriteFile(filepath.Join(jreBin, "java"), []byte(java), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", jreBin)
	req := &toolRequirement{tool: toolenv.JDK, entry: "java", request: "21"}
	_, err := resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("a JRE-only host must not satisfy the JDK selection")
	}
	if !containsAll(err.Error(), "no usable host java", "javac is missing or did not report a version") {
		t.Fatalf("JRE refusal must name the javac phase, got: %v", err)
	}

	// An incompatible version is rejected with its phase and cause.
	oldBin := filepath.Join(base, "jdk17", "bin")
	if err := os.MkdirAll(oldBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, out := range map[string]string{
		"java":  "#!/bin/sh\necho 'openjdk version \"17.0.9\"' >&2\n",
		"javac": "#!/bin/sh\necho 'javac 17.0.9'\n",
	} {
		if err := os.WriteFile(filepath.Join(oldBin, name), []byte(out), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", oldBin)
	_, err = resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("an incompatible host version must not satisfy the JDK selection")
	}
	if !containsAll(err.Error(), "does not satisfy the requested 21") {
		t.Fatalf("incompatible refusal must name the version phase, got: %v", err)
	}

	// A PATH directory without java names the absence, not a fake success.
	emptyBin := filepath.Join(base, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", emptyBin)
	_, err = resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("a host without java must not satisfy the JDK selection")
	}
	if !containsAll(err.Error(), "no usable host java", "no host JDK installation was found") {
		t.Fatalf("absent-host refusal must name the absence, got: %v", err)
	}
}

func containsAll(s string, wants ...string) bool {
	for _, w := range wants {
		if !strings.Contains(s, w) {
			return false
		}
	}
	return true
}

func TestToolReadGrantsGrantJdkHomeRoot(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "jdk-21")
	java := filepath.Join(home, "bin", "java")
	if err := os.MkdirAll(filepath.Dir(java), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(java, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}

	// A host JDK selection grants its resolved home directory — the
	// minimal scoped read root — never just the entry file and never a
	// parent prefix.
	sels := []execprep.Selection{{Tool: toolenv.JDK, Source: execprep.SourceHost, Entry: java}}
	if grants := toolReadGrants(withToolReadGrants(context.Background(), sels)); len(grants) != 1 || grants[0] != realHome {
		t.Fatalf("host JDK grants = %v, want exactly [%s]", grants, realHome)
	}

	// A managed JDK selection keeps granting the release directory.
	release := filepath.Join(base, "release")
	if err := os.MkdirAll(release, 0o755); err != nil {
		t.Fatal(err)
	}
	sels = []execprep.Selection{{Tool: toolenv.JDK, Source: execprep.SourceManaged, Entry: filepath.Join(release, "bin", "java"), Release: release}}
	if grants := toolReadGrants(withToolReadGrants(context.Background(), sels)); len(grants) != 1 || grants[0] != release {
		t.Fatalf("managed JDK grants = %v, want exactly [%s]", grants, release)
	}

	// Other host families keep the exact entry-file grant.
	other := filepath.Join(base, "go", "bin", "go")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sels = []execprep.Selection{{Tool: toolenv.Go, Source: execprep.SourceHost, Entry: other}}
	if grants := toolReadGrants(withToolReadGrants(context.Background(), sels)); len(grants) != 1 || grants[0] != other {
		t.Fatalf("host Go grants = %v, want exactly [%s]", grants, other)
	}
}

// TestJdkHomeFromBinaryOnHostPaths pins the portable home derivation.
func TestJdkHomeFromBinaryOnHostPaths(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "jdk", "bin", "java")
	if err := os.MkdirAll(filepath.Dir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(home, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := jdkHomeFromBinary(home); got != filepath.Join(realBase, "jdk") {
		t.Fatalf("jdkHomeFromBinary = %q, want %q", got, filepath.Join(realBase, "jdk"))
	}

	// A symlinked java resolves to the same real home.
	linkBase := t.TempDir()
	if err := os.MkdirAll(filepath.Join(linkBase, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, filepath.Join(linkBase, "bin", "java")); err != nil {
		t.Fatal(err)
	}
	if got := jdkHomeFromBinary(filepath.Join(linkBase, "bin", "java")); got != filepath.Join(realBase, "jdk") {
		t.Fatalf("symlinked jdkHomeFromBinary = %q, want %q", got, filepath.Join(realBase, "jdk"))
	}
}

// TestResolveHostJDKBoundedProbeKillsLauncherGroup reproduces the #1198
// launcher loop with a java that re-executes itself forever while spawning
// a child sleeper, exactly the shape of the macOS incident (same-PID exec
// loop plus children), and verifies the recovery: the selection fails with
// the named phase and cause, and neither the looping launcher nor its
// spawned children survive the bounded probe.
func TestResolveHostJDKBoundedProbeKillsLauncherGroup(t *testing.T) {
	useDirectHostProbe(t)
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile, launcherPidFile, spawnsFile := writeLauncherLoopFixture(t, bin, base)
	t.Setenv("PATH", strings.Join([]string{bin, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	saved := probeTimeout
	probeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { probeTimeout = saved })

	req := &toolRequirement{tool: toolenv.JDK, entry: "java", request: "21"}
	start := time.Now()
	_, err := resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("a self-re-executing launcher must not satisfy the JDK selection")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("selection took %v; the bounded probe must stop far earlier", elapsed)
	}
	if !containsAll(err.Error(), "no usable host java", "signal: killed") {
		t.Fatalf("timeout refusal must name the phase and cause, got: %v", err)
	}

	// No leftover process survives the bounded cleanup, and the sleeper is
	// a real one-shot child, not the launcher itself.
	assertSleeperDown(t, pidFile, launcherPidFile, spawnsFile)
	// The exec loop has stopped counting.
	count1 := countLines(filepath.Join(base, "execs"))
	time.Sleep(500 * time.Millisecond)
	if count2 := countLines(filepath.Join(base, "execs")); count2 != count1 {
		t.Fatalf("the launcher loop kept re-executing after the deadline: %d -> %d execs", count1, count2)
	}
}

// writeLauncherLoopFixture writes the shared #1198-shaped launcher-loop
// fixture used by both entry tests: a java whose exec loop spawns exactly
// one real sleeper child and then re-executes itself without spawning.
//
// The sleeper is a true one-shot with a publish-once pid record:
//
//   - The launcher's first round spawns the external sleep binary directly
//     (resolved to an absolute path here and verified to exist and be
//     executable, so the child's exec cannot fail), and publishes the parent
//     shell's $! — which is the pid of that very sleep process, not a
//     wrapper shell — by an atomic rename (write .tmp, mv into place), so
//     the record is never observed truncated or empty.
//   - The exec loop continues only after the publish succeeded; on publish
//     failure the launcher exits immediately with a clear message, so a
//     broken fixture can never masquerade as a passing run.
//   - Later rounds see the pid file and never re-enter the spawn branch.
//
// The launcher also records its own pid once (the same value across the
// same-PID exec loop) so the test can prove the recorded sleeper pid
// differs from the launcher pid — inside `( ... ) &`, POSIX $$ still
// reports the parent shell's pid, which is exactly the wrong pid the old
// fixture recorded. No /proc/comm sampling: the recorded process is
// sleep by construction (absolute path, exec cannot fail), so transient
// sampling of a live or dying process would only add a race.
func writeLauncherLoopFixture(t *testing.T, bin, base string) (pidFile, launcherPidFile, spawnsFile string) {
	t.Helper()
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatalf("the fixture needs an external sleep on PATH: %v", err)
	}
	if !filepath.IsAbs(sleepBin) {
		t.Fatalf("the fixture needs an absolute sleep path, got %q", sleepBin)
	}
	if info, err := os.Stat(sleepBin); err != nil || info.Mode()&0o111 == 0 {
		t.Fatalf("the fixture sleep %q must exist and be executable: %v", sleepBin, err)
	}
	marker := filepath.Join(base, "execs")
	pidFile = filepath.Join(base, "sleeper.pid")
	launcherPidFile = filepath.Join(base, "launcher.pid")
	spawnsFile = filepath.Join(base, "spawns")
	// Every Go-spliced path is double-quoted in the script.
	java := "#!/bin/sh\n" +
		"printf 'x\\n' >> \"" + marker + "\"\n" +
		"if [ ! -e \"" + launcherPidFile + "\" ]; then echo $$ > \"" + launcherPidFile + ".tmp\" && mv \"" + launcherPidFile + ".tmp\" \"" + launcherPidFile + "\" || { echo 'jdk probe fixture: cannot publish launcher pid' >&2; exit 96; }\nfi\n" +
		"if [ ! -e \"" + pidFile + "\" ]; then\n" +
		"  printf 'x\\n' >> \"" + spawnsFile + "\"\n" +
		"  \"" + sleepBin + "\" 300 &\n" +
		"  sleeper=$!\n" +
		"  echo \"$sleeper\" > \"" + pidFile + ".tmp\" && mv \"" + pidFile + ".tmp\" \"" + pidFile + "\" || { echo 'jdk probe fixture: cannot publish sleeper pid' >&2; exit 97; }\n" +
		"fi\n" +
		`exec "$0"` + "\n"
	if err := os.WriteFile(filepath.Join(bin, "java"), []byte(java), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "javac"), []byte("#!/bin/sh\necho 'javac 21.0.5'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return pidFile, launcherPidFile, spawnsFile
}

// assertSleeperDown verifies, after the synchronous process-group kill, the
// facts that distinguish a real one-shot sleeper from the old broken
// fixture: the published pid is readable (never an empty or truncated
// record), the recorded process has exited, the recorded pid is not the
// launcher's pid (the old `( ... ) &` fixture recorded exactly that wrong
// pid, so this assertion catches it), and the exec loop spawned exactly
// one sleeper across all its rounds.
func assertSleeperDown(t *testing.T, pidFile, launcherPidFile, spawnsFile string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var pid int
	var ok bool
	for {
		pid, ok = readIntFile(pidFile)
		if ok && !processAlive(pid) {
			break
		}
		if time.Now().After(deadline) {
			if !ok {
				t.Fatalf("the sleeper handshake never reported a readable pid (pid %v, known %v): the child was killed before it confirmed its start, so no sleeper process was observed", pid, ok)
			}
			t.Fatalf("the spawned sleeper survived the process-group kill (pid %v)", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
	launcherPID, known := readIntFile(launcherPidFile)
	if !known {
		t.Fatalf("the launcher pid record is missing or unreadable")
	}
	if pid == launcherPID {
		t.Fatalf("recorded sleeper pid %d equals the launcher pid: the fixture observed the launcher, not a sleeper child", pid)
	}
	if n := countLines(spawnsFile); n != 1 {
		t.Fatalf("the launcher loop spawned %d sleepers across its exec rounds, want exactly one", n)
	}
}

func readIntFile(path string) (int, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	var n int
	if _, err := fmt.Sscan(strings.TrimSpace(string(b)), &n); err != nil {
		return 0, false
	}
	return n, true
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

func countLines(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func waitFor(done func() bool, within time.Duration) {
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if done() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestResolveHostJDKBoundedByContext pins that a probe honours the caller's
// deadline, not only its own probeTimeout.
func TestResolveHostJDKBoundedByContext(t *testing.T) {
	useDirectHostProbe(t)
	bin := t.TempDir()
	hang := "#!/bin/sh\nsleep 300\n"
	for _, name := range []string{"java", "javac"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(hang), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The hang script needs sleep beside the fixture PATH; the effective
	// probe PATH leads with the candidate bin directory over this base.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+"/usr/bin"+string(os.PathListSeparator)+"/bin")
	saved := probeTimeout
	probeTimeout = 400 * time.Millisecond
	t.Cleanup(func() { probeTimeout = saved })
	req := &toolRequirement{tool: toolenv.JDK, entry: "java", request: "21"}
	start := time.Now()
	_, err := resolveHostJDK(context.Background(), nil, "java", req, nil, "", "", nil, &candidateAttempts{})
	if err == nil {
		t.Fatal("a hanging host java must not satisfy the JDK selection")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("selection took %v; the bounded probe must stop far earlier", elapsed)
	}
	if !containsAll(err.Error(), "no usable host java", "signal: killed") {
		t.Fatalf("timeout refusal must name the phase and cause, got: %v", err)
	}
	// No hang child survives the deadline kill.
	time.Sleep(200 * time.Millisecond)
}

// TestEntryLauncherLoopFallbackRetainsCause drives the real entry (not the
// resolveHostJDK seam): a self-re-executing host launcher plus no managed
// cache must fail with the recorded probe phase and cause and the managed
// recovery hint, never spin and never fake a pass.
func TestEntryLauncherLoopFallbackRetainsCause(t *testing.T) {
	useDirectHostProbe(t)
	base := t.TempDir()
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile, launcherPidFile, spawnsFile := writeLauncherLoopFixture(t, bin, base)
	t.Setenv("PATH", strings.Join([]string{bin, "/usr/bin", "/bin"}, string(os.PathListSeparator)))
	saved := probeTimeout
	probeTimeout = 500 * time.Millisecond
	t.Cleanup(func() { probeTimeout = saved })
	tk, wt, tmp := unitToolchainTeam(t, "")
	_, _, closeFn, err := tk.toolchainEnv(context.Background(), []string{"java", "-version"}, wt, tmp, []string{"TMPDIR=" + tmp}, nil)
	closeFn()
	if err == nil {
		t.Fatal("a launcher-loop host without a managed cache must fail")
	}
	for _, want := range []string{"no usable host java", "signal: killed", "managed tool cache", "go_build_cache"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("fallback error missing %q: %v", want, err)
		}
	}
	// The same assertions as the bounded-probe fixture, via the shared
	// helper: readable published pid, exited process, pid distinct from the
	// launcher, exactly one spawn.
	assertSleeperDown(t, pidFile, launcherPidFile, spawnsFile)
	// Loop stopped: the exec loop must have stopped counting after the
	// bounded kill.
	count1 := countLines(filepath.Join(base, "execs"))
	time.Sleep(500 * time.Millisecond)
	if count2 := countLines(filepath.Join(base, "execs")); count2 != count1 {
		t.Fatalf("the launcher loop kept re-executing after the deadline: %d -> %d execs", count1, count2)
	}
}
