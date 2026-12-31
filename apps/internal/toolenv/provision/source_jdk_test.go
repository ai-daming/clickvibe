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
	"strings"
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

func Test1164MacOSHomeOfficialLinkShapesStayPromotable(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("guards the darwin promotion against breaking the official macOS archive's real link shapes")
	}
	version := "21.0.13.1+2"
	files := append(macosHomeFixtureFiles(t, version),
		// A relative file link inside the JDK home, resolving to a sibling
		// file: must be promoted intact.
		fixtureFile{name: "Contents/Home/lib/libjli.dylib", body: "jli"},
		fixtureFile{name: "Contents/Home/lib/jli.dylib", link: "libjli.dylib"},
		// The official archive also carries Contents/MacOS/libjli.dylib ->
		// ../Home/lib/libjli.dylib, one level above Contents/Home and
		// anchored at the staged Contents root: dropped with Contents by
		// the normalization, never promoted.
		fixtureFile{name: "Contents/MacOS", dir: true},
		fixtureFile{name: "Contents/MacOS/libjli.dylib", link: "../Home/lib/libjli.dylib"},
	)
	src := jdkFixtureSourceWithFiles(t, version, files...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	inst, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err != nil {
		t.Fatalf("acquire macOS JDK with official link shapes: %v", err)
	}
	got, err := os.Readlink(filepath.Join(inst.Dir, "lib", "jli.dylib"))
	if err != nil {
		t.Fatalf("promoted link lost: %v", err)
	}
	if got != "libjli.dylib" {
		t.Fatalf("promoted link target = %q, want sibling libjli.dylib", got)
	}
	if fi, err := os.Lstat(filepath.Join(inst.Dir, "lib", "libjli.dylib")); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("promoted link target not a regular file: err=%v mode=%v", err, fi.Mode())
	}
	if _, err := os.Lstat(filepath.Join(inst.Dir, "Contents")); !os.IsNotExist(err) {
		t.Fatalf("Contents directory (and its above-home links) survived promotion: %v", err)
	}
}

func Test1164MacOSHomeLinkEscapingPromotedRootRefused(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only: the promotion changes the effective link root only for the Contents/Home layout")
	}
	version := "21.0.13.1+2"
	files := append(macosHomeFixtureFiles(t, version),
		fixtureFile{name: "Contents/Home/lib/libjli.dylib", body: "jli"},
		// Resolves inside the staged Contents tree (old extraction anchor),
		// but after promoting lib/ two levels up it resolves outside the
		// release root: the promotion must re-anchor the check and refuse.
		fixtureFile{name: "Contents/Home/lib/escape", link: "../../MacOS/libjli.dylib"},
		fixtureFile{name: "Contents/MacOS/libjli.dylib", body: "jli"},
	)
	src := jdkFixtureSourceWithFiles(t, version, files...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	_, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err == nil {
		t.Fatal("acquire must refuse a Contents/Home link that escapes the promoted release root")
	}
	if !strings.Contains(err.Error(), "outside Contents/Home") {
		t.Fatalf("refusal must name the promotion root boundary, got %v", err)
	}
	published := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if _, err := os.Lstat(published); !os.IsNotExist(err) {
		t.Fatalf("refused distribution must not publish a release, found %s", published)
	}
}

func Test1164MacOSHomeDirectorySymlinkRefused(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only promotion boundary")
	}
	version := "21.0.13.1+2"
	files := append(macosHomeFixtureFiles(t, version),
		fixtureFile{name: "Contents/Home/lib/bindir", link: "../bin"},
	)
	src := jdkFixtureSourceWithFiles(t, version, files...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	_, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err == nil || !strings.Contains(err.Error(), "points at a directory") {
		t.Fatalf("acquire must refuse a promoted directory symlink, got %v", err)
	}
}

func Test1164MacOSHomePromotionCollisionRefused(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only promotion boundary")
	}
	version := "21.0.5+11"
	// An archive that already carries bin/ at the stripped root AND the
	// Contents/Home layout: promoting Home/bin would overwrite the staged
	// bin, so the promotion must refuse instead of merging the two homes.
	files := append(jdkFixtureFiles(t, version), macosHomeFixtureFiles(t, version)...)
	src := jdkFixtureSourceWithFiles(t, version, files...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	_, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err == nil || !strings.Contains(err.Error(), "collides with an existing staged entry") {
		t.Fatalf("acquire must refuse a promotion colliding with existing staged entries, got %v", err)
	}
}

func Test1164MacOSAnchorSymlinkRefused(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin-only promotion boundary")
	}
	version := "21.0.13.1+2"
	// An archive whose bundle level is itself a link inside the staged
	// root: extraction accepts Contents/Home -> realhome (it resolves
	// inside the distribution), but promoting through the link would
	// move realhome's entries with no link proof over them. The
	// promotion must refuse instead of following the anchor link.
	files := jdkFixtureFiles(t, version)
	for i := range files {
		files[i].name = "realhome/" + files[i].name
	}
	files = append(files,
		fixtureFile{name: "realhome/release", body: "JAVA_VERSION=\"" + version + "\"\n"},
		fixtureFile{name: "realhome/lib/src.zip", body: "zip"},
		fixtureFile{name: "Contents", dir: true},
		fixtureFile{name: "Contents/Home", link: "../realhome"},
	)
	src := jdkFixtureSourceWithFiles(t, version, files...)
	layout := newToolsLayout(t)
	pinFamilySeams(t, map[string]distSource{"jdk/" + version: src}, nil)

	_, err := Acquire(t.Context(), layout, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if err == nil || !strings.Contains(err.Error(), "not a real directory") {
		t.Fatalf("acquire must refuse a symlinked Contents/Home anchor, got %v", err)
	}
	published := toolenv.HostDir(layout.Path, toolenv.Spec{Tool: toolenv.JDK, Version: version})
	if _, err := os.Lstat(published); !os.IsNotExist(err) {
		t.Fatalf("refused distribution must not publish a release, found %s", published)
	}
}

func jdkFixtureSourceWithFiles(t *testing.T, version string, files ...fixtureFile) distSource {
	t.Helper()
	archive := fixtureArchive(t, "jdk-"+version, files...)
	return familyFixtureSource(t, toolenv.Spec{Tool: toolenv.JDK, Version: version}, archive)
}
