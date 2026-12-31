package provision

// Regression tests for the official macOS Temurin archive layout
// (Issue #1164): the real darwin/arm64 asset OpenJDK21U-jdk_aarch64_mac_
// hotspot_21.0.13.1_2.tar.gz wraps the JDK home one level deeper than the
// other platforms (jdk-<token>/Contents/Home/bin/javac), so without
// normalization the probe looks for staged/bin/javac and refuses a fully
// good JDK. The fixture reproduces that exact entry shape through the
// production extraction and postExtract paths.

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// macosHomeFixtureFiles reproduces the real official macOS archive shape:
// after the wrapper directory is stripped, the JDK lives under
// Contents/Home/{bin,lib,release}.
func macosHomeFixtureFiles(t *testing.T, version string) []fixtureFile {
	t.Helper()
	files := jdkFixtureFiles(t, version)
	for i := range files {
		files[i].name = "Contents/Home/" + files[i].name
	}
	files = append(files,
		fixtureFile{name: "Contents/Home/release", body: "JAVA_VERSION=\"" + version + "\"\n"},
		fixtureFile{name: "Contents/Home/lib/src.zip", body: "zip"},
	)
	return files
}

func Test1164MacOSHomeLayoutNormalizedToReleaseBin(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the official macOS Contents/Home archive shape is a darwin-only distribution layout; linux behavior is covered by the existing fixtures")
	}
	version := "21.0.13.1+2"
	src := jdkFixtureSourceWithFiles(t, version, macosHomeFixtureFiles(t, version)...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	inst, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err != nil {
		t.Fatalf("acquire official-shaped macOS JDK %s: %v", version, err)
	}
	// Canonical release layout: bin/ and the rest of the JDK home sit at
	// the release root; no Contents directory survives.
	if _, err := os.Stat(filepath.Join(inst.Dir, "bin", "javac")); err != nil {
		t.Fatalf("staged release has no canonical bin/javac: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "bin", "java")); err != nil {
		t.Fatalf("staged release has no canonical bin/java: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "release")); err != nil {
		t.Fatalf("staged release lost the JDK home release marker file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "Contents")); !os.IsNotExist(err) {
		t.Fatalf("staged release still carries a Contents directory: stat err=%v, want not-exist", err)
	}
	if err := toolenv.Validate(inst.Dir, toolenv.Spec{Tool: toolenv.JDK, Version: version}, runtime.GOOS, runtime.GOARCH); err != nil {
		t.Fatalf("published macOS release failed validation: %v", err)
	}
}

func Test1164MacOSRootBinArchiveStillProvisioned(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("guards the darwin normalization against breaking archives that already carry bin/ at the stripped root")
	}
	version := "21.0.5+11"
	src := jdkFixtureSource(t, version)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	inst, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err != nil {
		t.Fatalf("acquire bin-at-root macOS JDK %s: %v", version, err)
	}
	if _, err := os.Stat(filepath.Join(inst.Dir, "bin", "javac")); err != nil {
		t.Fatalf("bin-at-root release lost canonical bin/javac: %v", err)
	}
}

func jdkFixtureSourceWithFiles(t *testing.T, version string, files ...fixtureFile) distSource {
	t.Helper()
	archive := fixtureArchive(t, "jdk-"+version, files...)
	return familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: version}, archive)
}
