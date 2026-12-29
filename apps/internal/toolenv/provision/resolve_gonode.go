// Compatibility-line resolution for the exact #1019 Go and Node.js
// families. A short numeric declaration (go.mod "go 1.27",
// .node-version "22" or "22.14") is resolved against the family's pinned
// official release listing to one exact stable release token that
// publishes an artifact for the host platform; a three-part token is
// already exact and passes through. Nothing here ever constructs a
// download name that the official listing did not publish.

package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// resolveGoVersion resolves a Go request from https://go.dev's official
// release listing (the same pinned origin and document as the checksum).
func resolveGoVersion(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
	if exactGoReleaseToken(spec.Version) {
		return spec.Version, nil
	}
	url := "https://go.dev/dl/?mode=json&include=all"
	data, err := fetchLimited(ctx, url, goHosts, maxChecksumBytes)
	if err != nil {
		return "", supplyFailure(spec, goos, goarch, "official Go release metadata is unavailable ("+url+")", err)
	}
	var releases []struct {
		Version string `json:"version"`
		Files   []struct {
			Filename string `json:"filename"`
		} `json:"files"`
	}
	if err := json.Unmarshal(data, &releases); err != nil {
		return "", supplyFailure(spec, goos, goarch, "official Go release metadata could not be parsed", err)
	}
	best := ""
	for _, rel := range releases {
		token := strings.TrimPrefix(rel.Version, "go")
		if !toolenv.Satisfies(spec.Version, token) {
			continue
		}
		artifact := goArtifactName(token, goos, goarch)
		if artifact == "" {
			continue
		}
		published := false
		for _, f := range rel.Files {
			if f.Filename == artifact {
				published = true
				break
			}
		}
		if !published {
			continue
		}
		if best == "" || comparePublishedVersions(token, best) > 0 {
			best = token
		}
	}
	return resolvedLineToken(spec, best, goos, goarch, "no official Go release matches this request on this platform")
}

// resolveNodeVersion resolves a Node.js request from nodejs.org's official
// dist index (the same pinned origin as the artifacts and SHASUMS256.txt).
func resolveNodeVersion(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
	if exactGoReleaseToken(strings.TrimPrefix(spec.Version, "v")) {
		return spec.Version, nil
	}
	url := "https://nodejs.org/dist/index.json"
	data, err := fetchLimited(ctx, url, nodeHosts, maxMetadataBytes)
	if err != nil {
		return "", supplyFailure(spec, goos, goarch, "official Node.js release metadata is unavailable ("+url+")", err)
	}
	var releases []struct {
		Version string   `json:"version"`
		LTS     any      `json:"lts"`
		Files   []string `json:"files"`
	}
	if err := json.Unmarshal(data, &releases); err != nil {
		return "", supplyFailure(spec, goos, goarch, "official Node.js release metadata could not be parsed", err)
	}
	best := ""
	bestAcceptable := ""
	for _, rel := range releases {
		token := strings.TrimPrefix(rel.Version, "v")
		if !toolenv.Satisfies(spec.Version, token) {
			continue
		}
		// Pre-release or non-numeric dist entries (rc, nightlies) can never
		// satisfy: Satisfies rejects non-numeric published components.
		artifact := nodeArtifactName(token, goos, goarch)
		if artifact == "" {
			continue
		}
		// The dist index lists the platform artifacts each release actually
		// publishes using bare platform labels ("linux-x64") or macOS tar
		// labels ("osx-arm64-tar"): a newer release may have dropped this
		// platform while older releases on the same line still publish it.
		// Only a release whose listing contains the platform is a candidate;
		// the full archive name is accepted too so a renamed listing style
		// cannot hide a published artifact.
		published := false
		platformFile := strings.TrimPrefix(artifact, "node-v"+token+"-")
		wanted := nodeIndexFileEntries(platformFile)
		for _, f := range rel.Files {
			for _, w := range wanted {
				if f == w {
					published = true
					break
				}
			}
		}
		if !published {
			continue
		}
		if best == "" || comparePublishedVersions(token, best) > 0 {
			best = token
		}
		if !acceptsVersion(ctx, token) {
			continue
		}
		if bestAcceptable == "" || comparePublishedVersions(token, bestAcceptable) > 0 {
			bestAcceptable = token
		}
	}
	if bestAcceptable == "" && best != "" {
		// The line has published releases for this platform, but the
		// caller's declared constraints reject every one of them.
		return "", fmt.Errorf("node %q on %s/%s: every official release on this line is rejected by the declared version constraints; declare an exact version in .node-version or package.json engines.node and retry", spec.Version, goos, goarch)
	}
	return resolvedLineToken(spec, bestAcceptable, goos, goarch, "no official Node.js release matches this request on this platform")
}

// resolvedLineToken guards the resolver's answer: it must be a real exact
// release token satisfying the requested line, never a bare line itself.
func resolvedLineToken(spec toolenv.Spec, token, goos, goarch, missing string) (string, error) {
	if token == "" {
		return "", fmt.Errorf("%s %q on %s/%s: %s; check the declared version, publish a supported release, or install a compatible host %s and retry",
			spec.Tool, spec.Version, goos, goarch, missing, spec.Tool)
	}
	if !exactGoReleaseToken(strings.TrimPrefix(token, "v")) {
		return "", fmt.Errorf("resolve %s %q on %s/%s: official metadata produced non-exact release token %q",
			spec.Tool, spec.Version, goos, goarch, token)
	}
	return token, nil
}

// exactGoReleaseToken reports whether v names one exact stable release
// (at least three dotted numeric components). One- and two-part tokens
// are compatibility lines and must be resolved first.
func exactGoReleaseToken(v string) bool {
	parts, ok := numericParts(v)
	return ok && len(parts) >= 3
}

// goArtifactName builds the archive file name go.dev publishes for a
// token on goos/goarch, or "" when the platform has no distribution.
func goArtifactName(version, goos, goarch string) string {
	if !exactGoReleaseToken(version) {
		return ""
	}
	return fmt.Sprintf("go%s.%s-%s.tar.gz", version, goos, goarch)
}

// nodeIndexFileEntries returns the labels nodejs.org's dist index uses
// for an archive's platform: a bare "<os>-<arch>" label on Linux and an
// "osx-<arch>-tar" label on macOS (the index says "osx" and only marks
// the archive kind), plus the full archive name so a listing style that
// spells it out still counts.
func nodeIndexFileEntries(platformFile string) []string {
	base, ok := strings.CutSuffix(platformFile, ".tar.gz")
	if !ok {
		return []string{platformFile}
	}
	osName, arch, ok := strings.Cut(base, "-")
	if !ok {
		return []string{platformFile}
	}
	switch osName {
	case "linux":
		return []string{base, platformFile}
	case "darwin":
		return []string{"osx-" + arch + "-tar", platformFile}
	case "win":
		return []string{base + "-zip", platformFile}
	}
	return []string{platformFile}
}

// nodeArtifactName builds the archive file name nodejs.org publishes for
// a token on goos/goarch, or "" when the platform has no distribution.
func nodeArtifactName(version, goos, goarch string) string {
	if !exactGoReleaseToken(version) {
		return ""
	}
	arch := nodeArch(goarch)
	osName := nodeArtifactOS(goos)
	if arch == "" || osName == "" {
		return ""
	}
	ext := "tar.gz"
	if goos == "windows" {
		ext = "zip"
	}
	return fmt.Sprintf("node-v%s-%s-%s.%s", version, osName, arch, ext)
}
