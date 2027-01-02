package team

import (
	"context"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// verifyHostCandidate is the execprep.VerifyHost seam: one accepted host
// managed-family candidate is verified inside the real sandbox launch with
// exactly the read grants the selection travels with (the exact entry
// file), through the same probe composition every other candidate flow
// uses. phase/cause follow the shared probe's recording.
func verifyHostCandidate(ctx context.Context, tool toolenv.Tool, entry, bin string, env, baseEnv []string, wt, tmp string, extraWritable []string) (version, phase, cause string) {
	sel := execprep.Selection{Tool: tool, Entry: entry, Source: execprep.SourceHost}
	probeEnv := toolchainProbeEnv(env)
	if dir := nodeLauncherBinDir(sel); dir != "" {
		pathEntry := "PATH=" + toolchainPath(dir, toolEnvPath(env))
		probeEnv = append(overrideEnv(probeEnv, []string{pathEntry}), pathEntry)
	}
	return probeToolEntry(ctx, tool, entry, probeEnv, baseEnv, wt, tmp, extraWritable, []execprep.Selection{sel})
}

func probeToolEntry(ctx context.Context, tool toolenv.Tool, entry string, probeEnv, baseEnv []string, wt, tmp string, extraWritable []string, sels []execprep.Selection) (string, string, string) {
	if tool == toolenv.Go {
		probeEnv = localGoProbeEnv(probeEnv)
	}
	argv := append([]string{entry}, probeEntryArgv(tool, entry)...)
	return toolchainProbeSandbox(ctx, argv, func(text string) string { return parseProbeVersion(tool, text) }, probeEnv, baseEnv, wt, tmp, extraWritable, sels)
}

// toolchainHostCandidateSeams are the shared candidate strategy's two
// seams onto the shared execprep preparation: the one ordered candidate
// enumeration and the one real-boundary verification every managed Go/Node
// selection — a formal check, a member command, a model launch or a
// wrapper's proven extra family — goes through.
func toolchainHostCandidateSeams(dirs, env []string, wt, tmp string, extraWritable []string) (func(string) []string, func(context.Context, toolenv.Tool, string, string) (string, string, string)) {
	candidates := func(bin string) []string {
		return toolchainHostCandidates(dirs, bin, wt, env)
	}
	verify := func(ctx context.Context, tool toolenv.Tool, entry, bin string) (string, string, string) {
		return verifyHostCandidate(ctx, tool, entry, bin, env, env, wt, tmp, extraWritable)
	}
	return candidates, verify
}
