// Hosting client (gh) check and preparation for the init entry, used only
// when the customer selected GitHub project hosting.
//
// The customer's own gh on the ambient PATH is reused after an operational
// probe. Otherwise the pinned official GitHub CLI release is downloaded
// from its official origin (github.com/cli/cli, redirects restricted to the
// release asset host), verified against the release's published SHA-256
// checksum document before anything is extracted, probed for its version,
// and published atomically under <Root>/managed/gh/<version>/bin — the
// same source-verification contract the managed toolchains use (#1019).
// Nothing outside the install root is touched, no privilege is used, and
// the bin directory is reported through CheckResult.Resolved only. An
// interrupted download leaves only a staging directory, which the next
// prepare run removes before starting again.

package bootstrap

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ghPinnedVersion is the pinned official GitHub CLI release prepared when
// the host has no usable gh of its own.
const ghPinnedVersion = "2.108.0"

// ghManagedRelPath is the managed gh install directory under the root.
func ghManagedDir(root string) string {
	return filepath.Join(root, "managed", "gh", ghPinnedVersion)
}

// downloadTimeout bounds one artifact or checksum download.
const downloadTimeout = 15 * time.Minute

// size limits for the gh artifact and its checksum document.
const (
	maxGHArtifactBytes  = 64 << 20
	maxGHChecksumBytes  = 1 << 20
	maxGHExtractedBytes = 64 << 20
)

// allowedHosts are the only hosts a gh download or its redirects may touch.
var allowedHosts = map[string]bool{
	"github.com": true,
	"objects.githubusercontent.com": true,
	"release-assets.githubusercontent.com": true, // current release asset host
}

// ghSourceURLs build the artifact and checksum document URLs for the pinned
// release. Split out so tests can pin exactly what the seams receive.
func ghSourceURLs() (artifactURL string, checksumURL string, artifact string) {
	artifact = fmt.Sprintf("gh_%s_%s_%s.tar.gz", ghPinnedVersion, hostGOOS, runtime.GOARCH)
	base := "https://github.com/cli/cli/releases/download/v" + ghPinnedVersion
	return base + "/" + artifact, base + "/" + fmt.Sprintf("gh_%s_checksums.txt", ghPinnedVersion), artifact
}

// ghFetchArtifact and ghFetchChecksums are the download seams. Production
// uses httpDownload; tests substitute controlled fetches.
var (
	ghFetchArtifact  = func(ctx context.Context, url, dest string, limit int64) error { return httpDownload(ctx, url, dest, limit, allowedHosts) }
	ghFetchChecksums = func(ctx context.Context, url, dest string, limit int64) error { return httpDownload(ctx, url, dest, limit, allowedHosts) }
)

// checkHostingTool probes gh on the ambient PATH, then the managed install.
func checkHostingTool(ctx context.Context, req Request) CheckResult {
	const comp = CompHostingTool
	if exe, ok := lookupOnPath("gh"); ok {
		return probeGH(ctx, comp, exe)
	}
	if req.Context != nil && req.Context.Root != "" && hostGOOS != "windows" {
		exe := filepath.Join(ghManagedDir(req.Context.Root), "bin", "gh")
		if fi, err := os.Stat(exe); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return probeGH(ctx, comp, exe)
		}
	}
	return missingResult(comp,
		fmt.Sprintf("the hosting client gh was not found on PATH and is not installed under the root's managed directory (required by GitHub project hosting)"),
		fmt.Sprintf("re-run this entry to download the official GitHub CLI %s release from cli.github.com, verify its published SHA-256, and place gh under the install root; or install gh yourself and re-run", ghPinnedVersion))
}

// probeGH verifies exe actually answers "gh version".
func probeGH(ctx context.Context, comp Component, exe string) CheckResult {
	line, err := probe(ctx, exe, "", "--version")
	if err != nil {
		return failedResult(comp,
			"gh at "+exe+" is present but not usable: "+err.Error(),
			"remove or repair that gh install and re-run this entry")
	}
	if !strings.Contains(line, "gh version") {
		return failedResult(comp,
			"gh at "+exe+" reported "+line+" instead of a gh version",
			"remove or repair that gh install and re-run this entry")
	}
	return readyResult(comp, line+" at "+exe, filepath.Dir(exe))
}

