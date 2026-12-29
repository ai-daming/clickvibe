package team

// Typed preservation of a pre-start missing-tool fact through the formal
// check phase, and the no-model merge queue's production of the shared
// EnvMissing report (Issue #1025 wave 2, Runner side).
//
// The checks phase has always stringified a pre-start
// *execprep.MissingError into its failure line; the archived record, the
// run log and every text-reading caller keep exactly that line. The typed
// fact now rides alongside in a checkMissingError so the queue verifier can
// prove the gap instead of inferring it from a non-ready status.
//
// The producer is conservative by construction. Only a typed gap that
// deterministically means the requested tool is currently absent — after
// the shared preparation already ran its host probe, cache resolution and
// acquisition attempt — becomes an EnvMissing, and only when the run's own
// synthesized commit is still checked out clean: a cancellation, a started
// script's exit, an unproved refusal, or a dirty or moved checkout keeps
// the ordinary failure path unchanged. Nothing here exempts a result; the
// Server still settles the report under its own lease, queue-head and
// re-verification rules.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/execprep"
	protocol "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// checkMissingError preserves the typed pre-start *execprep.MissingError of
// one configured formal check through the checks phase's failure return.
// Error is exactly the failure line the phase always logged — description,
// location and the missing error's own bounded, redacted single line — so
// the archive, the run log and every caller that reads only text are
// unchanged; index and argv identify the exact configured check for the
// queue report.
type checkMissingError struct {
	missing *execprep.MissingError
	failure string
	index   int
	argv    []string
}

func (e *checkMissingError) Error() string { return e.failure }
func (e *checkMissingError) Unwrap() error { return e.missing }

// queueEnvMissingResult turns one proved pre-start missing-tool fact at a
// formal check of the synthesized commit into the queue's wait result
// carrying protocol.EnvMissing. Every guard is conservative; on any doubt
// the caller keeps its original failure and this returns false:
//
//   - the run context must still be live (a cancellation is an
//     interruption, never an environment fact);
//   - the typed gap must deterministically mean the tool is currently
//     absent (CurrentlyMissingTool) — spec contradictions, sandbox
//     boundary refusals, acquisition/validation failures and npm
//     constraints stay generic;
//   - the checkout must still be exactly this run's synthesized commit and
//     clean — a dirty or moved checkout is never exempted;
//   - the assembled report must pass the wire's own Valid rule, so an
//     unproved shape can never earn the disposition.
func (t *team) queueEnvMissingResult(ctx context.Context, wt string, job protocol.Job, synth string, cm *checkMissingError) (protocol.Result, bool) {
	if ctx.Err() != nil || !cm.missing.CurrentlyMissingTool() {
		return protocol.Result{}, false
	}
	// The report describes this run's own synthesis: the checkout must
	// still be exactly that commit and clean.
	if err := t.verifyCandidate(wt, synth); err != nil {
		return protocol.Result{}, false
	}
	tree, err := privateGit(ctx, wt, "", "rev-parse", synth+"^{tree}")
	if err != nil {
		return protocol.Result{}, false
	}
	m := &protocol.EnvMissing{
		Base:          job.Base,
		Head:          job.Head,
		CandidateBase: job.Queue.CandidateBase,
		Synth:         synth,
		SynthTree:     strings.TrimSpace(tree),
		CheckIndex:    cm.index,
		ArgvDigest:    protocol.EnvMissingArgvDigest(cm.argv),
		Tool:          string(cm.missing.Tool),
		Version:       cm.missing.Version,
		Stage:         cm.missing.Stage,
		Cause:         oneLine(redactSecrets(cm.missing.Error())),
		Platform:      protocol.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
		// Positive unconfigured proof: only the real typed cache-unconfigured
		// failure (CurrentlyMissingTool guarantees the internal marker at the
		// cache stage). Never inferred from an omitted config or any other
		// stage.
		CacheUnconfigured: cm.missing.Stage == protocol.EnvStageCache,
	}
	if !m.Valid() {
		return protocol.Result{}, false
	}
	cause := oneLine(cm.missing.Error())
	res := protocol.Result{
		Status: "wait",
		Summary: protocol.ExecutionDiagnosticSummary(
			"合并队列重验等待环境恢复：check "+fmt.Sprint(cm.index)+" "+cause, 200),
		Review:     job.Queue.Review,
		EnvMissing: m,
		Evidence: "merge queue re-verification paused before check " + fmt.Sprint(cm.index) +
			" could start (" + cm.missing.Stage + " stage): " + cause +
			"\nsynthesized " + short(synth) + " from candidate " + short(job.Head),
	}
	return res, true
}

