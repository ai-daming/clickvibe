// pnpm source: pnpm ships as an npm registry package. The pinned registry
// metadata supplies the official sha512 integrity for the exact package
// version, and the tarball is verified before extraction. The published
// layout keeps the package's relative files intact and adds a POSIX
// launcher at bin/pnpm that runs the package CLI under the `node` found on
// PATH (the entry prepends the selected Node.js release bin).
package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

var npmRegistryHosts = map[string]bool{"registry.npmjs.org": true}

const pnpmLauncher = `#!/bin/sh
set -eu
bindir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
exec node "$bindir/pnpm.cjs" "$@"
`

func pnpmSource(spec toolenv.Spec) (distSource, error) {
	if !exactPnpmVersion(spec.Version) {
		return distSource{}, fmt.Errorf("pnpm %q: pinned source requires an exact version such as 10.34.10", spec.Version)
	}
	metaURL := "https://registry.npmjs.org/pnpm/" + spec.Version
	return distSource{
		hosts: npmRegistryHosts,
		artifactName: func(v, goos, goarch string) string {
			if !exactPnpmVersion(v) {
				return ""
			}
			return "pnpm-" + v + ".tgz"
		},
		artifactURL: func(artifact string) string {
			return "https://registry.npmjs.org/pnpm/-/" + artifact
		},
		checksum: func(ctx context.Context, artifact string) (string, error) {
			data, err := fetchLimited(ctx, metaURL, npmRegistryHosts, maxMetadataBytes)
			if err != nil {
				return "", fmt.Errorf("fetch official pnpm registry metadata %s: %w", metaURL, err)
			}
			var meta struct {
				Dist struct {
					Integrity string `json:"integrity"`
					Tarball   string `json:"tarball"`
				} `json:"dist"`
			}
			if err := json.Unmarshal(data, &meta); err != nil {
				return "", fmt.Errorf("parse official pnpm registry metadata %s: %w", metaURL, err)
			}
			if !strings.HasPrefix(meta.Dist.Integrity, "sha512-") {
				return "", fmt.Errorf("official pnpm registry metadata %s publishes no sha512 integrity for %s; refusing to install an unverified package", metaURL, spec.Version)
			}
			return meta.Dist.Integrity, nil
		},
		checksumSource: metaURL,
		postExtract: func(staged string, s toolenv.Spec) error {
			binDir := filepath.Join(staged, "bin")
			cli := filepath.Join(binDir, "pnpm.cjs")
			if fi, err := os.Stat(cli); err != nil || fi.IsDir() {
				mjs := filepath.Join(binDir, "pnpm.mjs")
				layoutHint := "this pnpm release does not ship the Node CLI entry bin/pnpm.cjs"
				if _, mErr := os.Stat(mjs); mErr == nil {
					layoutHint = "this pnpm release ships a native-binary/Corepack wrapper layout (bin/pnpm.mjs) instead of the Node CLI bin/pnpm.cjs; use a pnpm release that ships the Node CLI entry or install a compatible host pnpm"
				}
				return fmt.Errorf("pnpm %s: %s: %v", s.Version, layoutHint, err)
			}
			launcher := filepath.Join(binDir, "pnpm")
			if _, err := os.Lstat(launcher); err == nil {
				return fmt.Errorf("pnpm %s: extracted package already contains bin/pnpm, refusing to replace it", s.Version)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("pnpm %s: inspect extracted bin/pnpm: %w", s.Version, err)
			}
			if err := os.WriteFile(launcher, []byte(pnpmLauncher), 0o755); err != nil {
				return fmt.Errorf("pnpm %s: write bin/pnpm launcher: %w", s.Version, err)
			}
			return nil
		},
	}, nil
}
