// Official distribution sources. Each supported tool family pins exactly
// one trusted origin and the checksum document published by that origin;
// redirects are restricted to the same origin's official download hosts.
// Nothing here derives a URL from repository content or caller input: the
// only variable part is the spec's version, which is validated to be a
// single path-safe token before it reaches this file.
package provision

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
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

// extractArchive unpacks an official tar.gz or zip distribution whose
// every entry is verified safe: relative paths inside dst, no path escape,
// no absolute target, and symlinks only as relative links that resolve
// inside dst. Zip archives may not contain symlinks. Files land with their
// archive mode (executable bits preserved, non-executable 0644),
// directories 0o755; tightenModes finishes the hardening after verification.
//
// Contract: unless the pinned source declares the archive flat, the
// official distributions wrap everything in one top-level directory (go/,
// node-v<version>/, gh_<version>_.../). The wrapper is determined from the
// first entry and every subsequent entry must carry exactly that prefix —
// a root-level entry, a differently wrapped entry, or a textual-prefix
// sibling ("good/x" under wrapper "go/") is refused, and a failed
// extraction never publishes (prepare discards the whole staged tree).
// Flat archives (MinGit and the Windows gh zip) keep their entries rooted
// at dst but go through the same containment checks. Every file operation
// runs through os.Root anchored at dst, so a missed check can never land
// content outside the staged tree.
func extractArchive(archivePath, dst string, flat bool) error {
	isZip, err := isZipArchive(archivePath)
	if err != nil {
		return err
	}
	if isZip {
		return extractZipArchive(archivePath, dst, flat)
	}
	return extractTarArchive(archivePath, dst, flat)
}

// isZipArchive reports whether path starts with a zip local/central header.
// The archive format is chosen from the bytes, not a caller-supplied name.
func isZipArchive(archivePath string) (bool, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return false, fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	var magic [4]byte
	n, err := io.ReadFull(f, magic[:])
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read downloaded archive header: %w", err)
	}
	if n < 2 {
		return false, nil
	}
	return magic[0] == 'P' && magic[1] == 'K' &&
		(n >= 4 && (magic[2] == 3 && magic[3] == 4 || magic[2] == 5 && magic[3] == 6 || magic[2] == 7 && magic[3] == 8)), nil
}

func extractTarArchive(archivePath, dst string, flat bool) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(io.LimitReader(f, maxArtifactBytes))
	if err != nil {
		return fmt.Errorf("decompress downloaded archive: %w (the official distributions are gzipped tar archives)", err)
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("anchor extraction root at %s: %w", dst, err)
	}
	defer root.Close()
	tr := tar.NewReader(gz)
	prefix := ""
	files := 0
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive entry: %w", err)
		}
		name := filepath.ToSlash(filepath.Clean(hdr.Name))
		// filepath.Clean strips a trailing slash, but the wrapper directory
		// entry itself arrives as "go/" in real archives and must still be
		// recognised as carrying (and being) the prefix.
		if hdr.Typeflag == tar.TypeDir && strings.HasSuffix(hdr.Name, "/") {
			name += "/"
		}
		if !flat {
			if prefix == "" {
				slash := strings.Index(name, "/")
				if slash <= 0 || name[:slash] == ".." {
					return fmt.Errorf("archive entry %q has no distribution directory prefix, refusing", hdr.Name)
				}
				prefix = name[:slash+1]
			} else if !strings.HasPrefix(name, prefix) {
				// Root-level entries, entries of another wrapper directory and
				// textual-prefix siblings all land here: none of them belongs to
				// the single top-level distribution directory, and stripping a
				// prefix that is not there would scatter content at the staged
				// root where the launcher probe would not find it either.
				return fmt.Errorf("archive entry %q is outside the distribution directory %q, refusing", hdr.Name, strings.TrimSuffix(prefix, "/"))
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if name == "" {
			continue // the wrapper directory itself
		}
		hdr.Name = name
		if err := extractEntry(root, tr, hdr); err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeDir {
			files++
		}
	}
	if files == 0 {
		return errors.New("downloaded archive is empty, refusing to publish")
	}
	return nil
}