// prepareHostingTool downloads, verifies, extracts, probes and publishes
// the pinned gh release. Idempotent (an existing managed install is probed
// and reused) and resumable (staging leftovers are removed first).
func prepareHostingTool(ctx context.Context, req Request) CheckResult {
	const comp = CompHostingTool
	if hostGOOS == "windows" {
		return failedResult(comp,
			fmt.Sprintf("managed gh preparation is not implemented for Windows in this build (requested release %s)", ghPinnedVersion),
			"install the GitHub CLI from https://cli.github.com (the installer may ask for approval; this entry never installs it for you), then re-run this entry")
	}
	bctx := req.Context
	if bctx == nil || bctx.Root == "" {
		return failedResult(comp, "no confirmed install root", "re-run this entry and confirm the install directory first")
	}
	binDir := filepath.Join(ghManagedDir(bctx.Root), "bin")
	exe := filepath.Join(binDir, "gh")
	if fi, err := os.Stat(exe); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		return probeGH(ctx, comp, exe)
	}
	artifactURL, checksumURL, artifact := ghSourceURLs()
	if err := prepareGHRelease(ctx, bctx.Root, artifactURL, checksumURL, artifact); err != nil {
		return failedResult(comp,
			"preparing the official GitHub CLI "+ghPinnedVersion+" release failed: "+err.Error(),
			"check network access to github.com and free writable space under "+bctx.Root+", then re-run this entry; an interrupted preparation resumes without losing anything")
	}
	return probeGH(ctx, comp, exe)
}

// prepareGHRelease stages the verified gh binary into the managed install.
func prepareGHRelease(ctx context.Context, root, artifactURL, checksumURL, artifact string) error {
	final := ghManagedDir(root)
	stagingParent := filepath.Dir(final)
	if err := os.MkdirAll(stagingParent, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", stagingParent, err)
	}
	// Remove leftover staging directories from an interrupted run before a
	// new preparation, under the parent directory this entry owns.
	entries, err := os.ReadDir(stagingParent)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", stagingParent, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".staging-gh-") {
			if err := os.RemoveAll(filepath.Join(stagingParent, e.Name())); err != nil {
				return fmt.Errorf("remove interrupted staging %s: %w", e.Name(), err)
			}
		}
	}
	staged, err := os.MkdirTemp(stagingParent, ".staging-gh-")
	if err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	defer os.RemoveAll(staged)

	archive := filepath.Join(staged, artifact)
	if err := ghFetchArtifact(ctx, artifactURL, archive, maxGHArtifactBytes); err != nil {
		return fmt.Errorf("download %s: %w", artifact, err)
	}
	sums := filepath.Join(staged, "checksums.txt")
	if err := ghFetchChecksums(ctx, checksumURL, sums, maxGHChecksumBytes); err != nil {
		return fmt.Errorf("download the release checksum document: %w", err)
	}
	want, err := sha256For(sums, artifact)
	if err != nil {
		return err
	}
	got, err := sha256File(archive)
	if err != nil {
		return fmt.Errorf("hash the downloaded artifact: %w", err)
	}
	if got != want {
		return fmt.Errorf("the downloaded %s does not match the published SHA-256 (expected %s, got %s); the download was discarded and nothing was installed", artifact, want, got)
	}

	binDir := filepath.Join(staged, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return fmt.Errorf("create staging bin: %w", err)
	}
	if err := extractTarEntry(archive, "/bin/gh", filepath.Join(binDir, "gh"), maxGHExtractedBytes); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(binDir, "gh"), 0o755); err != nil {
		return fmt.Errorf("make the gh binary executable: %w", err)
	}
	if err := os.Rename(staged, final); err != nil {
		if fi, serr := os.Lstat(final); serr == nil && fi.IsDir() {
			// A concurrent run published the same release; its content is
			// identical by construction (same pinned source and checksum).
			return nil
		}
		return fmt.Errorf("publish %s: %w", final, err)
	}
	return nil
}

