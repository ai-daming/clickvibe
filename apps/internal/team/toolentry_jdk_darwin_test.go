//go:build darwin

package team

// macOS-only unit tests of the #1198 launcher rejection and installation
// discovery: /usr/bin/java and /usr/bin/javac are never a JDK home, and the
// standard system and per-user installation locations are discovered,
// including installs reached through a symbolic link.

import (
	"os"
	"path/filepath"
	"testing"
)

func TestJdkSystemLauncherPathRejectsUsrBinStubs(t *testing.T) {
	for _, p := range []string{"/usr/bin/java", "/usr/bin/javac"} {
		if !jdkSystemLauncherPath(p) {
			t.Fatalf("jdkSystemLauncherPath(%q) = false, want true", p)
		}
	}
	for _, p := range []string{
		"/Library/Java/JavaVirtualMachines/temurin-21.jdk/Contents/Home/bin/java",
		"/opt/homebrew/opt/openjdk@21/bin/java",
		"/usr/local/bin/java",
	} {
		if jdkSystemLauncherPath(p) {
			t.Fatalf("jdkSystemLauncherPath(%q) = true, want false", p)
		}
	}
}

func TestJdkHomeFromBinaryNeverDerivesUsr(t *testing.T) {
	for _, p := range []string{"/usr/bin/java", "/usr/bin/javac"} {
		if home := jdkHomeFromBinary(p); home != "" {
			t.Fatalf("jdkHomeFromBinary(%q) = %q, want \"\": the macOS system launcher must never yield a JDK home", p, home)
		}
	}
	if home := jdkHomeFromBinary("/Library/Java/JavaVirtualMachines/temurin-21.jdk/Contents/Home/bin/java"); home != "/Library/Java/JavaVirtualMachines/temurin-21.jdk/Contents/Home" {
		t.Fatalf("real install home = %q", home)
	}
}

func TestJdkHostHomesDiscoversRealAndSymlinkedInstalls(t *testing.T) {
	base := t.TempDir()
	vms := filepath.Join(base, "Library", "Java", "JavaVirtualMachines")
	home := filepath.Join(vms, "temurin-21.jdk", "Contents", "Home")
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "bin", "java"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A symlinked install (an IDE-managed JVM link) must be discovered and
	// resolved to its real home.
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHome, filepath.Join(vms, "ide-jvm")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", base)
	var gotReal, gotLink *jdkHostHome
	homes := jdkHostHomes()
	for i, h := range homes {
		switch {
		case h.Real == realHome && h.Path == filepath.Join(vms, "temurin-21.jdk", "Contents", "Home"):
			gotReal = &homes[i]
		case h.Real == realHome && filepath.Dir(filepath.Dir(h.Path)) == vms:
			gotLink = &homes[i]
		}
	}
	// The system location (/Library/...) may hold further installs on a
	// developer host; those are reported as-is and not asserted here.
	if gotReal == nil || gotLink == nil {
		t.Fatalf("jdkHostHomes = %+v, want the real install and the symlinked one (both resolving to %s)", homes, realHome)
	}
	if gotReal.Path == gotReal.Real {
		t.Fatalf("real install = %+v, want Path distinct from Real", gotReal)
	}
	if filepath.Base(filepath.Dir(filepath.Dir(gotLink.Path))) != vms || gotLink.Path == gotReal.Path {
		t.Fatalf("symlinked install = %+v, want the discovered ide-jvm link path", gotLink)
	}
}
