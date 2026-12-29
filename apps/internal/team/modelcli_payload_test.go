package team

// Verified managed npm payload recognition (#1023). The fixtures mirror
// the initializer's published prefix layout
// (apps/internal/bootstrap/tools_modelcli.go): a completion marker in the
// prefix root, a bin launcher symlink into the package, and the package
// under the prefix's global node_modules. The derivation is platform
// independent, so these run on every platform; the darwin-only
// integration into sandboxLaunchReadGrants is covered separately.

import (
	"os"
	"path/filepath"
	"testing"
)

// managedPrefixFixture builds one initializer-published npm prefix and
// returns the prefix root, the launcher shim path and the real package
// payload directory.
func managedPrefixFixture(t *testing.T, base, cli, pkg string, withMarker bool) (string, string, string) {
	t.Helper()
	prefix := filepath.Join(base, "managed", "model-cli", cli)
	nm := filepath.Join(prefix, "lib", "node_modules")
	packageDir := filepath.Join(nm, filepath.FromSlash(pkg))
	shim := filepath.Join(prefix, "bin", cli)
	entry := filepath.Join(packageDir, "bin", cli+".js")
	for _, d := range []string{packageDir, filepath.Join(packageDir, "bin"), filepath.Join(packageDir, "vendor", "native")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(entry, []byte("#!/usr/bin/env node\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "package.json"), []byte(`{"name":"`+pkg+`","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packageDir, "vendor", "native", "cli-native"), []byte("ELF"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(entry, shim); err != nil {
		t.Fatal(err)
	}
	if withMarker {
		marker := `{"tool":"model-cli","name":"` + cli + `","package":"` + pkg + `","version":"1.0.0","integrity":"sha512-x"}`
		if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName), []byte(marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	real, err := filepath.EvalSymlinks(entry)
	if err != nil {
		t.Fatal(err)
	}
	return prefix, shim, filepath.Clean(real)
}

func TestModelCLIPayloadGrantExactPackage(t *testing.T) {
	base := t.TempDir()
	const (
		cli = "pi"
		pkg = "@mariozechner/pi"
	)
	_, shim, entry := managedPrefixFixture(t, base, cli, pkg, true)

	got := modelCLIPayloadDir(cli, entry)
	want := filepath.Join(base, "managed", "model-cli", cli, "lib", "node_modules", "@mariozechner", "pi")
	if got != want {
		t.Fatalf("payload grant = %q, want exactly the package directory %q", got, want)
	}

	// The launcher shim resolves to the same real entry file.
	real, err := filepath.EvalSymlinks(shim)
	if err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, filepath.Clean(real)); got != want {
		t.Fatalf("payload grant via shim = %q, want %q", got, want)
	}
}

func TestModelCLIPayloadGrantUnscopedPackage(t *testing.T) {
	base := t.TempDir()
	_, _, entry := managedPrefixFixture(t, base, "codex", "@openai/codex", true)
	if got := modelCLIPayloadDir("codex", entry); got == "" {
		t.Fatalf("scoped package payload not granted")
	} // and an unscoped one maps to a single node_modules segment:
	_, _, entry2 := managedPrefixFixture(t, base, "pi-adapter", "somepkg", true)
	want := filepath.Join(base, "managed", "model-cli", "pi-adapter", "lib", "node_modules", "somepkg")
	if got := modelCLIPayloadDir("pi-adapter", entry2); got != want {
		t.Fatalf("unscoped payload grant = %q, want %q", got, want)
	}
}

func TestModelCLIPayloadGrantRefusals(t *testing.T) {
	base := t.TempDir()
	const (
		cli = "claude"
		pkg = "@anthropic-ai/claude-code"
	)

	// No completion marker: the prefix convention alone proves nothing.
	base1 := t.TempDir()
	_, _, entry := managedPrefixFixture(t, base1, cli, pkg, false)
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("prefix without marker granted %q", got)
	}

	// Wrong CLI name in the marker.
	base2 := t.TempDir()
	prefix, _, entry := managedPrefixFixture(t, base2, cli, pkg, true)
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"model-cli","name":"other","package":"`+pkg+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker naming another CLI granted %q", got)
	}

	// Wrong tool field.
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"toolchain","name":"`+cli+`","package":"`+pkg+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker with a non model-cli tool granted %q", got)
	}

	// Marker package that does not match the entry's location: the sibling
	// package is never granted, and neither is anything else.
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"model-cli","name":"`+cli+`","package":"@other/pkg"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("marker naming a different package granted %q", got)
	}

	// Malformed marker.
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("malformed marker granted %q", got)
	}

	// A transitive-dependency node_modules inside the package falls
	// through the inner candidate and resolves to the outer package.
	dep := filepath.Join(prefix, "lib", "node_modules", "@anthropic-ai", "claude-code", "node_modules", "dep", "index.js")
	if err := os.MkdirAll(filepath.Dir(dep), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dep, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"model-cli","name":"`+cli+`","package":"`+pkg+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(prefix, "lib", "node_modules", "@anthropic-ai", "claude-code")
	if got := modelCLIPayloadDir(cli, dep); got != want {
		t.Fatalf("nested dep entry: grant = %q, want the owning package %q", got, want)
	}

	// An entry outside every node_modules (e.g. a bare script in the
	// prefix bin) keeps the entry-file-only behavior.
	if got := modelCLIPayloadDir(cli, filepath.Join(prefix, "bin", "helper")); got != "" {
		t.Fatalf("non-package entry granted %q", got)
	}

	// An entry in a directory merely named node_modules whose parent is no
	// managed prefix is refused.
	plain := filepath.Join(base, "scratch", "node_modules", pkg, "cli.js")
	if err := os.MkdirAll(filepath.Dir(plain), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plain, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, plain); got != "" {
		t.Fatalf("non-managed node_modules granted %q", got)
	}
}

func TestModelCLIPayloadGrantMissingPackageFacts(t *testing.T) {
	base := t.TempDir()
	const (
		cli = "pi"
		pkg = "@mariozechner/pi"
	)
	prefix, _, entry := managedPrefixFixture(t, base, cli, pkg, true)

	// package.json missing: the payload is not a published npm package.
	if err := os.Remove(filepath.Join(prefix, "lib", "node_modules", "@mariozechner", "pi", "package.json")); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("package without package.json granted %q", got)
	}

	// package.json as a directory is refused too.
	if err := os.MkdirAll(filepath.Join(prefix, "lib", "node_modules", "@mariozechner", "pi", "package.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, entry); got != "" {
		t.Fatalf("directory package.json granted %q", got)
	}

	// The declared package directory itself absent.
	other := filepath.Join(prefix, "lib", "node_modules", "@mariozechner", "pi-adapter", "bin", "pi.js")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prefix, managedModelCLIMarkerName),
		[]byte(`{"tool":"model-cli","name":"`+cli+`","package":"@mariozechner/pi-adapter"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := modelCLIPayloadDir(cli, other); got != "" {
		t.Fatalf("declared package directory absent granted %q", got)
	}
}

func TestModelCLIPayloadGrantEmptyInputs(t *testing.T) {
	if got := modelCLIPayloadDir("", "/x/node_modules/pkg/cli.js"); got != "" {
		t.Fatalf("empty CLI name granted %q", got)
	}
	if got := modelCLIPayloadDir("pi", ""); got != "" {
		t.Fatalf("empty entry granted %q", got)
	}
}
