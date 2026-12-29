package provision

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// TestWindowsOfficialArtifactsNetwork downloads the real official Windows
// (and macOS) archives this wave supports, verifies their official checksum
// with the pinned source policy, and extracts them with the production
// extractor. It records the original checksum/format/layout facts. It cannot
// execute the Windows binaries on a non-Windows host, so binary execution is
// covered by fixture probes and remains a native-host verification gap.
//
//	CV_TOOL_SUPPLY_NET=1 go test ./internal/toolenv/provision -run TestWindowsOfficialArtifactsNetwork -v
func TestWindowsOfficialArtifactsNetwork(t *testing.T) {
	if os.Getenv("CV_TOOL_SUPPLY_NET") != "1" {
		t.Skip("official-network acceptance requires CV_TOOL_SUPPLY_NET=1")
	}
	type artifactCase struct {
		name    string
		spec    toolenv.Spec
		goos    string
		goarch  string
		flat    bool
		relPath string // path inside the extraction root
		binTo   string // optional extraction destination "bin"
		exec    bool
	}
	cases := []artifactCase{
		{name: "node-windows-amd64", spec: toolenv.Spec{Tool: toolenv.Node, Version: "26.13.0"}, goos: "windows", goarch: "amd64", flat: false, relPath: filepath.Join("bin", "node.exe"), binTo: "bin"},
		{name: "git-windows-amd64", spec: toolenv.Spec{Tool: toolenv.Git, Version: GitPinnedVersion}, goos: "windows", goarch: "amd64", flat: true, relPath: filepath.Join("cmd", "git.exe")},
		{name: "gh-windows-amd64", spec: toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}, goos: "windows", goarch: "amd64", flat: true, relPath: filepath.Join("bin", "gh.exe")},
		{name: "gh-darwin-arm64", spec: toolenv.Spec{Tool: toolenv.GH, Version: GHPinnedVersion}, goos: "darwin", goarch: "arm64", flat: false, relPath: filepath.Join("bin", "gh"), exec: true},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			src, err := officialSource(c.spec)
			if err != nil {
				t.Fatal(err)
			}
			artifact := src.artifactName(c.spec.Version, c.goos, c.goarch)
			if artifact == "" {
				t.Fatal("no official artifact name")
			}
			wantSum, err := src.checksum(ctx, artifact)
			if err != nil {
				t.Fatalf("official checksum: %v", err)
			}
			work := t.TempDir()
			archive := filepath.Join(work, artifact)
			start := time.Now()
			if err := src.fetchHTTP(ctx, src.artifactURL(artifact), archive, maxArtifactBytes); err != nil {
				t.Fatalf("official download %s: %v", src.artifactURL(artifact), err)
			}
			if err := verifySum(archive, wantSum, src.checksumSource); err != nil {
				t.Fatalf("checksum verification: %v", err)
			}
			dst := filepath.Join(work, "extract")
			if err := os.MkdirAll(dst, 0o755); err != nil {
				t.Fatal(err)
			}
			extractRoot := dst
			if c.binTo != "" {
				extractRoot = filepath.Join(dst, c.binTo)
				if err := os.MkdirAll(extractRoot, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := extractArchive(archive, extractRoot, c.flat); err != nil {
				t.Fatalf("extraction: %v", err)
			}
			target := filepath.Join(extractRoot, strings.TrimPrefix(c.relPath, "bin"+string(filepath.Separator)))
			if c.binTo == "" {
				target = filepath.Join(extractRoot, c.relPath)
			}
			fi, err := os.Stat(target)
			if err != nil || !fi.Mode().IsRegular() {
				t.Fatalf("expected extracted file %s: %v", target, err)
			}
			if c.exec && fi.Mode()&0o111 == 0 {
				t.Fatalf("extracted %s lost its executable mode: %s", target, fi.Mode())
			}
			t.Logf("ORIGINAL RECORD artifact=%s url=%s official_sha256=%s extracted=%s size=%d mode=%s elapsed=%s (windows binary execution: not available on %s)",
				artifact, src.artifactURL(artifact), wantSum, c.relPath, fi.Size(), fi.Mode(), time.Since(start).Round(time.Millisecond), "linux/amd64 test host")
		})
	}
}
