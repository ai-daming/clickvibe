// Official distribution sources. Each supported tool family pins exactly
// one trusted origin and the checksum document published by that origin;
// redirects are restricted to the same origin's official download hosts.
// Nothing here derives a URL from repository content or caller input: the
// only variable part is the spec's version, which is validated to be a
// single path-safe token before it reaches this file.
package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// distSource is one tool family's pinned official origin.
type distSource struct {
	// hosts lists every host a download or its redirects may touch.
	hosts map[string]bool
	// artifactName builds the archive file name for a version on
	// goos/goarch, or "" when the origin publishes no such distribution.
	artifactName func(version, goos, goarch string) string
	// artifactURL builds the download URL for an artifact file name.
	artifactURL func(artifact string) string
	// flatArchive reports whether the official archive for goos keeps its
	// files at the archive root instead of under one wrapper directory.
	// Nil means the single-wrapper contract is required.
	flatArchive func(goos string) bool
	// fetch stages the artifact archive into dest; nil means download
	// over HTTPS from artifactURL (tests pin a fixture fetch).
	fetch func(ctx context.Context, url, dest string, limit int64) error
	// checksum fetches the official checksum of artifact.
	checksum func(ctx context.Context, artifact string) (string, error)
	// checksumSource names the checksum document for failure messages.
	checksumSource string
}

// goHosts: go.dev serves both the artifact (via a redirect) and the
// checksum JSON; dl.google.com is the official redirect target.
var goHosts = map[string]bool{"go.dev": true, "dl.google.com": true}

// nodeHosts: nodejs.org serves artifacts and SHASUMS256.txt directly.
var nodeHosts = map[string]bool{"nodejs.org": true}

// releaseHosts: GitHub serves the pinned official Git for Windows and
// GitHub CLI release assets (github.com redirects to the release asset
// host), together with their published checksum documents.
var releaseHosts = map[string]bool{
	"github.com":                           true,
	"objects.githubusercontent.com":        true,
	"release-assets.githubusercontent.com": true,
}

// gitPinnedChecksums pins the published SHA-256 of the MinGit archives of
// the validated Git for Windows v2.56.1.windows.2 release (the checksum
// table in that release's official notes). A version or asset without a
// pinned digest is refused rather than downloaded unverified.
var gitPinnedChecksums = map[string]string{
	"MinGit-2.56.1.2-64-bit.zip": "e9a9cad9be796c049d2bf709aadb728d85615011675b8e0c67548bda66f30d28",
	"MinGit-2.56.1.2-arm64.zip":  "84ae1d8b39131a6ad363004a3681cc9fa7490ce8eb82bc4f956fa047a2701caf",
}

// GitPinnedVersion and GHPinnedVersion are the pinned official releases
// prepared by the standalone initialization entry through this shared
// supply layer.
const (
	GitPinnedVersion = "2.56.1.windows.2"
	GHPinnedVersion  = "2.108.0"
)

// officialSource returns the pinned source for spec, rejecting unsupported
// combinations with a specific reason.
func officialSource(spec toolenv.Spec) (distSource, error) {
	switch spec.Tool {
	case toolenv.Go:
		return distSource{
			hosts: goHosts,
			artifactName: func(v, goos, goarch string) string {
				return fmt.Sprintf("go%s.%s-%s.tar.gz", v, goos, goarch)
			},
			artifactURL: func(artifact string) string {
				return "https://go.dev/dl/" + artifact
			},
			checksum:       goChecksum,
			checksumSource: "https://go.dev/dl/?mode=json&include=all",
		}, nil
	case toolenv.Node:
		return distSource{
			hosts: nodeHosts,
			artifactName: func(v, goos, goarch string) string {
				arch := nodeArch(goarch)
				osName := nodeArtifactOS(goos)
				if arch == "" || osName == "" {
					return ""
				}
				ext := "tar.gz"
				if goos == "windows" {
					ext = "zip"
				}
				return fmt.Sprintf("node-v%s-%s-%s.%s", v, osName, arch, ext)
			},
			artifactURL: func(artifact string) string {
				// artifact is node-v<version>-...; the dist path needs the
				// version directory.
				v := strings.TrimPrefix(spec.Version, "v")
				return "https://nodejs.org/dist/v" + v + "/" + artifact
			},
			checksum: func(ctx context.Context, artifact string) (string, error) {
				v := strings.TrimPrefix(spec.Version, "v")
				data, err := fetchLimited(ctx, "https://nodejs.org/dist/v"+v+"/SHASUMS256.txt", nodeHosts, maxChecksumBytes)
				if err != nil {
					return "", err
				}
				sum, ok := shasumsEntry(string(data), artifact)
				if !ok {
					return "", fmt.Errorf("official checksum of %s is not listed in https://nodejs.org/dist/v%s/SHASUMS256.txt", artifact, v)
				}
				return sum, nil
			},
			checksumSource: "https://nodejs.org/dist/v" + strings.TrimPrefix(spec.Version, "v") + "/SHASUMS256.txt",
		}, nil
	case toolenv.Git:
		v := strings.TrimPrefix(spec.Version, "v")
		return distSource{
			hosts: releaseHosts,
			artifactName: func(version, goos, goarch string) string {
				if goos != "windows" {
					return ""
				}
				label := gitArchLabel(goarch)
				if label == "" {
					return ""
				}
				// The release tag is v2.56.1.windows.2 while the archive name
				// spells the same release 2.56.1.2.
				base := strings.Replace(strings.TrimPrefix(version, "v"), ".windows.", ".", 1)
				return "MinGit-" + base + "-" + label + ".zip"
			},
			artifactURL: func(artifact string) string {
				return "https://github.com/git-for-windows/git/releases/download/v" + v + "/" + artifact
			},
			flatArchive: func(goos string) bool { return goos == "windows" },
			checksum: func(ctx context.Context, artifact string) (string, error) {
				sum, ok := gitPinnedChecksums[artifact]
				if !ok {
					return "", fmt.Errorf("no pinned official SHA-256 is recorded for %s; this build pins Git for Windows v%s", artifact, v)
				}
				return sum, nil
			},
			checksumSource: "pinned SHA-256 from the official Git for Windows release v" + v,
		}, nil
	case toolenv.GH:
		v := strings.TrimPrefix(spec.Version, "v")
		checksumDoc := "https://github.com/cli/cli/releases/download/v" + v + "/gh_" + v + "_checksums.txt"
		return distSource{
			hosts: releaseHosts,
			artifactName: func(version, goos, goarch string) string {
				vv := strings.TrimPrefix(version, "v")
				osName, arch := ghArtifactOS(goos), ghArch(goarch)
				if osName == "" || arch == "" {
					return ""
				}
				if goos == "linux" {
					return fmt.Sprintf("gh_%s_linux_%s.tar.gz", vv, arch)
				}
				return fmt.Sprintf("gh_%s_%s_%s.zip", vv, osName, arch)
			},
			artifactURL: func(artifact string) string {
				return "https://github.com/cli/cli/releases/download/v" + v + "/" + artifact
			},
			// The Windows archive is flat (LICENSE and bin/gh.exe at the
			// root); the Linux tarball and macOS archive wrap everything in
			// one release directory.
			flatArchive: func(goos string) bool { return goos == "windows" },
			checksum: func(ctx context.Context, artifact string) (string, error) {
				data, err := fetchLimited(ctx, checksumDoc, releaseHosts, maxChecksumBytes)
				if err != nil {
					return "", err
				}
				sum, ok := shasumsEntry(string(data), artifact)
				if !ok {
					return "", fmt.Errorf("official checksum of %s is not listed in %s", artifact, checksumDoc)
				}
				return sum, nil
			},
			checksumSource: checksumDoc,
		}, nil
	default:
		return distSource{}, fmt.Errorf("tool %q is not provisioned in this wave: only go, node, git and gh have pinned official sources", spec.Tool)
	}
}

