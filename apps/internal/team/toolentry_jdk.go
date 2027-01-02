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
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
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

var discoverHostJDKHomes = jdkHostHomes

// resolveHostJDK selects a complete, compatible host JDK for the effective
// environment of this run. req carries the requested version/compatibility
// line and the entry (java or javac) the command must launch; env carries
// the environment additions already composed for this run; dirCandidates
// are the java executables the run's frozen development-tool directories
// offer, in the snapshot's precedence order. attempts records every
// candidate's failing phase and bounded cause for the fallback error.
func resolveHostJDK(ctx context.Context, dirCandidates []string, probeBin string, req *toolRequirement, env []string, wt, tmp string, extraWritable []string, attempts *candidateAttempts) (*resolvedTool, error) {
	var selected *resolvedTool

	// try probes one candidate JDK home. javaPath is the java executable
	// the candidate offers; origin names the candidate for the recorded
	// evidence. Every probe runs with the candidate's JAVA_HOME and bin
	// directory applied over the run's effective environment, inside the
	// real sandbox launch the task will use, with exactly the read grants
	// the selection travels with (the resolved JDK home): a launcher that
	// would re-execute itself, a JRE-only installation or a JVM that
	// cannot load under the actual boundary fails here, inside the bounded
	// probe, instead of spinning inside the task.
	try := func(javaPath, origin string) {
		if selected != nil {
			return
		}
		real := javaPath
		if r, err := filepath.EvalSymlinks(javaPath); err == nil {
			real = r
		}
		if jdkSystemLauncherPath(real) {
			attempts.record("host probe %s: %s is the macOS system Java launcher, not a real JDK installation", javaPath, real)
			return
		}
		home := jdkHomeFromBinary(real)
		if home == "" {
			attempts.record("host probe %s: %s does not name a JDK installation home", origin, real)
			return
		}
		binDir := filepath.Dir(real)
		javacEntry := filepath.Join(binDir, "javac"+exeSuffix())
		realJavac, javacErr := filepath.EvalSymlinks(javacEntry)
		if javacErr == nil && (jdkSystemLauncherPath(realJavac) || filepath.Dir(realJavac) != binDir) {
			attempts.record("host probe %s: javac at %s resolves outside the selected JDK bin directory", origin, javacEntry)
			return
		}
		javaEntry := real
		probeEnv := jdkEffectiveProbeEnv(env, home, binDir)
		// The probe's read grants are exactly the selection's: the resolved
		// JDK home (the JVM loads lib/modules and libjvm from its own home).
		sel := execprep.Selection{Tool: toolenv.JDK, Entry: javaEntry, Version: req.request, Source: execprep.SourceHost}
		javaVersion, phase, cause := toolchainProbeSandbox(ctx, []string{javaEntry, "-version"}, parseJDKProbe, probeEnv, env, wt, tmp, extraWritable, []execprep.Selection{sel})
		if cause != "" {
			attempts.record("host probe %s: java %s: %s", origin, phase, cause)
			return
		}
		if javaVersion == "" {
			attempts.record("host probe %s: java did not report a usable version under the effective environment", origin)
			return
		}
		if !hostToolCompatible(toolenv.JDK, javaVersion, req.request) || !versionRangesAccept(req.ranges, javaVersion) {
			attempts.record("host probe %s: java version %s does not satisfy the requested %s", origin, javaVersion, req.request)
			return
		}
		if javacErr != nil {
			attempts.record("host probe %s: javac is missing or did not report a version; only a complete JDK with a working compiler satisfies compilation", origin)
			return
		}
		// The dual probe verifies javac from the same JDK home against the
		// project requirement too: a compiler that is missing, incompatible
		// with the requested line or unable to run under the actual boundary
		// never satisfies compilation.
		javacVersion, javacPhase, javacCause := toolchainProbeSandbox(ctx, []string{javacEntry, "-version"}, parseJDKProbe, probeEnv, env, wt, tmp, extraWritable, []execprep.Selection{sel})
		if javacCause != "" {
			attempts.record("host probe %s: javac %s: %s", origin, javacPhase, javacCause)
			return
		}
		if javacVersion == "" {
			attempts.record("host probe %s: javac is missing or did not report a version; only a complete JDK with a working compiler satisfies compilation", origin)
			return
		}
		if javacVersion != javaVersion || !hostToolCompatible(toolenv.JDK, javacVersion, req.request) || !versionRangesAccept(req.ranges, javacVersion) {
			attempts.record("host probe %s: javac version %s does not match java %s of the same JDK or the requested %s", origin, javacVersion, javaVersion, req.request)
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
	for _, host := range toolchainHostCandidates(nil, probeBin, wt, env) {
		try(host, host)
	}
	for _, h := range discoverHostJDKHomes() {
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
		if len(attempts.attempts) == 0 {
			return nil, fmt.Errorf("no usable host %s: no host JDK installation was found", probeBin)
		}
		return nil, fmt.Errorf("no usable host %s: %s", probeBin, attempts.join())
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
