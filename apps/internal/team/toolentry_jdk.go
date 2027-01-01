package team

// Host JDK selection for the Team plan flow (#1198). The previous rule
// derived JAVA_HOME from any probed java executable; on macOS that let the
// /usr/bin system launcher (whose hard-linked javac sibling satisfies the
// completeness check) turn JAVA_HOME=/usr and make the launcher re-execute
// itself inside the task. The selection therefore runs in three stages
// before the existing managed fallback is consulted:
//
//  1. The macOS system launchers are rejected by resolved real path before
//     any execution (jdkSystemLauncherPath).
//  2. Real installations are discovered per platform (jdkHostHomes) after
//     the PATH candidate, preserving real and symlinked installs.
//  3. Every candidate is probed as java and javac under the run's effective
//     environment with the candidate's own JAVA_HOME applied — exactly what
//     the launch will use — so a launcher that would re-execute itself
//     fails here, inside the bounded probe with process-group cleanup,
//     instead of spinning inside the task.
//
// A candidate that is incomplete, incompatible, unusable or times out is
// recorded with its phase and cause and the next candidate is tried; when
// none is usable, the existing managed-cache rules of resolveCommandTool
// follow and the recorded causes name what was wrong.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// jdkHostHome is one discovered host JDK installation. Path is the path as
// discovered (possibly a symbolic link), Real its resolved real directory.
// JAVA_HOME and the granted read root always use Real so the sandbox sees
// exactly the directory that exists; Path is preserved so the recorded
// evidence can name both forms.
type jdkHostHome struct {
	Path string
	Real string
}

// jdkMaxRecordedAttempts bounds the recorded candidate attempts: the
// failure cause stays a bounded, single-line diagnostic that names the
// phases that failed and counts any further attempts instead of growing
// with the number of installations on the host.
const jdkMaxRecordedAttempts = 8

// resolveHostJDK selects a complete, compatible host JDK for the effective
// environment of this run. req carries the requested version/compatibility
// line and the entry (java or javac) the command must launch; env carries
// the environment additions already composed for this run; dirCandidates
// are the java executables the run's frozen development-tool directories
// offer, in the snapshot's precedence order.
func resolveHostJDK(ctx context.Context, dirCandidates []string, probeBin string, req *toolRequirement, env []string) (*resolvedTool, error) {
	var selected *resolvedTool
	var attempts []string
	record := func(format string, args ...any) {
		if len(attempts) < jdkMaxRecordedAttempts {
			attempts = append(attempts, fmt.Sprintf(format, args...))
			return
		}
		if len(attempts) == jdkMaxRecordedAttempts {
			attempts = append(attempts, "further host JDK attempts omitted")
		}
	}

	// try probes one candidate JDK home. javaPath is the java executable
	// the candidate offers; origin names the candidate for the recorded
	// evidence. Every probe runs with the candidate's JAVA_HOME and bin
	// directory applied over the run's effective environment, so the probe
	// verifies the exact environment the task will launch under.
	try := func(javaPath, origin string) {
		if selected != nil {
			return
		}
		real := javaPath
		if r, err := filepath.EvalSymlinks(javaPath); err == nil {
			real = r
		}
		if jdkSystemLauncherPath(real) {
			record("host probe %s: %s is the macOS system Java launcher, not a real JDK installation", javaPath, real)
			return
		}
		home := jdkHomeFromBinary(real)
		if home == "" {
			record("host probe %s: %s does not name a JDK installation home", origin, real)
			return
		}
		binDir := filepath.Join(home, "bin")
		javaEntry := filepath.Join(binDir, "java"+exeSuffix())
		probeEnv := jdkEffectiveProbeEnv(env, home, binDir)
		javaVersion := toolchainProbeVersionEnv(ctx, javaEntry, "java", toolenv.JDK, probeEnv)
		if javaVersion == "" {
			record("host probe %s: java did not report a usable version under the effective environment", origin)
			return
		}
		if !hostToolCompatible(toolenv.JDK, javaVersion, req.request) || !versionRangesAccept(req.ranges, javaVersion) {
			record("host probe %s: java version %s does not satisfy the requested %s", origin, javaVersion, req.request)
			return
		}
		javacEntry := filepath.Join(binDir, "javac"+exeSuffix())
		javacVersion := toolchainProbeVersionEnv(ctx, javacEntry, "javac", toolenv.JDK, probeEnv)
		if javacVersion == "" {
			record("host probe %s: javac is missing or did not report a version; only a complete JDK with a working compiler satisfies compilation", origin)
			return
		}
		entry := javaEntry
		if req.entry != "java" {
			entry = javacEntry
		}
		selected = &resolvedTool{
			tool:     toolenv.JDK,
			binDir:   binDir,
			entry:    entry,
			javaHome: home,
			actual:   javaVersion,
		}
	}

	// Candidate order: the run's configured development-tool directories
	// first (#1198 wave 2: the console's pushed entries in pushed order, then
	// the Runner's local declarations, in configured order), then the
	// PATH-selected java, then the platform's discovered real installations,
	// each only once per real home.
	for _, dirJava := range dirCandidates {
		if selected != nil {
			break
		}
		try(dirJava, dirJava)
	}
	if host, err := exec.LookPath(probeBin); err == nil {
		if abs, absErr := filepath.Abs(host); absErr == nil {
			host = abs
		}
		try(host, host)
	}
	for _, h := range jdkHostHomes() {
		if selected != nil {
			break
		}
		origin := h.Path
		if h.Path != h.Real {
			origin = fmt.Sprintf("%s (resolves to %s)", h.Path, h.Real)
		}
		try(filepath.Join(h.Real, "bin", "java"+exeSuffix()), origin)
	}

	if selected == nil {
		if len(attempts) == 0 {
			return nil, fmt.Errorf("no usable host %s: no host JDK installation was found", probeBin)
		}
		return nil, fmt.Errorf("no usable host %s: %s", probeBin, strings.Join(attempts, "; "))
	}
	return selected, nil
}

// jdkEffectiveProbeEnv composes the probe environment the launch will
// effectively run under: the run's composed additions over the ambient
// environment (so ambient JAVA_HOME can never reach the probe), then the
// candidate's own JAVA_HOME and a PATH that leads with the candidate's bin
// directory.
func jdkEffectiveProbeEnv(env []string, home, binDir string) []string {
	eff := overrideEnv(os.Environ(), env)
	path := toolEnvPath(eff)
	// overrideEnv only drops; the candidate's own keys are appended with
	// exactly-one semantics afterwards.
	return append(overrideEnv(eff, []string{
		"JAVA_HOME=" + home,
		"PATH=" + toolchainPath(binDir, path),
	}), "JAVA_HOME="+home, "PATH="+toolchainPath(binDir, path))
}
