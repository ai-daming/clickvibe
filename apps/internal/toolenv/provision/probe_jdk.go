// Functional JDK probe: a JRE-only distribution must never be published,
// so the probe requires javac and java, compiles a real Java source file
// with the staged javac, runs the compiled class with the staged java and
// verifies the reported release version and host platform.
package provision

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

const jdkProbeSource = `public class Probe {
    public static void main(String[] args) {
        System.out.println("version=" + System.getProperty("java.version"));
        System.out.println("runtime=" + System.getProperty("java.runtime.version"));
        System.out.println("os=" + System.getProperty("os.name"));
        System.out.println("arch=" + System.getProperty("os.arch"));
    }
}
`

func probeJDK(ctx context.Context, staged string, spec toolenv.Spec, goos, goarch string) error {
	binDir := toolenv.BinDir(staged)
	java := filepath.Join(binDir, "java")
	javac := filepath.Join(binDir, "javac")
	if err := requireExecutable(javac); err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: staged distribution is not a complete JDK: %w (a JRE alone does not satisfy JDK compilation); publish a full JDK or install a compatible host JDK and retry", spec.Version, goos, goarch, err)
	}
	if err := requireExecutable(java); err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: %w; publish a complete JDK or install a compatible host JDK and retry", spec.Version, goos, goarch, err)
	}
	core, _, _ := strings.Cut(spec.Version, "+")
	work, err := os.MkdirTemp("", "cv-jdk-probe-")
	if err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: create probe work directory: %w", spec.Version, goos, goarch, err)
	}
	defer os.RemoveAll(work)
	home := filepath.Join(work, "home")
	tmp := filepath.Join(work, "tmp")
	classes := filepath.Join(work, "classes")
	for _, d := range []string{home, tmp, classes} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("probe jdk %s on %s/%s: prepare probe directory: %w", spec.Version, goos, goarch, err)
		}
	}
	src := filepath.Join(work, "Probe.java")
	if err := os.WriteFile(src, []byte(jdkProbeSource), 0o644); err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: write probe source: %w", spec.Version, goos, goarch, err)
	}
	env := []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"HOME=" + home,
		"TMPDIR=" + tmp,
		"LANG=C",
		"LC_ALL=C",
	}
	if _, err := runProbeCommand(ctx, javac, work, env, "-d", classes, src); err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: staged javac failed to compile a probe class (full JDK compilation required): %w", spec.Version, goos, goarch, err)
	}
	verOut, err := runProbeCombined(ctx, javac, work, env, "-version")
	if err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: staged javac -version failed: %w", spec.Version, goos, goarch, err)
	}
	wantJavac := "javac " + core
	if got := strings.TrimSpace(verOut); got != wantJavac {
		return fmt.Errorf("probe jdk %s on %s/%s: staged javac reports %q, expected exactly %q, refusing to publish", spec.Version, goos, goarch, got, wantJavac)
	}
	runOut, err := runProbeCommand(ctx, java, work, env, "-cp", classes, "Probe")
	if err != nil {
		return fmt.Errorf("probe jdk %s on %s/%s: staged java failed to run the compiled probe class: %w", spec.Version, goos, goarch, err)
	}
	fields := parseProbeFields(runOut)
	if got := fields["version"]; got != core {
		return fmt.Errorf("probe jdk %s on %s/%s: staged java reports version %q, expected %q, refusing to publish", spec.Version, goos, goarch, got, core)
	}
	runtimeVersion := fields["runtime"]
	if runtimeVersion != spec.Version && !strings.HasPrefix(runtimeVersion, spec.Version+"-") {
		return fmt.Errorf("probe jdk %s on %s/%s: staged java reports runtime version %q, expected %q (or a %q- suffix), refusing to publish", spec.Version, goos, goarch, runtimeVersion, spec.Version, spec.Version)
	}
	if !jdkOSMatches(goos, fields["os"]) {
		return fmt.Errorf("probe jdk %s on %s/%s: staged java reports os.name %q for platform %s, refusing to publish", spec.Version, goos, goarch, fields["os"], goos)
	}
	if !jdkArchMatches(goarch, fields["arch"]) {
		return fmt.Errorf("probe jdk %s on %s/%s: staged java reports os.arch %q for architecture %s, refusing to publish", spec.Version, goos, goarch, fields["arch"], goarch)
	}
	return nil
}

func requireExecutable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("missing executable %s: %w", path, err)
	}
	if fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file (mode %o)", path, fi.Mode().Perm())
	}
	return nil
}

func parseProbeFields(out string) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			fields[k] = v
		}
	}
	return fields
}

func jdkOSMatches(goos, osName string) bool {
	lower := strings.ToLower(strings.TrimSpace(osName))
	switch goos {
	case "linux":
		return lower == "linux"
	case "darwin":
		return strings.Contains(lower, "mac") || strings.Contains(lower, "darwin")
	}
	return false
}

func jdkArchMatches(goarch, arch string) bool {
	lower := strings.ToLower(strings.TrimSpace(arch))
	switch goarch {
	case "amd64":
		return lower == "amd64" || lower == "x86_64" || lower == "x64"
	case "arm64":
		return lower == "aarch64" || lower == "arm64"
	}
	return false
}