func nodeArtifactOS(goos string) string {
	switch goos {
	case "linux", "darwin":
		return goos
	case "windows":
		return "win"
	}
	return ""
}

// nodePlatformOS is the value Node's process.platform reports.
func nodePlatformOS(goos string) string {
	switch goos {
	case "linux", "darwin":
		return goos
	case "windows":
		return "win32"
	}
	return ""
}

func gitArchLabel(goarch string) string {
	switch goarch {
	case "amd64":
		return "64-bit"
	case "arm64":
		return "arm64"
	}
	return ""
}

func ghArtifactOS(goos string) string {
	switch goos {
	case "linux":
		return "linux"
	case "darwin":
		return "macOS"
	case "windows":
		return "windows"
	}
	return ""
}

func ghArch(goarch string) string {
	switch goarch {
	case "amd64", "arm64":
		return goarch
	}
	return ""
}

func nodeArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x64"
	case "arm64":
		return "arm64"
	}
	return ""
}

// goChecksum resolves an artifact's official sha256 from go.dev's release
// listing JSON.
func goChecksum(ctx context.Context, artifact string) (string, error) {
	data, err := fetchLimited(ctx, "https://go.dev/dl/?mode=json&include=all", goHosts, maxChecksumBytes)
	if err != nil {
		return "", err
	}
	var releases []struct {
		Version string `json:"version"`
		Files   []struct {
			Filename string `json:"filename"`
			SHA256   string `json:"sha256"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &releases); err != nil {
		return "", fmt.Errorf("parse official checksum listing https://go.dev/dl/?mode=json&include=all: %w", err)
	}
	for _, rel := range releases {
		for _, f := range rel.Files {
			if f.Filename == artifact {
				return f.SHA256, nil
			}
		}
	}
	return "", fmt.Errorf("official checksum of %s is not listed in https://go.dev/dl/?mode=json&include=all (version not published or not a release build)", artifact)
}

// shasumsEntry finds "<sha256>  <artifact>" in a SHASUMS256.txt body.
func shasumsEntry(body, artifact string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 2 && parts[1] == artifact && isHex64(parts[0]) {
			return parts[0], true
		}
	}
	return "", false
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// fetchHTTP streams the artifact archive from the pinned official HTTPS
// source into dest with bounded memory and a finite number of attempts
// for transient failures (see fetch.go).
func (s distSource) fetchHTTP(ctx context.Context, urlStr, dest string, limit int64) error {
	return retryOfficialGet(ctx, urlStr, s.hosts, func(ctx context.Context, client *http.Client) error {
		return fetchOnceToFile(ctx, client, urlStr, dest, limit)
	})
}

// verifySum checks a downloaded archive against the official checksum.
func verifySum(path, wantSum, checksumSource string) error {
	if !isHex64(wantSum) {
		return fmt.Errorf("official checksum %q from %s is not a sha256 digest, refusing", wantSum, checksumSource)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash downloaded archive: %w", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != wantSum {
		return fmt.Errorf("checksum mismatch: downloaded archive hashes to %s but official listing %s says %s, refusing to extract", got, checksumSource, wantSum)
	}
	return nil
}
