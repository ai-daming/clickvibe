package provision

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// zipOf builds a zip archive with explicit entry names, bodies and modes.
func zipOf(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zipEntry struct {
	name string
	body string
	mode os.FileMode
}

func writeZipFile(t *testing.T, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fixture.zip")
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWindowsOfficialArtifactNaming(t *testing.T) {
	nodeSrc, err := officialSource(toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ goos, goarch, want string }{
		{"windows", "amd64", "node-v26.13.0-win-x64.zip"},
		{"windows", "arm64", "node-v26.13.0-win-arm64.zip"},
		{"linux", "amd64", "node-v26.13.0-linux-x64.tar.gz"},
		{"darwin", "arm64", "node-v26.13.0-darwin-arm64.tar.gz"},
	} {
		if got := nodeSrc.artifactName("26.13.0", tc.goos, tc.goarch); got != tc.want {
			t.Errorf("node %s/%s artifact = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
	if got := nodeSrc.artifactURL("node-v26.13.0-win-x64.zip"); got != "https://nodejs.org/dist/v26.13.0/node-v26.13.0-win-x64.zip" {
		t.Errorf("node windows URL = %q", got)
	}

	gitSpec := toolenv.Spec{Tool: toolenv.Git, Version: GitPinnedVersion}
	gitSrc, err := officialSource(gitSpec)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ goos, goarch, want string }{
		{"windows", "amd64", "MinGit-2.56.1.2-64-bit.zip"},
		{"windows", "arm64", "MinGit-2.56.1.2-arm64.zip"},
		{"linux", "amd64", ""},
		{"darwin", "arm64", ""},
	} {
		if got := gitSrc.artifactName(GitPinnedVersion, tc.goos, tc.goarch); got != tc.want {
			t.Errorf("git %s/%s artifact = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
	if got := gitSrc.artifactURL("MinGit-2.56.1.2-64-bit.zip"); got != "https://github.com/git-for-windows/git/releases/download/v2.56.1.windows.2/MinGit-2.56.1.2-64-bit.zip" {
		t.Errorf("git URL = %q", got)
	}
	if !gitSrc.flatArchive("windows") {
		t.Error("MinGit archive must be flat")
	}
	sum, err := gitSrc.checksum(nil, "MinGit-2.56.1.2-64-bit.zip")
	if err != nil || sum != gitPinnedChecksums["MinGit-2.56.1.2-64-bit.zip"] {
		t.Fatalf("pinned git checksum = %q, %v", sum, err)
	}
	if _, err := gitSrc.checksum(nil, "MinGit-9.9.9-64-bit.zip"); err == nil || !strings.Contains(err.Error(), "no pinned official SHA-256") {
		t.Fatalf("unpinned git artifact must be refused, got %v", err)
	}

	ghSrc, err := officialSource(toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ goos, goarch, want string }{
		{"windows", "amd64", "gh_2.108.0_windows_amd64.zip"},
		{"windows", "arm64", "gh_2.108.0_windows_arm64.zip"},
		{"darwin", "arm64", "gh_2.108.0_macOS_arm64.zip"},
		{"linux", "amd64", "gh_2.108.0_linux_amd64.tar.gz"},
	} {
		if got := ghSrc.artifactName(GHPinnedVersion, tc.goos, tc.goarch); got != tc.want {
			t.Errorf("gh %s/%s artifact = %q, want %q", tc.goos, tc.goarch, got, tc.want)
		}
	}
	if got := ghSrc.artifactURL("gh_2.108.0_windows_amd64.zip"); got != "https://github.com/cli/cli/releases/download/v2.108.0/gh_2.108.0_windows_amd64.zip" {
		t.Errorf("gh URL = %q", got)
	}
	if !ghSrc.flatArchive("windows") || ghSrc.flatArchive("darwin") || ghSrc.flatArchive("linux") {
		t.Error("only the Windows gh zip is flat; macOS zip and Linux tarball are wrapped")
	}
}

func TestZipExtractionWrapperFlatAndContainment(t *testing.T) {
	// Wrapped Windows Node zip: the wrapper is stripped into dst.
	wrapped := writeZipFile(t, zipOf(t,
		zipEntry{name: "node-v26.13.0-win-x64/", mode: os.ModeDir | 0o755},
		zipEntry{name: "node-v26.13.0-win-x64/node.exe", body: "node-bytes", mode: 0o755},
		zipEntry{name: "node-v26.13.0-win-x64/node_modules/npm/bin/npm-cli.js", body: "npm", mode: 0o644},
	))
	dst := t.TempDir()
	if err := extractArchive(wrapped, dst, false); err != nil {
		t.Fatalf("wrapped zip extraction: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dst, "node.exe")); err != nil || string(data) != "node-bytes" {
		t.Fatalf("node.exe not extracted at root: %q %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "node_modules", "npm", "bin", "npm-cli.js")); err != nil {
		t.Fatalf("nested npm-cli.js missing: %v", err)
	}

	// Flat Windows gh zip keeps LICENSE and bin/gh.exe at dst.
	flat := writeZipFile(t, zipOf(t,
		zipEntry{name: "LICENSE", body: "license", mode: 0o644},
		zipEntry{name: "bin/gh.exe", body: "gh-bytes", mode: 0o755},
	))
	dstFlat := t.TempDir()
	if err := extractArchive(flat, dstFlat, true); err != nil {
		t.Fatalf("flat zip extraction: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(dstFlat, "bin", "gh.exe")); err != nil || string(data) != "gh-bytes" {
		t.Fatalf("flat gh.exe not extracted: %q %v", data, err)
	}
	// The same flat archive under the single-wrapper contract is refused.
	dstStrict := t.TempDir()
	if err := extractArchive(flat, dstStrict, false); err == nil || !strings.Contains(err.Error(), "distribution directory") {
		t.Fatalf("flat archive must be refused when wrapper is required, got %v", err)
	}

	// Traversal, absolute, backslash and symlink entries are refused.
	badCases := []struct {
		name string
		body []byte
		want string
	}{
		{"traversal", zipOf(t, zipEntry{name: "go/../../evil", body: "x"}), "escapes"},
		{"absolute", zipOf(t, zipEntry{name: "/etc/evil", body: "x"}), "escapes"},
		{"backslash", zipOf(t, zipEntry{name: "go\\..\\evil", body: "x"}), "backslash"},
		{"second wrapper", zipOf(t, zipEntry{name: "go/ok", body: "x"}, zipEntry{name: "other/bad", body: "y"}), "outside the distribution directory"},
		{"symlink", zipOf(t, zipEntry{name: "go/link", body: "target", mode: os.ModeSymlink | 0o777}), "symlink"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			p := writeZipFile(t, tc.body)
			d := t.TempDir()
			err := extractArchive(p, d, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("zip extraction must refuse with %q, got %v", tc.want, err)
			}
			outside := filepath.Join(filepath.Dir(d), "evil")
			if _, serr := os.Stat(outside); serr == nil {
				t.Fatalf("escaping entry landed outside dst: %s", outside)
			}
		})
	}
}

func TestReleaseExtractRootWindowsNodeNormalization(t *testing.T) {
	staged := filepath.Join("/cache", "staged")
	nodeSpec := toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}
	if got, want := releaseExtractRoot(staged, nodeSpec, "windows"), filepath.Join(staged, "bin"); got != want {
		t.Errorf("windows node extract root = %q, want %q", got, want)
	}
	for _, tc := range []struct {
		spec toolenv.Spec
		goos string
	}{
		{nodeSpec, "linux"},
		{nodeSpec, "darwin"},
		{toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}, "windows"},
		{toolenv.Spec{Tool: toolenv.Git, Version: GitPinnedVersion}, "windows"},
	} {
		if got := releaseExtractRoot(staged, tc.spec, tc.goos); got != staged {
			t.Errorf("%s/%s extract root = %q, want staged root", tc.spec.Tool, tc.goos, got)
		}
	}
}
