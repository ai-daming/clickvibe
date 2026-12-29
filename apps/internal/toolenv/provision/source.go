// Official distribution sources. Each supported tool family pins exactly
// one trusted origin and the checksum document published by that origin;
// redirects are restricted to the same origin's official download hosts.
// Nothing here derives a URL from repository content or caller input: the
// only variable part is the spec's version, which is validated to be a
// single path-safe token before it reaches this file.
package provision

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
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
	// fetch stages the artifact archive into dest; nil means download
	// over HTTPS from artifactURL (tests pin a fixture fetch).
	fetch func(ctx context.Context, url, dest string, limit int64) error
	// checksum fetches the official checksum of artifact.
	checksum func(ctx context.Context, artifact string) (string, error)
	// checksumSource names the checksum document for failure messages.
	checksumSource string
	// postExtract optionally performs a source-specific layout/launcher
	// step on the verified, extracted staged tree before probing.
	postExtract func(staged string, spec toolenv.Spec) error
}

// maxMetadataBytes bounds one official release metadata document (the
// python-build-standalone release listing is the largest, a few MB).
const maxMetadataBytes = 32 << 20

// goHosts: go.dev serves both the artifact (via a redirect) and the
// checksum JSON; dl.google.com is the official redirect target.
var goHosts = map[string]bool{"go.dev": true, "dl.google.com": true}

// nodeHosts: nodejs.org serves artifacts and SHASUMS256.txt directly.
var nodeHosts = map[string]bool{"nodejs.org": true}

// officialSource returns the pinned source for spec, rejecting unsupported
// combinations with a specific reason.
func officialSource(spec toolenv.Spec) (distSource, error) {
	switch spec.Tool {
	case toolenv.Go:
		if !exactGoReleaseToken(strings.TrimPrefix(spec.Version, "v")) {
			return distSource{}, fmt.Errorf("go %s: pinned source requires an exact published release token; a compatibility line must be resolved first", spec.Version)
		}
		return distSource{
			hosts: goHosts,
			artifactName: func(v, goos, goarch string) string {
				return goArtifactName(v, goos, goarch)
			},
			artifactURL: func(artifact string) string {
				return "https://go.dev/dl/" + artifact
			},
			checksum:       goChecksum,
			checksumSource: "https://go.dev/dl/?mode=json&include=all",
		}, nil
	case toolenv.Node:
		if !exactGoReleaseToken(strings.TrimPrefix(spec.Version, "v")) {
			return distSource{}, fmt.Errorf("node %s: pinned source requires an exact published release token; a compatibility line must be resolved first", spec.Version)
		}
		return distSource{
			hosts: nodeHosts,
			artifactName: func(v, goos, goarch string) string {
				return nodeArtifactName(v, goos, goarch)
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
	case toolenv.JDK:
		return jdkSource(spec)
	case toolenv.Python:
		return pythonSource(spec)
	case toolenv.Pnpm:
		return pnpmSource(spec)
	default:
		return distSource{}, fmt.Errorf("tool %q is not a supported managed tool family", spec.Tool)
	}
}

func nodeOS(goos string) string {
	switch goos {
	case "linux", "darwin":
		return goos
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
// A raw 64-hex digest is SHA-256 (Go, Node.js, Temurin, Python build
// standalone); an npm-style "sha512-<base64>" integrity value is verified
// with SHA-512. Malformed or foreign digests are refused before hashing.
func verifySum(path, wantSum, checksumSource string) error {
	algo := "sha256"
	wantHex := wantSum
	if encoded, ok := strings.CutPrefix(wantSum, "sha512-"); ok {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(raw) != sha512.Size {
			return fmt.Errorf("official checksum %q from %s is not a valid sha512 integrity digest, refusing", wantSum, checksumSource)
		}
		algo = "sha512"
		wantHex = hex.EncodeToString(raw)
	} else if strings.HasPrefix(wantSum, "sha512:") {
		wantHex = strings.TrimPrefix(wantSum, "sha512:")
		if len(wantHex) != sha512.Size*2 {
			return fmt.Errorf("official checksum %q from %s is not a valid sha512 digest, refusing", wantSum, checksumSource)
		}
		if _, err := hex.DecodeString(wantHex); err != nil {
			return fmt.Errorf("official checksum %q from %s is not a valid sha512 digest, refusing", wantSum, checksumSource)
		}
		algo = "sha512"
	} else if !isHex64(wantSum) {
		return fmt.Errorf("official checksum %q from %s is not a sha256 digest, refusing", wantSum, checksumSource)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open downloaded archive: %w", err)
	}
	defer f.Close()
	var h io.Writer
	var sum func() []byte
	if algo == "sha512" {
		hh := sha512.New()
		h = hh
		sum = func() []byte { return hh.Sum(nil) }
	} else {
		hh := sha256.New()
		h = hh
		sum = func() []byte { return hh.Sum(nil) }
	}
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash downloaded archive: %w", err)
	}
	got := hex.EncodeToString(sum())
	if got != wantHex {
		return fmt.Errorf("checksum mismatch: downloaded archive (%s) hashes to %s but official listing %s says %s, refusing to extract", algo, got, checksumSource, wantHex)
	}
	return nil
}

// extractArchive unpacks a tar.gz whose every entry is verified safe:
// relative paths inside dst, no path escape, no absolute target, and
// symlinks only as relative links that resolve inside dst. Files land
// with their tar mode (executable bits preserved), directories 0o755;
// tightenModes finishes the hardening after verification.
//
// Contract: the official distributions wrap everything in one top-level
// directory (go/, node-v<version>/). The wrapper is determined from the
// first entry and every subsequent entry must carry exactly that prefix —
// a root-level entry, a differently wrapped entry, or a textual-prefix
// sibling ("good/x" under wrapper "go/") is refused, and a failed
// extraction never publishes (prepare discards the whole staged tree).
// Every file operation runs through os.Root anchored at dst, so a missed
// check can never land content outside the staged tree.
func extractArchive(archivePath, dst string) error {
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
		if name == "" {
			continue // the wrapper directory itself
		}
		hdr.Name = name
		if err := extractEntry(root, tr, hdr); err != nil {
			return err
		}
	}
	if prefix == "" {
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
		// Archives such as python-build-standalone list a symlink before
		// any directory entry for its parent (their tar has no directory
		// entries at all), so create the parent explicitly.
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of symlink %q: %w", name, err)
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
		if err := root.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of hard link %q: %w", name, err)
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