// taskEnvMissingResult is the ordinary claim's counterpart of
// queueEnvMissingResult (#1024): a formal project check on a normal team
// run was interrupted by a typed, proved missing-tool fact, and the run's
// lease carries the same wait result with a task-scoped EnvMissing. The
// guards mirror the queue producer, plus the settlement-side binding the
// Server asked for:
//
//   - the parent context must still be live (a cancellation is an
//     interruption, never an environment fact);
//   - the typed gap must deterministically mean the tool is currently
//     absent — and the cache stage is never carried on the task scope:
//     its positive proof belongs to the queue's cache-unconfigured
//     binding, so an ordinary run's cache refusal keeps the ordinary
//     failure path and the model backoff;
//   - Head travels only as the confirmed progress head: the current HEAD,
//     accepted only when the worktree is still clean and pinned to it.
//     A dirty or moved worktree means saved progress cannot be confirmed,
//     so Head stays empty and the report never claims a lossless
//     recovery — the evidence line says so, and the local scene keeps
//     everything it had.
func (t *team) taskEnvMissingResult(parent context.Context, cm *checkMissingError) (protocol.Result, bool) {
	if parent.Err() != nil || t.job.Queue != nil || !cm.missing.CurrentlyMissingTool() {
		return protocol.Result{}, false
	}
	if cm.missing.Stage == protocol.EnvStageCache {
		// Settlement bound: the task scope carries no cache report; its
		// positive unconfigured proof exists only on the queue scope.
		return protocol.Result{}, false
	}
	confirmed := ""
	if head, err := revParse(parent, t.repo, "HEAD"); err == nil {
		head = strings.TrimSpace(head)
		if protocol.GitOID(head) && t.verifyCandidate(t.repo, head) == nil {
			confirmed = head
		}
	}
	m := &protocol.EnvMissing{
		Scope:      protocol.EnvScopeTask,
		Base:       t.job.Base,
		Head:       confirmed,
		CheckIndex: cm.index,
		ArgvDigest: protocol.EnvMissingArgvDigest(cm.argv),
		Tool:       string(cm.missing.Tool),
		Version:    cm.missing.Version,
		Stage:      cm.missing.Stage,
		Cause:      oneLine(redactSecrets(cm.missing.Error())),
		Platform:   protocol.RunnerPlatform{GOOS: runtime.GOOS, GOARCH: runtime.GOARCH},
	}
	if !m.Valid() {
		return protocol.Result{}, false
	}
	cause := oneLine(cm.missing.Error())
	handoff := "progress not confirmed; unsaved work remains on this Runner"
	if confirmed != "" {
		handoff = "progress confirmed at " + short(confirmed)
	}
	res := protocol.Result{
		Status: "wait",
		Summary: protocol.ExecutionDiagnosticSummary(
			"等待环境恢复：check "+fmt.Sprint(cm.index)+" "+cause, 200),
		EnvMissing: m,
		Evidence: "task paused before check " + fmt.Sprint(cm.index) +
			" could start (" + cm.missing.Stage + " stage): " + cause +
			"\n" + handoff,
	}
	return res, true
}

// errorsAsCheckMissing unwraps a checks-phase failure into its typed
// pre-start missing-tool fact, when the phase recorded one.
func errorsAsCheckMissing(err error) (*checkMissingError, bool) {
	var cm *checkMissingError
	if errors.As(err, &cm) {
		return cm, true
	}
	return nil, false
}
