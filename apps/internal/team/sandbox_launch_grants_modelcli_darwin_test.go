//go:build darwin

package team

// Issue #1023: the macOS default-deny boundary grants the verified managed
// npm payload of a native model CLI launch end-to-end — through the actual
// launch grant derivation (sandboxLaunchReadGrants) with the launch argv
// and the PATH the entry's selected-services startup contract emits, not
// only a synthesized Selection. The verified payload is the managed
// prefix's global node_modules (single source: apps/internal/toolenv/
// modelcli.go), which npm fills with the pinned package and its hoisted
// required and optional dependencies (the actual published layouts:
// Codex's and Claude's platform binaries are sibling packages there, and
// Pi hoists dozens of transitive packages).

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

func TestLaunchGrants1023ManagedNpmPayload(t *testing.T) {
	base := realPath(t, t.TempDir())
	work := filepath.Join(base, "projects", "demo")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	pin := toolenv.ModelCLIPins["pi"]
	prefix := filepath.Join(base, "managed", "model-cli", "pi")
	nm := filepath.Join(prefix, "lib", "node_modules")
	packageDir := filepath.Join(nm, filepath.FromSlash(pin.Package))
	shim := filepath.Join(prefix, "bin", "pi")
	entry := filepath.Join(packageDir, "cli.js")
	hoisted := filepath.Join(nm, "hoisted-dep") // a sibling dependency package
	native := filepath.Join(nm, "platform-binary", "pi-native")
	for _, d := range []string{work, packageDir, filepath.Dir(shim), hoisted, filepath.Dir(native)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "package.json"), []byte(`{"name":"`+pin.Package+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(native, []byte("ELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(entry, shim); err != nil {
		t.Fatal(err)
	}
	if err := toolenv.WriteModelCLIMarker(prefix, toolenv.ModelCLIMarker{
		Tool: "model-cli", Name: "pi", Package: pin.Package, Version: pin.Version, Integrity: pin.Integrity,
	}); err != nil {
		t.Fatal(err)
	}

	// The PATH the initializer's selected-services startup contract emits
	// for this shape: the managed CLI bin first, then the managed Node
	// release bin, then the ambient entries.
	nodeBin := filepath.Join(base, "tools", "toolchain", "node", "darwin-arm64", "26.13.0", "bin")
	env := []string{"PATH=" + filepath.Join(prefix, "bin") + string(os.PathListSeparator) + nodeBin + string(os.PathListSeparator) + "/usr/bin"}

	// The trusted model dispatch marks the launch native: the verified
	// dependency payload grant joins the entry-file grant.
	grants, err := sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, true)
	if err != nil {
		t.Fatalf("launch grants: %v", err)
	}
	identityGrants := grants
	if !slices.Contains(grants, entry) {
		t.Fatalf("entry file %q not granted: %v", entry, grants)
	}
	if !slices.Contains(grants, nm) {
		t.Fatalf("verified dependency payload %q not granted: %v", nm, grants)
	}
	for _, g := range grants {
		if g == prefix || g == filepath.Join(prefix, "bin") || g == nodeBin || g == "/usr/bin" {
			t.Fatalf("grant %q reaches the prefix root, a PATH directory or the interpreter: %v", g, grants)
		}
	}

	// An ordinary entry never gains the payload grant, whatever its argv
	// or environment carries.
	grants, err = sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, false)
	if err != nil {
		t.Fatalf("non-identity grants: %v", err)
	}
	if slices.Contains(grants, nm) {
		t.Fatalf("non-identity launch granted the payload: %v", grants)
	}
	if !slices.Contains(grants, entry) {
		t.Fatalf("non-identity launch lost the entry-file grant: %v", grants)
	}

	// The boundary construction grants the payload as a read subpath and
	// never as a writable directory — the identity launch's grants, not the
	// ordinary entry's narrowed set re-derived below.
	layout, err := sandboxPathsReadGrant([]string{entry}, work, []string{work}, identityGrants, false)
	if err != nil {
		t.Fatalf("sandbox layout: %v", err)
	}
	if !slices.Contains(layout.readable, nm) {
		t.Fatalf("payload %q is not a read subpath: %v", nm, layout.readable)
	}
	for _, w := range layout.writable {
		if w == nm || containsPath(nm, w) {
			t.Fatalf("payload %q became writable: %v", nm, layout.writable)
		}
	}

	// Without the completion record (a host or user install) the grant
	// stays exactly the entry file.
	if err := os.Remove(filepath.Join(prefix, toolenv.ModelCLIMarkerName)); err != nil {
		t.Fatal(err)
	}
	grants, err = sandboxLaunchReadGrants([]string{"pi", "exec", "-"}, work, env, true)
	if err != nil {
		t.Fatalf("unmarked grants: %v", err)
	}
	if slices.Contains(grants, nm) {
		t.Fatalf("prefix without a completion record granted the payload: %v", grants)
	}
}