// sha256For returns the published SHA-256 of artifact from a checksum
// document (each line: "<hex>  <file>").
func sha256For(checksumsFile, artifact string) (string, error) {
	data, err := os.ReadFile(checksumsFile)
	if err != nil {
		return "", fmt.Errorf("read the release checksum document: %w", err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[1] != artifact {
			continue
		}
		if len(fields[0]) != 64 {
			return "", fmt.Errorf("the checksum document entry for %s is not a SHA-256 digest", artifact)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return "", fmt.Errorf("the checksum document entry for %s is not hex: %v", artifact, err)
		}
		return fields[0], nil
	}
	return "", fmt.Errorf("the release checksum document has no entry for %s", artifact)
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractTarEntry extracts the single regular file whose path ends with
// suffix from a tar.gz archive into dest. It refuses anything that is not a
// plain relative regular file entry and bounds the extracted size.
func extractTarEntry(archive, suffix, dest string, limit int64) error {
	f, err := os.Open(archive)
	if err != nil {
		return fmt.Errorf("open the downloaded artifact: %w", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("the downloaded artifact is not a gzip archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read the downloaded archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || !strings.HasSuffix(hdr.Name, suffix) || strings.Contains(hdr.Name, "..") || filepath.IsAbs(hdr.Name) {
			continue
		}
		if hdr.Size > limit {
			return fmt.Errorf("archive entry %s is larger than the %d byte bound", hdr.Name, limit)
		}
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
		if err != nil {
			return fmt.Errorf("write %s: %w", dest, err)
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return fmt.Errorf("extract %s: %w", hdr.Name, err)
		}
		if err := out.Close(); err != nil {
			return fmt.Errorf("finish %s: %w", dest, err)
		}
		return nil
	}
	return fmt.Errorf("the downloaded archive has no %s entry; refusing to install an unverified layout", suffix)
}

// ghHTTPTransport is the HTTP transport used for official-source
// downloads. It is a variable only so tests can substitute a transport for
// the local TLS fixture server; the redirect policy is pinned in
// httpDownload and never bypassed.
var ghHTTPTransport = func() http.RoundTripper { return nil }

// checkOfficialRedirect is the redirect policy: a redirect that leaves the
// pinned official origin is refused, and the chain is bounded.
func checkOfficialRedirect(rawURL string, allowed map[string]bool) func(*http.Request, []*http.Request) error {
	return func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("too many redirects for %s", redactURL(rawURL))
		}
		if r.URL.Scheme != "https" || !allowed[r.URL.Hostname()] {
			return fmt.Errorf("a redirect left the official origin (to %s)", redactURL(r.URL.String()))
		}
		return nil
	}
}

// httpDownload streams url into dest over HTTPS, following redirects only
// within allowedHosts, and refuses bodies larger than limit.
func httpDownload(ctx context.Context, rawURL, dest string, limit int64, allowed map[string]bool) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" || !allowed[u.Hostname()] {
		return fmt.Errorf("refusing to download from %q: only HTTPS from the pinned official origin is allowed", redactURL(rawURL))
	}
	dctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		CheckRedirect: checkOfficialRedirect(rawURL, allowed),
		Transport:     ghHTTPTransport(),
	}

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered HTTP %d", redactURL(rawURL), resp.StatusCode)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("write %s: %w", dest, err)
	}
	n, err := io.Copy(out, io.LimitReader(resp.Body, limit+1))
	closeErr := out.Close()
	if err != nil {
		return fmt.Errorf("download %s: %w", redactURL(rawURL), err)
	}
	if closeErr != nil {
		return fmt.Errorf("finish %s: %w", dest, closeErr)
	}
	if n > limit {
		_ = os.Remove(dest)
		return fmt.Errorf("%s is larger than the %d byte bound; the partial download was discarded", redactURL(rawURL), limit)
	}
	return nil
}

// redactURL keeps failure lines bounded and query-free.
func redactURL(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		u.RawQuery, u.Fragment = "", ""
		raw = u.String()
	}
	return boundText(raw)
}
