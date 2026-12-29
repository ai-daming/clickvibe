// python-build-standalone source: the pinned Astral release metadata
// resolves a Python compatibility line or exact version to one stable
// CPython build token (version+releasetag), and the official GitHub
// release asset plus its SHA256SUMS provide the verified archive. Only
// pinned GitHub release hosts are allowed.
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

var pythonHosts = map[string]bool{
	"api.github.com":                       true,
	"github.com":                           true,
	"release-assets.githubusercontent.com": true,
	"objects.githubusercontent.com":        true,
}

// pbsTriple maps the runner host to python-build-standalone's target
// triple for install_only archives. Unsupported platforms publish no
// artifact.
func pbsTriple(goos, goarch string) (string, bool) {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return "x86_64-unknown-linux-gnu", true
	case "linux/arm64":
		return "aarch64-unknown-linux-gnu", true
	case "darwin/amd64":
		return "x86_64-apple-darwin", true
	case "darwin/arm64":
		return "aarch64-apple-darwin", true
	}
	return "", false
}

const pbsLatestReleaseURL = "https://api.github.com/repos/astral-sh/python-build-standalone/releases/latest"

// resolvePythonVersion resolves a Python compatibility line or exact
// version against the latest pinned python-build-standalone release and
// returns the highest matching stable token <version>+<releasetag>.
func resolvePythonVersion(ctx context.Context, spec toolenv.Spec, goos, goarch string) (string, error) {
	triple, ok := pbsTriple(goos, goarch)
	if !ok {
		return "", fmt.Errorf("python %q on %s/%s: no official python-build-standalone distribution is available for this platform; use linux or darwin on amd64 or arm64, or install a compatible host Python 3 and retry", spec.Version, goos, goarch)
	}
	data, err := fetchLimited(ctx, pbsLatestReleaseURL, pythonHosts, maxMetadataBytes)
	if err != nil {
		return "", supplyFailure(spec, goos, goarch, "official python-build-standalone release metadata is unavailable ("+pbsLatestReleaseURL+")", err)
	}
	var rel struct {
		TagName string `json:"tag_name"`
		Assets  []struct {
			Name string `json:"name"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(data, &rel); err != nil {
		return "", supplyFailure(spec, goos, goarch, "official python-build-standalone release metadata could not be parsed", err)
	}
	suffix := "-" + triple + "-install_only.tar.gz"
	best := ""
	for _, a := range rel.Assets {
		if !strings.HasPrefix(a.Name, "cpython-") || !strings.HasSuffix(a.Name, suffix) {
			continue
		}
		mid := strings.TrimSuffix(strings.TrimPrefix(a.Name, "cpython-"), suffix)
		pyver, tag, ok := strings.Cut(mid, "+")
		if !ok || pyver == "" || tag == "" {
			continue
		}
		if rel.TagName != "" && tag != rel.TagName {
			continue
		}
		if parts, ok := numericParts(pyver); !ok || len(parts) < 2 {
			continue // pre-release or non-numeric builds never satisfy a line
		}
		if !toolenv.Satisfies(spec.Version, pyver) {
			continue
		}
		token := pyver + "+" + tag
		if exactSpec := (toolenv.Spec{Tool: toolenv.Python, Version: token}); !exactSpec.Valid() {
			continue
		}
		if best == "" || comparePublishedVersions(token, best) > 0 {
			best = token
		}
	}
	if best == "" {
		return "", fmt.Errorf("python %q on %s/%s: no official python-build-standalone stable release matches this request; choose a supported Python 3 line (for example 3 or 3.12) or install a compatible host Python 3 and retry", spec.Version, goos, goarch)
	}
	return best, nil
}

// pythonSource builds the pinned python-build-standalone source for one
// exact token already resolved (or supplied exactly) as
// <version>+<releasetag>.
func pythonSource(spec toolenv.Spec) (distSource, error) {
	pyver, tag, ok := strings.Cut(spec.Version, "+")
	if !ok || pyver == "" || tag == "" || strings.Contains(tag, "+") {
		return distSource{}, fmt.Errorf("python %s: pinned source requires an exact published release token such as 3.12.16+20261215", spec.Version)
	}
	if parts, ok := numericParts(pyver); !ok || len(parts) < 2 {
		return distSource{}, fmt.Errorf("python %s: release token has no numeric Python version", spec.Version)
	}
	releaseBase := "https://github.com/astral-sh/python-build-standalone/releases/download/" + tag
	checksumURL := releaseBase + "/SHA256SUMS"
	return distSource{
		hosts: pythonHosts,
		artifactName: func(v, goos, goarch string) string {
			triple, ok := pbsTriple(goos, goarch)
			if !ok {
				return ""
			}
			pv, _, _ := strings.Cut(v, "+")
			if pv == "" {
				return ""
			}
			return fmt.Sprintf("cpython-%s-%s-install_only.tar.gz", v, triple)
		},
		artifactURL: func(artifact string) string {
			return releaseBase + "/" + strings.ReplaceAll(artifact, "+", "%2B")
		},
		checksum: func(ctx context.Context, artifact string) (string, error) {
			data, err := fetchLimited(ctx, checksumURL, pythonHosts, maxChecksumBytes)
			if err != nil {
				return "", fmt.Errorf("fetch official python-build-standalone checksum listing %s: %w", checksumURL, err)
			}
			sum, ok := shasumsEntry(string(data), artifact)
			if !ok {
				return "", fmt.Errorf("official checksum of %s is not listed in %s", artifact, checksumURL)
			}
			return sum, nil
		},
		checksumSource: checksumURL,
	}, nil
}
