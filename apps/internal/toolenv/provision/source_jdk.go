// Eclipse Temurin JDK source: pinned Adoptium release metadata resolves a
// JDK 21 (or exact) request to one GA release token, and the official
// Temurin GitHub release asset plus its published sha256 listing provide
// the verified archive. Only official Adoptium/GitHub hosts are allowed;
// redirects stay on those hosts.
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

var adoptiumHosts = map[string]bool{
	"api.adoptium.net":                     true,
	"github.com":                           true,
	"release-assets.githubusercontent.com": true,
	"objects.githubusercontent.com":        true,
}

// adoptiumTarget maps the runner host to Adoptium's OS/architecture
// names. Unsupported combinations publish no artifact.
func adoptiumTarget(goos, goarch string) (osName, archName string, ok bool) {
	switch goos {
	case "linux":
		osName = "linux"
	case "darwin":
		osName = "mac"
	default:
		return "", "", false
	}
	switch goarch {
	case "amd64":
		archName = "x64"
	case "arm64":
		archName = "aarch64"
	default:
		return "", "", false
	}
	return osName, archName, true
}

func jdkMajor(version string) (int, bool) {
	core, _ := splitVersionToken(version)
	parts, ok := numericParts(core)
	if !ok || len(parts) == 0 || parts[0] <= 0 {
		return 0, false
	}
	return parts[0], true
}

// adoptiumAssetName derives the official Temurin asset name for an exact
// release token such as 21.0.13.1+2.
func adoptiumAssetName(version, osName, archName string) string {
	major, ok := jdkMajor(version)
	if !ok {
		return ""
	}
	return fmt.Sprintf("OpenJDK%dU-jdk_%s_%s_hotspot_%s.tar.gz",
		major, archName, osName, strings.ReplaceAll(version, "+", "_"))
}

// jdkReleaseToken extracts the exact Temurin GA token from release
// metadata, preferring the release tag (jdk-21.0.13.1+2) and otherwise
// stripping a trailing -LTS marker from openjdk_version.
func jdkReleaseToken(releaseName, openjdkVersion string) string {
	if t, ok := strings.CutPrefix(releaseName, "jdk-"); ok {
		releaseName = t
	} else if i := strings.Index(openjdkVersion, "-"); i > 0 {
		releaseName = openjdkVersion[:i]
	} else {
		releaseName = openjdkVersion
	}
	core, build := splitVersionToken(releaseName)
	if _, ok := numericParts(core); !ok || build == "" {
		return ""
	}
	return releaseName
}

