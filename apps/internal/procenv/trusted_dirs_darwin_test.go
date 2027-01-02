//go:build darwin

package procenv

// Issue #1220: macOS ships hard-linked system Java launchers at
// /usr/bin/java and /usr/bin/javac. They dispatch to JAVA_HOME or
// /usr/libexec/java_home; deriving an installation home from them yields
// /usr and makes the launcher re-execute itself. The reusable rejection
// must catch the exact resolved launcher paths, and a direct symbolic link
// to them must not bypass the check. Real JDK installations elsewhere stay
// untouched.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDarwinJavaSystemLauncherRejectsSystemLaunchers(t *testing.T) {
	// Every macOS installation ships the stub launchers; their presence is
	// part of the platform, not an environmental excuse.
	for _, launcher := range []string{"/usr/bin/java", "/usr/bin/javac"} {
		if _, err := os.Stat(launcher); err != nil {
			t.Fatalf("macOS must ship %s: %v", launcher, err)
		}
		if !DarwinJavaSystemLauncher(launcher) {
			t.Fatalf("system launcher %s was not rejected", launcher)
		}
	}
}

func TestDarwinJavaSystemLauncherSymlinkCannotBypass(t *testing.T) {
	root := t.TempDir()
	one := filepath.Join(root, "alias-one")
	if err := os.Symlink("/usr/bin/java", one); err != nil {
		t.Fatal(err)
	}
	two := filepath.Join(root, "alias-two")
	if err := os.Symlink(one, two); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{one, two} {
		if !DarwinJavaSystemLauncher(alias) {
			t.Fatalf("symlink %s to the system launcher was not rejected", alias)
		}
		if _, err := ExecutableLookup(alias, nil); err == nil {
			t.Fatalf("lookup accepted %s as an absolute command", alias)
		}
		if _, err := ExecutableLookup(filepath.Base(alias), []string{root}); err == nil {
			t.Fatalf("lookup accepted %s as a bare command", alias)
		}
	}
	javacAlias := filepath.Join(root, "alias-javac")
	if err := os.Symlink("/usr/bin/javac", javacAlias); err != nil {
		t.Fatal(err)
	}
	if !DarwinJavaSystemLauncher(javacAlias) {
		t.Fatalf("symlink %s to the system javac was not rejected", javacAlias)
	}
}

func TestDarwinJavaSystemLauncherKeepsAdjacentSystemToolsUsable(t *testing.T) {
	// The rejection is exact: other /usr/bin entries — including the
	// sandbox tool itself — are never mistaken for Java launchers.
	if DarwinJavaSystemLauncher("/usr/bin/sandbox-exec") {
		t.Fatalf("/usr/bin/sandbox-exec was wrongly reported as a Java launcher")
	}
	if DarwinJavaSystemLauncher("/usr/bin/env") {
		t.Fatalf("/usr/bin/env was wrongly reported as a Java launcher")
	}
}
