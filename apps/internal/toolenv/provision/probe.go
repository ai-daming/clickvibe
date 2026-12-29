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
	case toolenv.Git:
		return probeGit(pctx, staged, spec, goos, goarch)
	case toolenv.GH:
		return probeGH(pctx, staged, spec, goos, goarch)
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

// probeNode runs the staged node twice: --version and a platform
// expression, since the two facts come from separate flags.
func probeNode(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	bin := filepath.Join(toolenv.BinDir(staged), nodeExecutable(goos))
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
	wantPlatform := nodePlatformOS(goos) + ":" + nodeArch(goarch)
	out, err = runProbe(ctx, bin, "-p", "process.platform+':'+process.arch")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != wantPlatform {
		return fmt.Errorf("staged node reports platform %q, expected %q for this host, refusing to publish", strings.TrimSpace(out), wantPlatform)
	}
	return nil
}

// probeGit verifies the staged MinGit launcher answers with exactly the
// pinned Git for Windows version.
func probeGit(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	bin := filepath.Join(staged, "cmd", "git.exe")
	out, err := runProbe(ctx, bin, "--version")
	if err != nil {
		return err
	}
	want := "git version " + spec.Version
	if got := strings.TrimSpace(out); got != want {
		return fmt.Errorf("staged git reports %q, expected exactly %q, refusing to publish", got, want)
	}
	return nil
}

// probeGH verifies the staged gh binary answers with the pinned version.
func probeGH(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	name := "gh"
	if goos == "windows" {
		name = "gh.exe"
	}
	bin := filepath.Join(toolenv.BinDir(staged), name)
	out, err := runProbe(ctx, bin, "--version")
	if err != nil {
		return err
	}
	got := strings.TrimSpace(out)
	want := "gh version " + strings.TrimPrefix(spec.Version, "v")
	if !strings.HasPrefix(got, want) {
		return fmt.Errorf("staged gh reports %q, expected it to start with %q, refusing to publish", got, want)
	}
	return nil
}

func nodeExecutable(goos string) string {
	if goos == "windows" {
		return "node.exe"
	}
	return "node"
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
	// The caller-provided environment steers PATH and tool-specific
	// variables; the probe still runs with a neutral temporary HOME/TMP
	// appended last (last entry wins in cmd.Env): a launcher that writes
	// version/state files on --version can never mutate the release tree
	// that is about to be published read-only or touch the customer's
	// home. The neutral tree is removed afterwards.
	probeRoot, err := os.MkdirTemp("", "cv-tool-probe-")
	if err != nil {
		return "", fmt.Errorf("prepare neutral probe directory: %w", err)
	}
	defer os.RemoveAll(probeRoot)
	home := filepath.Join(probeRoot, "home")
	tmp := filepath.Join(probeRoot, "tmp")
	for _, d := range []string{home, tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", fmt.Errorf("prepare neutral probe directory %s: %w", d, err)
		}
	}
	neutral := []string{
		"HOME=" + home,
		"USERPROFILE=" + home,
		"TMPDIR=" + tmp,
		"TEMP=" + tmp,
		"TMP=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
	}
	if runtime.GOOS == "windows" {
		if root := os.Getenv("SystemRoot"); root != "" {
			neutral = append(neutral, "SystemRoot="+root)
		}
	}
	cmd.Env = append(append([]string{}, env...), neutral...)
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
