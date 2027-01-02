package team

// Sandboxed verification of one host toolchain candidate (#1198). A host
// selection is accepted only after the exact launch the task will use has
// proven the candidate inside the real platform sandbox: the same
// sandboxCommandReadOnly boundary the command itself launches through, the
// run's own writable set, and precisely the read grants the selection
// travels with (the selected entry file, or the resolved JDK home for a
// host JDK, or a managed companion release such as pnpm's Node runtime).
// A probe that fails inside the sandbox records the phase and bounded
// cause and the next candidate decides, so a binary that works with a
// plain host exec but cannot load or run under the actual boundary never
// reaches a task.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// toolchainProbeSandbox is the entry the candidate flows call. It is a
// variable only so non-boundary unit fixtures can substitute the direct
// host probe (they document that substitution at their use sites);
// production always verifies through the real sandbox launch below.
var toolchainProbeSandbox = probeCandidateUnderSandbox

// probeCandidateUnderSandbox launches one candidate's version argv inside
// the real sandbox boundary and returns its parsed version. probeEnv is
// the complete environment the probe receives (the same composition the
// launch will effectively run under); baseEnv is the environment already
// composed for this run, whose writable set the probe reuses; sels are the
// selections whose read grants the launch itself will carry. On failure
// the returned phase names the stage ("sandbox build" before the boundary
// exists, "sandbox launch" once it does) and the bounded cause; an empty
// cause means success.
func probeCandidateUnderSandbox(ctx context.Context, argv []string, parse func(string) string, probeEnv, baseEnv []string, wt, tmp string, extraWritable []string, sels []execprep.Selection) (version, phase, cause string) {
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	writable := toolchainEnvWritable(baseEnv, nil, tmp, extraWritable)
	probeCtx := withToolReadGrants(pctx, sels)
	cmd, waitStarted, err := sandboxCommandReadOnly(probeCtx, argv, wt, writable, probeEnv, false, false, false)
	if err != nil {
		return "", "sandbox build", oneLine(redactSecrets(err.Error()))
	}
	// The sandbox prefix execs the command in place, so Start already
	// proves the inner start; waitStarted is a no-op and only the wait
	// collects output.
	setProbeProcessGroup(cmd)
	// Bounded process-group cleanup (#1198): when the deadline fires, the
	// whole probe process group is killed, so a launcher that kept
	// re-executing itself or any child it spawned cannot outlive the probe.
	cmd.Cancel = func() error {
		killProbeGroup(cmd)
		return nil
	}
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = waitStarted()
		return "", "sandbox launch", oneLine(redactSecrets(probeWaitCause(err, out)))
	}
	return parse(string(out)), "", ""
}

// probeWaitCause renders a bounded, single-line probe failure cause that
// keeps the trailing output when the exit status alone carries nothing.
func probeWaitCause(err error, out []byte) string {
	cause := err.Error()
	if text := strings.TrimSpace(string(out)); text != "" {
		lines := strings.Split(text, "\n")
		tail := lines[len(lines)-1]
		if len(tail) > 200 {
			tail = tail[:200]
		}
		cause = cause + ": " + tail
	}
	return cause
}

// parseProbeVersion parses one probe's combined output with the same rule
// the direct host probe applies, so both flows report one version shape.
func parseProbeVersion(tool toolenv.Tool, text string) string {
	text = strings.TrimSpace(text)
	switch tool {
	case toolenv.JDK:
		return parseJDKVersion(text)
	case toolenv.Pnpm:
		if i := strings.IndexAny(text, "\r\n"); i >= 0 {
			text = text[:i]
		}
		return strings.TrimSpace(text)
	}
	return toolEnvNormalized(tool, text)
}

// probeVersionArg returns the version argv of one managed family, matching
// the direct probe's argv so the sandboxed probe verifies the same fact.
func probeVersionArg(tool toolenv.Tool) string {
	switch tool {
	case toolenv.Node, toolenv.Python, toolenv.Pnpm:
		return "--version"
	case toolenv.JDK:
		return "-version"
	}
	return "version"
}

// probeEntryArgv returns the version argv one selected entry proves
// itself with: the family's own probe argv, except an entry the family
// argv does not fit (gofmt has no version flag and exits cleanly without
// arguments), so the exact file that will launch is the file that is
// verified.
func probeEntryArgv(tool toolenv.Tool, entry string) []string {
	if commandBase(entry) == "gofmt" {
		return nil
	}
	return []string{probeVersionArg(tool)}
}

// parseJDKProbe parses a java/javac probe's output.
func parseJDKProbe(text string) string { return parseProbeVersion(toolenv.JDK, text) }

// candidateAttempts is the bounded recorded-cause list of one candidate
// flow: the failure text stays a bounded, single-line diagnostic that
// names the phases that failed and counts any further attempts instead of
// growing with the number of candidates.
type candidateAttempts struct {
	attempts []string
}

const maxRecordedCandidateAttempts = 8

// record appends one bounded cause, collapsing further attempts once the
// cap is reached.
func (a *candidateAttempts) record(format string, args ...any) {
	if len(a.attempts) < maxRecordedCandidateAttempts {
		a.attempts = append(a.attempts, fmt.Sprintf(format, args...))
		return
	}
	if len(a.attempts) == maxRecordedCandidateAttempts {
		a.attempts = append(a.attempts, "further host candidate attempts omitted")
	}
}

func (a *candidateAttempts) join() string {
	return strings.Join(a.attempts, "; ")
}