// resolveJDKVersion resolves a JDK compatibility line or exact version
// against Adoptium's GA feature release metadata for this host platform
// and returns the highest matching exact release token.
func resolveJDKVersion(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
	osName, archName, ok := adoptiumTarget(goos, goarch)
	if !ok {
		return "", fmt.Errorf("jdk %q on %s/%s: no official Eclipse Temurin JDK distribution is published for this platform; use linux or darwin on amd64 or arm64, or install a compatible host JDK and retry", spec.Version, goos, goarch)
	}
	major, ok := jdkMajor(spec.Version)
	if !ok {
		return "", fmt.Errorf("jdk %q on %s/%s: version request has no numeric major feature release; declare a JDK version such as 21 and retry", spec.Version, goos, goarch)
	}
	best := ""
	for page := 0; page < 5; page++ {
		url := fmt.Sprintf("https://api.adoptium.net/v3/assets/feature_releases/%d/ga?architecture=%s&image_type=jdk&os=%s&vendor=eclipse&page=%d&page_size=20",
			major, archName, osName, page)
		data, err := fetchLimited(ctx, url, adoptiumHosts, maxMetadataBytes)
		if err != nil {
			return "", supplyFailure(spec, goos, goarch, "official Eclipse Temurin release metadata is unavailable ("+url+")", err)
		}
		var releases []struct {
			ReleaseName string `json:"release_name"`
			Binaries    []struct {
				Architecture string `json:"architecture"`
				ImageType    string `json:"image_type"`
				OS           string `json:"os"`
				Package      struct {
					Name     string `json:"name"`
					Link     string `json:"link"`
					Checksum string `json:"checksum"`
				} `json:"package"`
			} `json:"binaries"`
			VersionData struct {
				OpenJDKVersion string `json:"openjdk_version"`
			} `json:"version_data"`
		}
		if err := json.Unmarshal(data, &releases); err != nil {
			return "", supplyFailure(spec, goos, goarch, "official Eclipse Temurin release metadata could not be parsed", err)
		}
		if len(releases) == 0 {
			break
		}
		for _, rel := range releases {
			token := jdkReleaseToken(rel.ReleaseName, rel.VersionData.OpenJDKVersion)
			if token == "" || !(toolenv.Spec{Tool: toolenv.JDK, Version: token}.Valid()) {
				continue
			}
			if !toolenv.Satisfies(spec.Version, token) {
				continue
			}
			asset := adoptiumAssetName(token, osName, archName)
			hasArtifact := false
			for _, b := range rel.Binaries {
				if b.ImageType != "jdk" || b.OS != osName || b.Architecture != archName {
					continue
				}
				if asset != "" && b.Package.Name == asset && isHex64(b.Package.Checksum) {
					hasArtifact = true
					break
				}
			}
			if !hasArtifact {
				continue
			}
			if best == "" || comparePublishedVersions(token, best) > 0 {
				best = token
			}
		}
		if len(releases) < 20 {
			break
		}
	}
	if best == "" {
		return "", fmt.Errorf("jdk %q on %s/%s: no official Eclipse Temurin GA JDK release matches this request; publish/choose a supported JDK version (for example 21) or install a compatible host JDK and retry", spec.Version, goos, goarch)
	}
	return best, nil
}

// jdkSource builds the pinned Temurin source for one exact release token
// already resolved by resolveJDKVersion (or supplied exactly).
func jdkSource(spec toolenv.Spec) (distSource, error) {
	core, build := splitVersionToken(spec.Version)
	if build == "" || spec.Version != core+"+"+build {
		return distSource{}, fmt.Errorf("jdk %s: pinned source requires an exact published GA release token such as 21.0.13.1+2", spec.Version)
	}
	if major, ok := jdkMajor(spec.Version); !ok || major <= 0 {
		return distSource{}, fmt.Errorf("jdk %s: release token has no numeric major version", spec.Version)
	}
	checksumSource := fmt.Sprintf("Temurin release sha256 listing for jdk-%s", spec.Version)
	return distSource{
		hosts: adoptiumHosts,
		artifactName: func(v, goos, goarch string) string {
			osName, archName, ok := adoptiumTarget(goos, goarch)
			if !ok {
				return ""
			}
			return adoptiumAssetName(v, osName, archName)
		},
		artifactURL: func(artifact string) string {
			major, _ := jdkMajor(spec.Version)
			verSeg := strings.ReplaceAll(spec.Version, "+", "%2B")
			return fmt.Sprintf("https://github.com/adoptium/temurin%d-binaries/releases/download/jdk-%s/%s", major, verSeg, artifact)
		},
		checksum: func(ctx context.Context, artifact string) (string, error) {
			url := jdkSourceURLFor(spec.Version, artifact) + ".sha256.txt"
			data, err := fetchLimited(ctx, url, adoptiumHosts, maxChecksumBytes)
			if err != nil {
				return "", fmt.Errorf("fetch official Temurin checksum for %s: %w", artifact, err)
			}
			sum, ok := shasumsEntry(string(data), artifact)
			if !ok {
				return "", fmt.Errorf("official checksum of %s is not listed in %s", artifact, url)
			}
			return sum, nil
		},
		checksumSource: checksumSource,
		postExtract:    normalizeMacOSHomeLayout,
	}, nil
}