// extractZipArchive extracts an official zip with the same containment
// contract as the tarball path. Zip symlinks are refused (none of the
// official Node.js, MinGit or gh Windows/macOS zips use them), every entry
// path is checked for traversal/absolute/volume syntax, and the total
// extracted bytes are bounded by maxArtifactBytes.
func extractZipArchive(archivePath, dst string, flat bool) error {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open downloaded zip archive: %w", err)
	}
	defer zr.Close()
	root, err := os.OpenRoot(dst)
	if err != nil {
		return fmt.Errorf("anchor extraction root at %s: %w", dst, err)
	}
	defer root.Close()
	prefix := ""
	files := 0
	var total int64
	for _, zf := range zr.File {
		raw := zf.Name
		if strings.Contains(raw, "\\") {
			return fmt.Errorf("archive entry %q uses a backslash path, refusing", raw)
		}
		clean := path.Clean(raw)
		if path.IsAbs(raw) || strings.HasPrefix(clean, "../") || clean == ".." || clean == "." ||
			(len(clean) >= 2 && clean[1] == ':') {
			return fmt.Errorf("archive entry %q escapes the distribution directory, refusing", raw)
		}
		mode := zf.FileInfo().Mode()
		isDir := strings.HasSuffix(raw, "/") || mode.IsDir()
		nameWithSlash := clean
		if isDir {
			nameWithSlash += "/"
		}
		if !flat {
			if prefix == "" {
				slash := strings.Index(nameWithSlash, "/")
				if slash <= 0 || nameWithSlash[:slash] == ".." {
					return fmt.Errorf("archive entry %q has no distribution directory prefix, refusing", raw)
				}
				prefix = nameWithSlash[:slash+1]
			} else if !strings.HasPrefix(nameWithSlash, prefix) {
				return fmt.Errorf("archive entry %q is outside the distribution directory %q, refusing", raw, strings.TrimSuffix(prefix, "/"))
			}
			clean = strings.TrimPrefix(nameWithSlash, prefix)
			clean = strings.TrimSuffix(clean, "/")
		}
		if clean == "" || clean == "." {
			continue // the wrapper directory itself
		}
		target := filepath.FromSlash(clean)
		if isDir {
			if err := root.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("extract directory %q: %w", raw, err)
			}
			continue
		}
		if mode&os.ModeSymlink != 0 {
			return fmt.Errorf("archive entry %q is a symlink, refusing", raw)
		}
		if !mode.IsRegular() && mode != 0 {
			return fmt.Errorf("archive entry %q has unsupported mode %s, refusing", raw, mode)
		}
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of %q: %w", raw, err)
		}
		perm := mode.Perm()
		if perm&0o111 != 0 {
			perm = 0o755
		} else {
			perm = 0o644
		}
		if zf.UncompressedSize64 > uint64(maxArtifactBytes-total) {
			return fmt.Errorf("archive entry %q is larger than the remaining %d byte bound, refusing", raw, maxArtifactBytes-total)
		}
		rc, err := zf.Open()
		if err != nil {
			return fmt.Errorf("open archive entry %q: %w", raw, err)
		}
		out, err := root.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
		if err != nil {
			rc.Close()
			return fmt.Errorf("extract file %q: %w", raw, err)
		}
		remaining := maxArtifactBytes - total
		n, copyErr := io.Copy(out, io.LimitReader(rc, remaining+1))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return fmt.Errorf("extract file %q: %w", raw, copyErr)
		}
		if closeErr != nil {
			return fmt.Errorf("finish %q: %w", raw, closeErr)
		}
		if n > remaining {
			return fmt.Errorf("archive entry %q exceeds the total %d byte extraction bound, refusing", raw, maxArtifactBytes)
		}
		total += n
		files++
	}
	if files == 0 {
		return errors.New("downloaded archive is empty, refusing to publish")
	}
	return nil
}

// extractEntry writes one archive entry safely through root. Symlinks are
// re-checked by resolution, so a link whose target leaves dst fails the
// extraction; legal internal links are preserved as links.
func extractEntry(root *os.Root, r io.Reader, hdr *tar.Header) error {
	name := hdr.Name
	clean := filepath.Clean(name)
	if filepath.IsAbs(name) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
		return fmt.Errorf("archive entry %q escapes the distribution directory, refusing", name)
	}
	target := clean
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := root.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("extract directory %q: %w", name, err)
		}
	case tar.TypeReg:
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of %q: %w", name, err)
		}
		mode := os.FileMode(hdr.Mode) & 0o777
		if mode&0o0111 == 0 {
			mode = 0o644
		} else {
			mode = 0o755
		}
		out, err := root.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return fmt.Errorf("extract file %q: %w", name, err)
		}
		if _, err := io.Copy(out, io.LimitReader(r, maxArtifactBytes)); err != nil {
			out.Close()
			return fmt.Errorf("extract file %q: %w", name, err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("extract file %q: %w", name, err)
		}
	case tar.TypeSymlink:
		link := hdr.Linkname
		if filepath.IsAbs(link) {
			return fmt.Errorf("archive entry %q is an absolute symlink to %q, refusing", name, link)
		}
		resolved := filepath.Join(filepath.Dir(filepath.Join(root.Name(), target)), link)
		inside := root.Name()
		if resolved != inside && !strings.HasPrefix(resolved, inside+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q is a symlink leaving the distribution directory (%q), refusing", name, link)
		}
		if err := root.Symlink(link, target); err != nil {
			return fmt.Errorf("extract symlink %q: %w", name, err)
		}
	case tar.TypeLink:
		// Hard links inside official archives point at a sibling file;
		// materialise them as a copy so the published tree stays plain.
		src := filepath.Clean(hdr.Linkname)
		if filepath.IsAbs(src) || strings.HasPrefix(src, ".."+string(filepath.Separator)) || src == ".." {
			return fmt.Errorf("archive entry %q hard-links outside the distribution directory (%q), refusing", name, hdr.Linkname)
		}
		data, err := root.ReadFile(src)
		if err != nil {
			return fmt.Errorf("extract hard link %q: %w", name, err)
		}
		if err := root.WriteFile(target, data, 0o755); err != nil {
			return fmt.Errorf("extract hard link %q: %w", name, err)
		}
	default:
		return fmt.Errorf("archive entry %q has unsupported type %q, refusing", name, string(rune(hdr.Typeflag)))
	}
	return nil
}

// tightenModes makes a fully verified release tree read-only: files 0444
// (0555 when executable), directories 0555. Published toolchains are
// never writable by tasks.
func tightenModes(root string) error {
	// The release directory itself stays 0755: reclaim removes whole
	// releases by unlinking their entries, which needs write permission
	// on this directory; the read-only hardening covers every entry
	// inside it.
	if err := os.Chmod(root, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		if d.IsDir() {
			return os.Chmod(path, 0o555)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return nil // symlinks carry no own mode
		}
		if fi.Mode()&0o0111 != 0 {
			return os.Chmod(path, 0o555)
		}
		return os.Chmod(path, 0o444)
	})
}
