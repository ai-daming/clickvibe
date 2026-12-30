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
	if err := t.verifyCandidate(ctx, wt, synth); err != nil {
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

// taskEnvMissingApplies decides, before the run's bounded progress save
// finalizes, whether a checks-phase failure is a proved pre-start
// missing-tool fact that the ordinary claim may report as a task-scoped
// environment wait. The guards are the conservative set; on any doubt the
// caller keeps its original failure path:
//
//   - the parent context must still be live (a cancellation is an
//     interruption, never an environment fact);
//   - the typed gap must deterministically mean the tool is currently
//     absent — and the cache stage is never carried on the task scope:
//     its positive proof belongs to the queue's cache-unconfigured
//     binding, so an ordinary run's cache refusal keeps the ordinary
//     failure path and the model backoff.
//
// The head decision is deliberately not made here: it needs the
// finalized progress save (see taskEnvMissingResult), which only runs
// after this check, before cleanup.
func (t *team) taskEnvMissingApplies(parent context.Context, cm *checkMissingError) bool {
	if parent.Err() != nil || t.job.Queue != nil || !cm.missing.CurrentlyMissingTool() {
		return false
	}
	return cm.missing.Stage != protocol.EnvStageCache
}

// taskEnvMissingResult is the ordinary claim's counterpart of
// queueEnvMissingResult (#1024): a formal project check on a normal team
// run was interrupted by a typed, proved missing-tool fact, and the run's
// lease carries the same wait result with a task-scoped EnvMissing. It is
// called only after the run's bounded progress save has finalized, so the
// handoff head is decided by the Server's own confirmation, never by a
// local worktree fact. The typed rule a mid-run report follows is
// deliberately two-valued:
//
//   - Head non-empty ⇔ confirmed handoff: the head is exactly the
//     candidate the Server's compare-and-swap confirmed (receipt, or a
//     receipt reconciled by read-back), or — when this run requested no
//     new snapshot — the lease's own head, and only while the worktree is
//     still clean and pinned to it, so the confirmed candidate provably
//     covers every pending result of this run;
//   - Head empty on a mid-run report ⇔ unconfirmed handoff: a receipt
//     that never came back (re-read and re-sent once, still unconfirmed)
//     confirms nothing. The caller preserves the actual local scene for
//     the Node's handoff chain, and the report claims no automatic
//     recovery — the preserved scene is queryable evidence and the
//     existing reset/handoff path is the human way in.
//
// A dirty worktree, an unsaved worker change, or anything else that lets
// a confirmed candidate collide with pending work keeps the head empty.
func (t *team) taskEnvMissingResult(parent context.Context, cm *checkMissingError) (protocol.Result, bool) {
	if !t.taskEnvMissingApplies(parent, cm) {
		return protocol.Result{}, false
	}
	head, confirmed := t.reconcileProgressHandoff()
	if confirmed && head == t.job.Head && t.progress != nil {
		// The lease head only covers the run when nothing new was requested
		// and the worktree still sits exactly on it, clean.
		if err := t.verifyCandidate(parent, t.repo, head); err != nil {
			head, confirmed = "", false
		}
	}
	m := &protocol.EnvMissing{
		Scope:      protocol.EnvScopeTask,
		Base:       t.job.Base,
		Head:       head,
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
	handoff := "progress not confirmed after reconciliation; unsaved work remains on this Runner, its local scene is preserved for query, and recovery is manual through the existing reset/handoff path — no automatic resume is claimed"
	switch {
	case confirmed && head != "":
		handoff = "progress confirmed by the server at " + short(head)
	case confirmed:
		handoff = "the lease carried no code head; nothing to hand off"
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