// normalizeMacOSHomeLayout normalizes the official macOS Temurin layout:
// after the distribution wrapper (jdk-<token>/) is stripped, bin/ and the
// rest of the JDK live under Contents/Home/, so those entries are
// relocated to the staged release root and the emptied Contents tree is
// removed, giving every platform the same canonical JAVA_HOME (bin/ at
// the release root). Archives that already carry bin/ at the stripped
// root have no Contents/Home and are returned unchanged.
func normalizeMacOSHomeLayout(staged string, _ toolenv.Spec) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	home := filepath.Join(staged, "Contents", "Home")
	// Both bundle levels must be real directories before promotion: a
	// symlinked Contents or Home changes the effective root of the
	// promotion and its link proofs, and ReadDir below would follow the
	// link while verifyPromotableHome's WalkDir would not traverse a root
	// link, skipping verification entirely. Archives without the bundle
	// (flat layout) keep the not-exist probe.
	if fi, err := os.Lstat(home); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("inspect staged Contents/Home directory: %w", err)
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("staged Contents/Home is not a real directory (mode %s), refusing to promote", fi.Mode())
	}
	if fi, err := os.Lstat(filepath.Dir(home)); err != nil {
		return fmt.Errorf("inspect staged Contents directory: %w", err)
	} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("staged Contents is not a real directory (mode %s), refusing to promote", fi.Mode())
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return fmt.Errorf("read staged Contents/Home directory: %w", err)
	}
	// extractArchive verified every symlink against the staged root
	// anchored at Contents/. Promoting Contents/Home/* two levels up
	// changes the effective root, so the old proof no longer bounds the
	// links: re-verify each relative link inside Contents/Home against
	// Contents/Home as the independent promotion root before moving
	// anything. Links must stay relative, resolve strictly inside the
	// promoted home, never point at a directory, and not collide with an
	// existing staged entry.
	if err := verifyPromotableHome(home, staged, entries); err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(home, e.Name()), filepath.Join(staged, e.Name())); err != nil {
			return fmt.Errorf("relocate staged %s from Contents/Home: %w", e.Name(), err)
		}
	}
	if err := os.RemoveAll(filepath.Join(staged, "Contents")); err != nil {
		return fmt.Errorf("remove emptied staged Contents directory: %w", err)
	}
	return nil
}

// verifyPromotableHome proves that promoting home (the staged
// Contents/Home directory) onto the staged release root keeps every
// symlink confined to the promoted home: only relative links resolving
// inside home to an existing non-directory entry may be promoted, and no
// promoted top-level entry (entries, read once by the caller) may
// collide with an entry already at the staged root.
func verifyPromotableHome(home, staged string, entries []os.DirEntry) error {
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("staged Contents/Home entry %s is a symlink, refusing to promote", e.Name())
		}
		if _, err := os.Lstat(filepath.Join(staged, e.Name())); err == nil {
			return fmt.Errorf("promoting Contents/Home entry %s collides with an existing staged entry, refusing", e.Name())
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("inspect staged entry %s: %w", e.Name(), err)
		}
	}
	return filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		rel, err := filepath.Rel(home, p)
		if err != nil {
			return fmt.Errorf("locate staged Contents/Home link %s: %w", p, err)
		}
		link, err := os.Readlink(p)
		if err != nil {
			return fmt.Errorf("read staged Contents/Home link %s: %w", rel, err)
		}
		if filepath.IsAbs(link) {
			return fmt.Errorf("staged Contents/Home link %s is absolute (%s), refusing to promote", rel, link)
		}
		resolved := filepath.Clean(filepath.Join(filepath.Dir(p), link))
		if resolved != home && !strings.HasPrefix(resolved, home+string(filepath.Separator)) {
			return fmt.Errorf("staged Contents/Home link %s resolves outside Contents/Home (%s), refusing to promote", rel, link)
		}
		fi, err := os.Stat(resolved)
		if err != nil {
			return fmt.Errorf("resolve staged Contents/Home link %s: %w", rel, err)
		}
		if fi.IsDir() {
			return fmt.Errorf("staged Contents/Home link %s points at a directory (%s), refusing to promote", rel, link)
		}
		return nil
	})
}

func jdkSourceURLFor(version, artifact string) string {
	major, _ := jdkMajor(version)
	verSeg := strings.ReplaceAll(version, "+", "%2B")
	return fmt.Sprintf("https://github.com/adoptium/temurin%d-binaries/releases/download/jdk-%s/%s", major, verSeg, artifact)
}
