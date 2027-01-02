package node

// JVM managed-home verification for the platform verify attempt (#1015):
// the attempt environment carries the shared procenv JVM user.home pin,
// and a real java child started through the real sandbox boundary as an
// actual Runner verification command is proved to consume it. Hosts
// without a JDK run only the composition tests and skip the real-JVM
// probe; the pin construction itself has no JDK dependency.

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// hostJDK returns the path of a real host JDK java launcher, or "" when
// none is available: on PATH, under JAVA_HOME, or among the worker's
// preinstalled JDK directories.
func hostJDK() string {
	if p, err := exec.LookPath("java"); err == nil {
		return p
	}
	if jh := os.Getenv("JAVA_HOME"); jh != "" {
		p := filepath.Join(jh, "bin", "java")
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	if m, _ := filepath.Glob("/home/daming/jdk/*/bin/java"); len(m) > 0 {
		return m[0]
	}
	return ""
}

// TestVerifyAttemptEnvPinsJVMHome: the composed acceptance environment
// always carries the quoted managed user.home pin, purely managed — no
// ambient JVM option of any kind reaches it — whether or not the host has
// a JDK installed.
func TestVerifyAttemptEnvPinsJVMHome(t *testing.T) {
	t.Setenv("JAVA_TOOL_OPTIONS", `-Duser.home="/host/jvm" -javaagent:/evil.jar`)
	t.Setenv("_JAVA_OPTIONS", `-Duser.home=/host/jvm-opts`)
	work := t.TempDir()
	scratch, env, _ := verifyTestEnv(t, work)
	home := filepath.Join(scratch, "home")
	want := `-Duser.home="` + home + `"`
	found := false
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "JAVA_TOOL_OPTIONS":
			found = true
			if v != want {
				t.Fatalf("JAVA_TOOL_OPTIONS = %q, want purely managed pin %q", v, want)
			}
		case "_JAVA_OPTIONS":
			t.Fatalf("ambient _JAVA_OPTIONS entered the attempt environment")
		}
	}
	if !found {
		t.Fatalf("attempt environment carries no JVM user.home pin: %v", env)
	}
}

// TestVerifyCommandRealJavaConsumesManagedHome runs an actual java child as
// a Runner verification command through the real sandbox and the composed
// attempt environment. The JVM fills user.home from the account database,
// never from HOME, so the pin being consumed — with a space-bearing
// attempt scratch also exercising the quoting — is verified end to end.
// Hosts without a JDK skip the probe; the composition itself is asserted
// unconditionally above.
func TestVerifyCommandRealJavaConsumesManagedHome(t *testing.T) {
	java := hostJDK()
	if java == "" {
		t.Skip("no host JDK available; JVM consumption not verified in this run")
	}
	requireRealVerifySandbox(t)
	work := t.TempDir()
	// A scratch root with a space exercises the quoted pin: an unquoted
	// -Duser.home makes the JVM refuse to start under such a path.
	scratchBase, err := os.MkdirTemp("", "cv jvm probe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(scratchBase) })
	scratch := filepath.Join(scratchBase, "attempt scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	env, _, err := verifyAttemptEnv(work, scratch)
	if err != nil {
		t.Fatalf("verify attempt environment: %v", err)
	}
	// The JDK is authorized through the same controlled PATH the attempt
	// already scopes executable lookup with: its bin directory is the
	// trusted tool directory, so the sandbox carries the verified JDK root
	// and the exact launcher entry — no unrelated host tree.
	toolPath := []string{filepath.Dir(java)}
	home := filepath.Join(scratch, "home")

	boxed, err := verifySandboxArgv(t.Context(), []string{java, "-XshowSettings:properties", "-version"}, work, []string{scratch}, toolPath, nil)
	if err != nil {
		t.Fatalf("filesystem isolation unavailable: %v", err)
	}
	var out boundedBuffer
	cmd := verifyCommandLauncher(context.Background(), boxed...)
	cmd.Dir = work
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandboxed java child: %v\noutput: %s", err, out.String())
	}
	if want := " user.home = " + home + "\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("JVM user.home not pinned to %s\noutput: %s", home, out.String())
	}
	if strings.Contains(out.String(), "/host/jvm") || strings.Contains(out.String(), "host home") {
		t.Fatalf("ambient JVM options reached the sandboxed child\noutput: %s", out.String())
	}
}
