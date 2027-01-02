package procenv

// JVM user.home pin tests (#1015): the pin is part of the shared managed
// preparation, purely managed, and survives space-bearing and Windows-style
// managed homes without a fallback.

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPreparePinsJVMUserHome(t *testing.T) {
	root := t.TempDir()
	// Ambient JVM options never steer the managed composition: Prepare
	// emits the pin from the managed home alone.
	t.Setenv("JAVA_TOOL_OPTIONS", `-Duser.home="/host/jvm" -Xmx64m`)
	t.Setenv("_JAVA_OPTIONS", `-Duser.home=/host/jvm-opts`)
	home := filepath.Join(root, "home")
	env, err := Prepare(home, filepath.Join(root, "tmp"))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := envMap(env)
	for k := range got {
		if k == "_JAVA_OPTIONS" {
			t.Fatalf("ambient _JAVA_OPTIONS entered the managed environment")
		}
	}
	tmp := filepath.Join(root, "tmp")
	want := `-Duser.home="` + home + `"`
	if runtime.GOOS == "darwin" {
		// #1217: the managed JVM runtime temp pin travels in the same
		// entry, after the user.home pin.
		want += ` -Djava.io.tmpdir="` + tmp + `"`
	}
	if got["JAVA_TOOL_OPTIONS"] != want {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q, want purely managed pin %q", got["JAVA_TOOL_OPTIONS"], want)
	}
}

func TestJVMHomeEnvQuotesSpaceBearingAndBackslashPaths(t *testing.T) {
	if got, want := jvmHomeEnv("/managed root/home"), `JAVA_TOOL_OPTIONS=-Duser.home="/managed root/home"`; got != want {
		t.Fatalf("jvmHomeEnv = %q, want %q", got, want)
	}
	// A Windows absolute path keeps its separators: the JVM launcher does
	// not treat backslashes as escapes inside the quoted value (verified on
	// JDK 21.0.1 and 25.0.2), so no slash rewriting is applied.
	if got, want := jvmHomeEnv(`C:\Users\Da ming\home`), `JAVA_TOOL_OPTIONS=-Duser.home="C:\Users\Da ming\home"`; got != want {
		t.Fatalf("jvmHomeEnv = %q, want %q", got, want)
	}
	// The quotes are the JVM launcher's token quoting: they wrap the value
	// only, so the property value itself never carries quote characters.
	v := strings.TrimPrefix(jvmHomeEnv("/h"), "JAVA_TOOL_OPTIONS=")
	if strings.HasPrefix(v, `"`) || !strings.HasPrefix(v, `-Duser.home="`) {
		t.Fatalf("pin value %q does not quote only the property value", v)
	}
}

func TestPrepareSpaceBearingHomeIsQuotedInThePin(t *testing.T) {
	root, err := os.MkdirTemp("", "cv space probe-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	home := filepath.Join(root, "managed home")
	tmp := filepath.Join(root, "task tmp")
	env, err := Prepare(home, tmp)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	got := envMap(env)
	want := `-Duser.home="` + home + `"`
	if runtime.GOOS == "darwin" {
		want += ` -Djava.io.tmpdir="` + tmp + `"`
	}
	if got["JAVA_TOOL_OPTIONS"] != want {
		t.Fatalf("JAVA_TOOL_OPTIONS = %q, want quoted pin %q", got["JAVA_TOOL_OPTIONS"], want)
	}
}
