//go:build darwin

package team

// Issue #1023: the macOS default-deny boundary grants the verified managed
// npm payload of a native model CLI launch end-to-end — through the actual
// launch grant derivation (sandboxLaunchReadGrants) with the launch argv
// and the PATH the entry's selected-services startup contract emits, not
// only a synthesized Selection.

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLaunchGrants1023ManagedNpmPayload(t *testing.T) {
	base := realPath(t, t.TempDir())
	work := filepath.Join(base, "projects", "demo")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(base, "managed", "model-cli", "pi")
	nm := filepath.Join(prefix, "lib", "node_modules")
	packageDir := filepath.Join(nm, "@mariozechner", "pi")
	shim := filepath.Join(prefix, "bin", "pi")
	entry := filepath.Join(packageDir, "cli.js")
	for _, d := range []string{work, packageDir, filepath.Dir(shim)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "package.json"), []byte(`{"name":"@mariozechner/pi"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(entry, shim); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"model-cli","name":"pi","package":"@mariozechner/pi","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// The PATH the initializer's selected-services startup contract emits
	// for this shape: the managed CLI bin first, then the managed Node
	// release bin, then the ambient entries.
	nodeBin := filepath.Join(base, "tools", "toolchain", "node", "darwin-arm64", "26.13.0", "bin")
	env := []string{"PATH=" + filepath.Join(prefix, "bin") + string(os.PathListSeparator) + nodeBin + string(os.PathListSeparator) + "/usr/bin"}

	// The trusted model dispatch marks the launch native: the payload
	// grant joins the entry-file grant.
	grants, err := sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, true)
	if err != nil {
		t.Fatalf("launch grants: %v", err)
	}
	if !slices.Contains(grants, entry) {
		t.Fatalf("entry file %q not granted: %v", entry, grants)
	}
	if !slices.Contains(grants, packageDir) {
		t.Fatalf("verified package payload %q not granted: %v", packageDir, grants)
	}
	for _, g := range grants {
		if g == prefix || g == nm || g == filepath.Join(prefix, "bin") || strings.HasPrefix(g, nodeBin) {
			t.Fatalf("grant %q reaches the prefix root, a PATH directory or the interpreter: %v", g, grants)
		}
	}

	// An ordinary entry never gains the payload grant, whatever its argv
	// or environment carries.
	grants, err = sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, false)
	if err != nil {
		t.Fatalf("non-identity grants: %v", err)
	}
	if slices.Contains(grants, packageDir) {
		t.Fatalf("non-identity launch granted the payload: %v", grants)
	}
	if !slices.Contains(grants, entry) {
		t.Fatalf("non-identity launch lost the entry-file grant: %v", grants)
	}

	// The boundary construction grants the payload as a read subpath and
	// never as a writable directory.
	layout, err := sandboxPathsReadGrant([]string{entry}, work, []string{work}, grants, false)
	if err != nil {
		t.Fatalf("sandbox layout: %v", err)
	}
	if !slices.Contains(layout.readable, packageDir) {
		t.Fatalf("payload %q is not a read subpath: %v", packageDir, layout.readable)
	}
	for _, w := range layout.writable {
		if w == packageDir || containsPath(packageDir, w) {
			t.Fatalf("payload %q became writable: %v", packageDir, layout.writable)
		}
	}
	if slices.Contains(layout.writable, packageDir) {
		t.Fatalf("payload %q is writable", packageDir)
	}

	// Without the completion record (a host or user install) the grant
	// stays exactly the entry file.
	if err := os.Remove(filepath.Join(prefix, managedModelCLIMarkerName)); err != nil {
		t.Fatal(err)
	}
	grants, err = sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, true)
	if err != nil {
		t.Fatalf("unmarked grants: %v", err)
	}
	if slices.Contains(grants, packageDir) {
		t.Fatalf("prefix without a completion record granted the payload: %v", grants)
	}
}
