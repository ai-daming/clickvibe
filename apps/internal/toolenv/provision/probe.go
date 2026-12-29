// Post-extraction verification: the staged release must actually run on
// this host and report exactly the requested version and this host's
// platform. Only a release that passes this probe is published.
package provision

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// probeRelease runs the staged toolchain's launcher and verifies the
// reported version and platform match the request and the host. It never
// modifies the staged tree.
func probeRelease(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	switch spec.Tool {
	case toolenv.Go:
		return probeGo(pctx, staged, spec, goos, goarch)
	case toolenv.Node:
		return probeNode(pctx, staged, spec, goos, goarch)
	case toolenv.JDK:
		return probeJDK(pctx, staged, spec, goos, goarch)
	case toolenv.Python:
		return probePython(pctx, staged, spec, goos, goarch)
	case toolenv.Pnpm:
		return probePnpm(pctx, staged, spec, goos, goarch)
	default:
		return fmt.Errorf("probe: tool %q has no verifier", spec.Tool)
	}
}

// probeGo runs <staged>/bin/go version. The official launcher prints
// "go version go<version> <goos>/<goarch>", which verifies both the
// running version and the platform in one shot.
func probeGo(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	out, err := runProbe(ctx, filepath.Join(toolenv.BinDir(staged), "go"), "version")
	if err != nil {
		return err
	}
	want := fmt.Sprintf("go version go%s %s/%s", spec.Version, goos, goarch)
	// Strict equality: any other version string, even one that merely
	// contains the requested one, refuses publication.
	if got := strings.TrimSpace(out); got != want {
		return fmt.Errorf("staged go reports %q, expected exactly %q, refusing to publish", got, want)
	}
	return nil
}

// probeNode runs <staged>/bin/node twice: --version and a platform
// expression, since the two facts come from separate flags.
func probeNode(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	bin := filepath.Join(toolenv.BinDir(staged), "node")
	version := strings.TrimPrefix(spec.Version, "v")
	out, err := runProbe(ctx, bin, "--version")
	if err != nil {
		return err
	}
	// Strict equality on the full reported version: v22.14.0 never passes
	// for v22.14 or v22.14.0-rc1, and vice versa.
	if got := strings.TrimSpace(out); got != "v"+version {
		return fmt.Errorf("staged node reports version %q, expected exactly v%s, refusing to publish", got, version)
	}
	wantPlatform := nodeOS(goos) + ":" + nodeArch(goarch)
	out, err = runProbe(ctx, bin, "-p", "process.platform+':'+process.arch")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != wantPlatform {
		return fmt.Errorf("staged node reports platform %q, expected %q for this host, refusing to publish", strings.TrimSpace(out), wantPlatform)
	}
	return nil
}

// runProbe executes one probe command with a clean environment (no
// inherited tool cache variables can steer the probe) and a concrete
// timeout.
func runProbe(ctx context.Context, bin string, args ...string) (string, error) {
	env := []string{"PATH=" + filepath.Dir(bin) + ":/usr/bin:/bin", "HOME=" + filepath.Dir(filepath.Dir(bin))}
	return runProbeCommand(ctx, bin, "", env, args...)
}

// runProbeCommand executes one probe process with an explicit clean
// environment and working directory. It keeps the concrete host reason
// (exec error and launcher stderr) and this host's platform in the
// failure.
func runProbeCommand(ctx context.Context, bin, dir string, env []string, args ...string) (string, error) {
	return runProbeExec(ctx, bin, dir, env, false, args...)
}

// runProbeCombined is runProbeCommand for tools such as javac -version
// whose version banner may be written to either standard stream.
func runProbeCombined(ctx context.Context, bin, dir string, env []string, args ...string) (string, error) {
	return runProbeExec(ctx, bin, dir, env, true, args...)
}

func runProbeExec(ctx context.Context, bin, dir string, env []string, combined bool, args ...string) (string, error) {
	if _, err := os.Stat(bin); err != nil {
		return "", fmt.Errorf("probe launcher %s: %w", bin, err)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if combined {
		cmd.Stdout = &stdout
		cmd.Stderr = &stdout
	}
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("probe %s %s on %s/%s: %w (stderr: %s)", bin, strings.Join(args, " "), runtime.GOOS, runtime.GOARCH, err, truncate(stderr.String(), 400))
	}
	if combined {
		return stdout.String(), nil
	}
	return stdout.String(), nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// probeFn is the post-extraction verifier; a variable only so tests can
// pin a stub verifier for fixture launchers.
var probeFn = probeRelease
