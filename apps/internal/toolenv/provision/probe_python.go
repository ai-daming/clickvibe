// Functional Python probe: runs a real script file with the staged
// python3 and verifies the exact numeric release version and host
// platform.
package provision

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

const pythonProbeScript = `import platform
import sys
print("version=%d.%d.%d" % (sys.version_info[0], sys.version_info[1], sys.version_info[2]))
print("platform=" + sys.platform)
print("machine=" + platform.machine())
`

func probePython(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	bin := filepath.Join(toolenv.BinDir(staged), "python3")
	if err := requireExecutable(bin); err != nil {
		return fmt.Errorf("probe python %s on %s/%s: staged distribution has no python3 launcher: %w; publish a complete python-build-standalone release or install a compatible host Python 3 and retry", spec.Version, goos, goarch, err)
	}
	core, _, _ := strings.Cut(spec.Version, "+")
	work, err := os.MkdirTemp("", "cv-python-probe-")
	if err != nil {
		return fmt.Errorf("probe python %s on %s/%s: create probe work directory: %w", spec.Version, goos, goarch, err)
	}
	defer os.RemoveAll(work)
	home := filepath.Join(work, "home")
	tmp := filepath.Join(work, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("probe python %s on %s/%s: prepare probe directory: %w", spec.Version, goos, goarch, err)
		}
	}
	script := filepath.Join(work, "probe.py")
	if err := os.WriteFile(script, []byte(pythonProbeScript), 0o644); err != nil {
		return fmt.Errorf("probe python %s on %s/%s: write probe script: %w", spec.Version, goos, goarch, err)
	}
	env := []string{
		"PATH=" + toolenv.BinDir(staged) + ":/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"PYTHONDONTWRITEBYTECODE=1",
	}
	out, err := runProbeCommand(ctx, bin, work, env, "-I", "-B", script)
	if err != nil {
		return fmt.Errorf("probe python %s on %s/%s: staged python3 failed to execute a script: %w", spec.Version, goos, goarch, err)
	}
	fields := parseProbeFields(out)
	if got := fields["version"]; got != core {
		return fmt.Errorf("probe python %s on %s/%s: staged python3 reports version %q, expected exactly %q, refusing to publish", spec.Version, goos, goarch, got, core)
	}
	if !pythonPlatformMatches(goos, fields["platform"]) {
		return fmt.Errorf("probe python %s on %s/%s: staged python3 reports sys.platform %q for platform %s, refusing to publish", spec.Version, goos, goarch, fields["platform"], goos)
	}
	if !pythonMachineMatches(goarch, fields["machine"]) {
		return fmt.Errorf("probe python %s on %s/%s: staged python3 reports machine %q for architecture %s, refusing to publish", spec.Version, goos, goarch, fields["machine"], goarch)
	}
	return nil
}

func pythonPlatformMatches(goos, platform string) bool {
	switch goos {
	case "linux":
		return strings.HasPrefix(platform, "linux")
	case "darwin":
		return platform == "darwin"
	}
	return false
}

func pythonMachineMatches(goarch, machine string) bool {
	machine = strings.ToLower(strings.TrimSpace(machine))
	switch goarch {
	case "amd64":
		return machine == "x86_64" || machine == "amd64"
	case "arm64":
		return machine == "aarch64" || machine == "arm64"
	}
	return false
}
