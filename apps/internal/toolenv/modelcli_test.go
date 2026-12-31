package toolenv

// Verified managed npm payload recognition (#1023). The fixtures mirror
// the initializer's published prefix layout (apps/internal/bootstrap,
// the writer): a completion marker in the prefix root, a bin launcher
// symlink into the pinned package, and the package under the prefix's
// global node_modules. Pins are the real published identities, so a
// fixture marker proves nothing unless it records them exactly.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func testMarker(cli string, m ModelCLIMarker) []byte {
	if m == (ModelCLIMarker{}) {
		m = ModelCLIMarker{Tool: "model-cli", Name: cli, Package: ModelCLIPins[cli].Package, Version: ModelCLIPins[cli].Version, Integrity: ModelCLIPins[cli].Integrity}
	}
	data, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return data
}

// canonicalTempDir returns the real (symlink-resolved) location of a
// per-test temp root. macOS and some sandboxes hand out TMPDIR paths that
// contain a symlink (e.g. /var -> /private/var); the payload derivation
// resolves the entry file to its real path, so the fixture root must be
// canonical too or the exact-path assertions would compare alias vs. real.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func managedPrefixFixture(t *testing.T, base, cli string, withMarker bool) (prefix, shim, entry string) {
	t.Helper()
	pin := ModelCLIPins[cli]
	prefix = filepath.Join(base, "managed", "model-cli", cli)
	nm := ModelCLINodeModulesDir(prefix, "linux")
	packageDir := filepath.Join(nm, filepath.FromSlash(pin.Package))
	shim = filepath.Join(ModelCLIPrefixBinDir(prefix, "linux"), cli)
	entry = filepath.Join(packageDir, "bin", cli+".js")
	for _, d := range []string{packageDir, filepath.Join(packageDir, "bin"), filepath.Join(packageDir, "vendor", "native")} {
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
	if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(entry, shim); err != nil {
		t.Fatal(err)
	}
	if withMarker {
		if err := os.WriteFile(filepath.Join(prefix, ModelCLIMarkerName), testMarker(cli, ModelCLIMarker{}), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return prefix, shim, entry
}

func TestValidNPMPackageDirName(t *testing.T) {
	for name, want := range map[string]bool{
		"codex":                  true,
		"@openai/codex":          true,
		"@anthropic-ai/pkg.name": true, // dots inside a segment are legal npm names
		".":                      false,
		"..":                     false,
		"./codex":                false,
		"../codex":               false,
		"@openai/.":              false,
		"@openai/..":             false,
		"@/codex":                false,
		"@openai/":               false,
		"@openai/a/b":            false,
		"a/b":                    false,
		"":                       false,
		`@openai\codex`:          false,
		"..\\codex":              false,
	} {
		if got := ValidNPMPackageDirName(name); got != want {
			t.Errorf("ValidNPMPackageDirName(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestModelCLIPayloadDirExactVerifiedTree(t *testing.T) {
	base := canonicalTempDir(t)
	const cli = "pi"
	prefix, shim, entry := managedPrefixFixture(t, base, cli, true)

	nm := ModelCLINodeModulesDir(prefix, "linux")
	if got := ModelCLIPayloadDir(cli, entry); got != nm {
		t.Fatalf("payload grant = %q, want exactly the verified node_modules %q", got, nm)
	}
	// The launcher shim resolves to the same real entry file.
	if got := ModelCLIPayloadDir(cli, shim); got != nm {
		t.Fatalf("payload grant via shim = %q, want %q", got, nm)
	}

	// The grant covers hoisted siblings: npm installs the platform binary
	// of Codex and Claude as a sibling package, and Pi hoists dozens of
	// transitive packages, into this very directory (actual published
	// layouts, verified live against registry.npmjs.org).
	for _, sibling := range []string{"codex-linux-x64", "@scope/other-dep", "vendor-bin"} {
		dir := filepath.Join(nm, filepath.FromSlash(sibling))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := ModelCLIPayloadDir(cli, entry); got != nm {
		t.Fatalf("payload grant after adding hoisted siblings = %q, want %q", got, nm)
	}
}

func TestModelCLIPayloadDirRefusals(t *testing.T) {
	const cli = "claude"

	// No completion marker: the prefix convention alone proves nothing.
	base1 := canonicalTempDir(t)
	_, _, entry := managedPrefixFixture(t, base1, cli, false)
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("prefix without marker granted %q", got)
	}

	base2 := canonicalTempDir(t)
	prefix, _, entry := managedPrefixFixture(t, base2, cli, true)
	markerPath := filepath.Join(prefix, ModelCLIMarkerName)
	mutate := func(marker ModelCLIMarker) {
		if err := os.WriteFile(markerPath, testMarker(cli, marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Wrong CLI name.
	mutate(ModelCLIMarker{Name: "other"})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker naming another CLI granted %q", got)
	}
	// Wrong tool field.
	mutate(ModelCLIMarker{Tool: "toolchain"})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker with a non model-cli tool granted %q", got)
	}
	// Wrong package identity.
	mutate(ModelCLIMarker{Package: "@other/pkg"})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker naming a different package granted %q", got)
	}
	// Wrong pinned version.
	mutate(ModelCLIMarker{Version: "0.0.1"})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker with a different pinned version granted %q", got)
	}
	// Wrong published integrity.
	mutate(ModelCLIMarker{Integrity: "sha512-x"})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker with a different integrity granted %q", got)
	}
	// Malformed marker.
	if err := os.WriteFile(markerPath, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("malformed marker granted %q", got)
	}
	// Restore the exact record.
	mutate(ModelCLIMarker{})
	if got := ModelCLIPayloadDir(cli, entry); got == "" {
		t.Fatalf("exact record not granted")
	}

	// A dot-segment package in the record must never leave node_modules.
	mutate(ModelCLIMarker{Package: ".."})
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("dot-segment package granted %q", got)
	}
	mutate(ModelCLIMarker{})

	// A transitive-dependency node_modules inside the package falls
	// through the inner candidate and resolves to the owning prefix's
	// global node_modules.
	dep := filepath.Join(prefix, "lib", "node_modules", "@anthropic-ai", "claude-code", "node_modules", "dep", "index.js")
	if err := os.MkdirAll(filepath.Dir(dep), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dep, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	want := ModelCLINodeModulesDir(prefix, "linux")
	if got := ModelCLIPayloadDir(cli, dep); got != want {
		t.Fatalf("nested dep entry: grant = %q, want %q", got, want)
	}

	// An entry outside the pinned package's directory (a sibling script)
	// keeps the entry-file-only behavior.
	sibling := filepath.Join(prefix, "lib", "node_modules", "unrelated", "cli.js")
	if err := os.MkdirAll(filepath.Dir(sibling), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sibling, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, sibling); got != "" {
		t.Fatalf("sibling-package entry granted %q", got)
	}

	// An entry outside every node_modules keeps the entry-file-only grant.
	if got := ModelCLIPayloadDir(cli, filepath.Join(prefix, "bin", "helper")); got != "" {
		t.Fatalf("non-package entry granted %q", got)
	}

	// A node_modules tree without the lib/ parent structure (and without a
	// managed prefix above it) is never adopted.
	plain := filepath.Join(base2, "scratch", "node_modules", "pkg", "cli.js")
	if err := os.MkdirAll(filepath.Dir(plain), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plain, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, plain); got != "" {
		t.Fatalf("non-managed node_modules granted %q", got)
	}

	// Unsupported CLI name.
	if got := ModelCLIPayloadDir("other-cli", entry); got != "" {
		t.Fatalf("unsupported CLI granted %q", got)
	}
}

func TestModelCLIPayloadDirUnsafeLocations(t *testing.T) {
	const cli = "codex"
	base := canonicalTempDir(t)
	prefix, _, entry := managedPrefixFixture(t, base, cli, true)

	// The prefix as a symlink is refused: the derivation is bound to the
	// one real installed prefix, never a linked location.
	linkBase := t.TempDir()
	linkPrefix := filepath.Join(linkBase, "managed", "model-cli", "codex")
	if err := os.MkdirAll(filepath.Dir(linkPrefix), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(prefix, linkPrefix); err != nil {
		t.Fatal(err)
	}
	// The resolved entry under the real prefix still grants the real tree;
	// nothing about the link is adopted.
	if got := ModelCLIPayloadDir(cli, entry); got == "" {
		t.Fatalf("real prefix entry lost its grant")
	}

	// The marker as a symlink is refused (bounded real regular file only).
	markerPath := filepath.Join(prefix, ModelCLIMarkerName)
	real, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	side := filepath.Join(base, "elsewhere.marker")
	if err := os.WriteFile(side, real, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(side, markerPath); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("symlinked marker granted %q", got)
	}

	// An oversized marker is refused.
	big := make([]byte, 128<<10)
	for i := range big {
		big[i] = ' '
	}
	if err := os.WriteFile(markerPath, big, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("oversized marker granted %q", got)
	}
	if err := os.Remove(markerPath); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, real, 0o644); err != nil {
		t.Fatal(err)
	}

	// The global node_modules as a symlink (points outside the prefix) is
	// refused.
	nm := ModelCLINodeModulesDir(prefix, "linux")
	if err := os.Rename(nm, nm+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nm+".real", nm); err != nil {
		t.Fatal(err)
	}
	if got := ModelCLIPayloadDir(cli, filepath.Join(nm+".real", "x.js")); got != "" {
		t.Fatalf("symlinked node_modules location granted %q", got)
	}
}

func TestModelCLIPayloadDirEmptyInputs(t *testing.T) {
	if got := ModelCLIPayloadDir("", "/x/lib/node_modules/pkg/cli.js"); got != "" {
		t.Fatalf("empty CLI name granted %q", got)
	}
	if got := ModelCLIPayloadDir("pi", ""); got != "" {
		t.Fatalf("empty entry granted %q", got)
	}
	if got := ModelCLIPayloadDir("pi", "relative/path.js"); got != "" {
		t.Fatalf("relative entry granted %q", got)
	}
	if got := ModelCLIPayloadDir("pi", filepath.Join(t.TempDir(), "missing.js")); got != "" {
		t.Fatalf("missing entry granted %q", got)
	}
}
