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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
}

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
				if arch == "" || nodeOS(goos) == "" {
					return ""
				}
				return fmt.Sprintf("node-v%s-%s-%s.tar.gz", v, nodeOS(goos), arch)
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
	default:
		return distSource{}, fmt.Errorf("tool %q is not provisioned in this wave: only go and node have pinned official sources", spec.Tool)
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

// fetchHTTP downloads url into dest over the pinned official HTTPS
// source, bounded by limit bytes.
func (s distSource) fetchHTTP(ctx context.Context, urlStr, dest string, limit int64) error {
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	data, err := fetchLimited(dctx, urlStr, s.hosts, limit)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dest, data, 0o644); err != nil {
		return fmt.Errorf("stage downloaded archive %s: %w", urlStr, err)
	}
	return nil
}

// fetchLimited downloads url over HTTPS with controlled redirects (only
// hosts in allowed, https only) and a hard byte limit.
func fetchLimited(ctx context.Context, urlStr string, allowed map[string]bool, limit int64) ([]byte, error) {
	u, err := url.Parse(urlStr)
	if err != nil || u.Scheme != "https" || !allowed[u.Hostname()] {
		return nil, fmt.Errorf("refusing non-official source %q", urlStr)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, fmt.Errorf("build request for %s: %w", urlStr, err)
	}
	resp, err := restrictedClient(allowed).Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", urlStr, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: unexpected status %s", urlStr, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", urlStr, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("download %s: exceeds %d byte limit, refusing", urlStr, limit)
	}
	return data, nil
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

// extractArchive unpacks a tar.gz whose every entry is verified safe:
// relative paths inside dst, no path escape, no absolute target, and
// symlinks only as relative links that resolve inside dst. Files land
// with their tar mode (executable bits preserved), directories 0o755;
// tightenModes finishes the hardening after verification.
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
	tr := tar.NewReader(gz)
	// Official distributions wrap everything in one top-level directory
	// (go/, node-v<version>/). The release directory plays that role, so
	// the wrapper prefix is stripped after every entry is verified to
	// carry it — a foreign layout without the wrapper is refused.
	prefix := ""
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read archive entry: %w", err)
		}
		if prefix == "" {
			top := strings.SplitN(filepath.ToSlash(filepath.Clean(hdr.Name)), "/", 2)[0]
			if top == "" || top == "." || top == ".." {
				return fmt.Errorf("archive entry %q has no distribution directory prefix, refusing", hdr.Name)
			}
			prefix = top + "/"
		}
		name := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(hdr.Name)), prefix)
		if name == "" {
			continue // the wrapper directory itself
		}
		hdr.Name = name
		if err := extractEntry(tr, hdr, dst); err != nil {
			return err
		}
	}
	if prefix == "" {
		return errors.New("downloaded archive is empty, refusing to publish")
	}
	return nil
}

// extractEntry writes one archive entry safely. Symlinks are re-checked
// by resolution, so a link whose target leaves dst fails the extraction.
func extractEntry(r io.Reader, hdr *tar.Header, dst string) error {
	name := hdr.Name
	clean := filepath.Clean(name)
	if filepath.IsAbs(name) || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || clean == ".." {
		return fmt.Errorf("archive entry %q escapes the distribution directory, refusing", name)
	}
	target := filepath.Join(dst, clean)
	switch hdr.Typeflag {
	case tar.TypeDir:
		if err := os.MkdirAll(target, 0o755); err != nil {
			return fmt.Errorf("extract directory %q: %w", name, err)
		}
	case tar.TypeReg:
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return fmt.Errorf("prepare parent of %q: %w", name, err)
		}
		mode := os.FileMode(hdr.Mode) & 0o777
		if mode&0o0111 == 0 {
			mode = 0o644
		} else {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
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
		resolved := filepath.Join(filepath.Dir(target), link)
		if resolved != dst && !strings.HasPrefix(resolved, dst+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q is a symlink leaving the distribution directory (%q), refusing", name, link)
		}
		if err := os.Symlink(link, target); err != nil {
			return fmt.Errorf("extract symlink %q: %w", name, err)
		}
	case tar.TypeLink:
		// Hard links inside official archives point at a sibling file;
		// materialise them as a copy so the published tree stays plain.
		src := filepath.Join(dst, filepath.Clean(hdr.Linkname))
		if src != dst && !strings.HasPrefix(src, dst+string(filepath.Separator)) {
			return fmt.Errorf("archive entry %q hard-links outside the distribution directory, refusing", name)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return fmt.Errorf("extract hard link %q: %w", name, err)
		}
		if err := os.WriteFile(target, data, 0o755); err != nil {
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
