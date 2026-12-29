// Functional pnpm probe: pnpm is a JavaScript CLI that runs under a
// Node.js runtime. The probe locates a real Node.js executable (preferring
// published managed Node releases in the same tool cache, then ambient
// PATH), prepends its bin directory, runs the published bin/pnpm launcher
// with --version and requires the exact requested version. Entry code
// prepends the selected Node.js release bin when actually running pnpm.
package provision

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// probeLookPath is a seam for tests to control ambient Node discovery.
var probeLookPath = exec.LookPath

type nodeCandidate struct {
	version string
	bin     string
}

// pnpmNodeCandidates lists Node.js executables that can run the pnpm
// launcher: valid published Node releases in the same managed cache, in
// descending version order, followed by an ambient PATH node.
func pnpmNodeCandidates(staged, goos, goarch string) []string {
	var cached []nodeCandidate
	platformDir := filepath.Dir(staged)
	toolchainDir := filepath.Dir(filepath.Dir(platformDir))
	nodeParent := filepath.Join(toolchainDir, string(toolenv.Node), filepath.Base(platformDir))
	nodeParentReal := false
	if fi, err := os.Lstat(nodeParent); err == nil && fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		nodeParentReal = true
	}
	if entries, err := os.ReadDir(nodeParent); nodeParentReal && err == nil {
		for _, e := range entries {
			if !e.IsDir() || e.Type()&os.ModeSymlink != 0 {
				continue
			}
			spec := toolenv.Spec{Tool: toolenv.Node, Version: e.Name()}
			if !spec.Valid() {
				continue
			}
			dir := filepath.Join(nodeParent, e.Name())
			if err := toolenv.Validate(dir, spec, goos, goarch); err != nil {
				continue
			}
			bin := filepath.Join(toolenv.BinDir(dir), "node")
			if err := requireExecutable(bin); err == nil {
				cached = append(cached, nodeCandidate{version: e.Name(), bin: bin})
			}
		}
	}
	sort.Slice(cached, func(i, j int) bool {
		return comparePublishedVersions(cached[i].version, cached[j].version) > 0
	})
	out := make([]string, 0, len(cached)+1)
	seen := map[string]bool{}
	for _, c := range cached {
		out = append(out, c.bin)
		seen[c.bin] = true
	}
	if p, err := probeLookPath("node"); err == nil {
		if abs, aerr := filepath.Abs(p); aerr == nil {
			p = abs
		}
		if !seen[p] {
			out = append(out, p)
		}
	}
	return out
}

func probePnpm(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	launcher := filepath.Join(toolenv.BinDir(staged), "pnpm")
	if err := requireExecutable(launcher); err != nil {
		return fmt.Errorf("probe pnpm %s on %s/%s: staged release has no executable bin/pnpm launcher: %w; publish the official pnpm registry package with its launcher", spec.Version, goos, goarch, err)
	}
	var candidates []string
	if selected, ok := nodeRuntimeFromContext(ctx); ok {
		if !filepath.IsAbs(selected) {
			return fmt.Errorf("probe pnpm %s on %s/%s: selected Node.js runtime %q must be an absolute executable path; resolve the selected Node.js entry and retry", spec.Version, goos, goarch, selected)
		}
		if err := requireExecutable(selected); err != nil {
			return fmt.Errorf("probe pnpm %s on %s/%s: selected Node.js runtime %s is unusable: %w; acquire or install the selected Node.js runtime first, then retry", spec.Version, goos, goarch, selected, err)
		}
		// The caller pinned the Node runtime: use exactly that entry and
		// never fall back to another cached or ambient PATH node.
		candidates = []string{selected}
	} else {
		candidates = pnpmNodeCandidates(staged, goos, goarch)
	}
	if len(candidates) == 0 {
		return fmt.Errorf("probe pnpm %s on %s/%s: pnpm requires a Node.js runtime (>=18.12) on PATH or a published managed Node.js release in the tool cache; install Node.js or acquire/select the Node.js release first, then retry", spec.Version, goos, goarch)
	}
	work, err := os.MkdirTemp("", "cv-pnpm-probe-")
	if err != nil {
		return fmt.Errorf("probe pnpm %s on %s/%s: create probe work directory: %w", spec.Version, goos, goarch, err)
	}
	defer os.RemoveAll(work)
	home := filepath.Join(work, "home")
	tmp := filepath.Join(work, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("probe pnpm %s on %s/%s: prepare probe directory: %w", spec.Version, goos, goarch, err)
		}
	}
	var failures []string
	for _, node := range candidates {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("probe pnpm %s on %s/%s: stopped while trying Node.js runtimes: %w", spec.Version, goos, goarch, err)
		}
		// The probe runs in an empty isolated work directory with a private
		// HOME/XDG tree, so a project packageManager declaration or user
		// pnpm config can never make pnpm switch itself to another version.
		env := []string{
			"PATH=" + filepath.Dir(node) + ":" + toolenv.BinDir(staged) + ":/usr/bin:/bin",
			"HOME=" + home,
			"TMPDIR=" + tmp,
			"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
			"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
			"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		}
		out, err := runProbeCommand(ctx, launcher, work, env, "--version")
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", node, err))
			continue
		}
		got := strings.TrimSpace(out)
		if got != spec.Version {
			return fmt.Errorf("probe pnpm %s on %s/%s: staged pnpm reports version %q, expected exactly %q, refusing to publish", spec.Version, goos, goarch, got, spec.Version)
		}
		return nil
	}
	return fmt.Errorf("probe pnpm %s on %s/%s: no available Node.js runtime could run the staged pnpm launcher (need Node.js >=18.12; tried %s); install/select a compatible Node.js and retry", spec.Version, goos, goarch, strings.Join(failures, "; "))
}
