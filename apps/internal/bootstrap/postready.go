// Shared contracts for the post-ready phases of the standalone
// initialization entry (Issue #1028): after the pre-ready run is verified
// ready (Issues #1023, #1026) and before the entry's startup commands take
// over, the first repository is imported and the selected services are
// brought up and handed to the console.
//
// The skeleton owns only the shared request/result shapes, the canonical
// stage order and the sequencing invariants. It deliberately excludes the
// implementations: repository selection/preview/validation/persistence and
// service startup/ownership/console behavior belong to the downstream
// Issues that fill the import and launch hooks (import.go, launch.go).
//
// Sharing rules. A phase receives the run's bootstrap Context and the
// verified pre-ready results, plus the derived configuration paths; it never
// receives or copies credentials, tokens or durable records beyond what the
// bootstrap Context already carries. Everything a hook learns is either
// derived from disk live or returned in its StepResult; nothing is written
// to the choice record.
//
// Current behavior. The shipped composition (EntryPostReadyHooks) registers
// no hooks yet, so a wired run reports every stage StatusNotImplemented and
// the entry behaves exactly as before the phases existed. When downstream
// implementations are supplied they are added to that same composition and
// take effect by default; there is no runtime switch.
package bootstrap

import (
	"context"
	"path/filepath"
)

// PostReadyContext is the shared input for both post-ready phases: the
// bootstrap run context (root, bin dir, durable choices), the verified
// pre-ready results of this run, and the service configuration paths
// derived from the root. Only paths are shared; file contents, credentials
// and persistent records are read by the hooks that need them, live.
type PostReadyContext struct {
	Bootstrap *Context
	Results   []CheckResult
}

// NewPostReadyContext derives the post-ready context from one completed
// pre-ready run.
func NewPostReadyContext(c *Context, results []CheckResult) *PostReadyContext {
	return &PostReadyContext{Bootstrap: c, Results: results}
}

// ServerConfigPath is the server.json path derived from the confirmed root.
func (p *PostReadyContext) ServerConfigPath() string {
	return filepath.Join(filepath.Clean(p.Bootstrap.Root), "server.json")
}

// RunnerConfigPath is the runner.json path derived from the confirmed root.
func (p *PostReadyContext) RunnerConfigPath() string {
	return filepath.Join(filepath.Clean(p.Bootstrap.Root), "runner.json")
}

// IntakeConfigPath is the intake.json path derived from the confirmed root.
// It is meaningful only when the choices selected the Intake service.
func (p *PostReadyContext) IntakeConfigPath() string {
	return filepath.Join(filepath.Clean(p.Bootstrap.Root), "intake.json")
}

// ImportStage is one step of the first-repository import sequence.
type ImportStage string

// Import stages in canonical order.
const (
	// ImportInspect re-reads the current facts before anything is written:
	// an existing Server instance, an earlier import of the same repository
	// and the current server.json. A repeated or interrupted run recognizes
	// what is already there instead of importing again.
	ImportInspect ImportStage = "inspect"
	// ImportPreview derives, from the actual repository entry, the preview
	// the customer confirms: target branch, adoption labels, history scope
	// and the check suggestions carried over from the environment check.
	ImportPreview ImportStage = "preview"
	// ImportConfirm records that the customer explicitly confirmed the
	// previewed scope. No adoption happens without it.
	ImportConfirm ImportStage = "confirm"
	// ImportRegister registers the confirmed project (idempotently, under
	// the project single-writer rule) in server.json.
	ImportRegister ImportStage = "register"
)

// OrderedImportStages is the single authoritative import order.
var OrderedImportStages = []ImportStage{
	ImportInspect, ImportPreview, ImportConfirm, ImportRegister,
}

// LaunchStage is one step of the service lifecycle and console handoff.
type LaunchStage string

// Launch stages in canonical order.
const (
	// LaunchLifecycle starts or recognizes the selected services and
	// verifies they hold the roles the configuration assigns (no second
	// writer for the same project repository).
	LaunchLifecycle LaunchStage = "lifecycle"
	// LaunchHandoff connects the running services to the console entry and
	// reports the session limits (for example Windows logon-session
	// restrictions) so the customer knows what keeps running.
	LaunchHandoff LaunchStage = "handoff"
)

// OrderedLaunchStages is the single authoritative launch order.
var OrderedLaunchStages = []LaunchStage{LaunchLifecycle, LaunchHandoff}

// StepResult is the shared outcome of one stage of either phase. Status
// reuses the component check statuses: StatusReady means the stage's facts
// are verified usable now, StatusNotImplemented means no hook is registered
// in this build (readiness unknown, never ready), StatusMissing or
// StatusFailed means the customer must act (RecoveryHint names the action).
type StepResult struct {
	Stage string `json:"stage"`
	// Phase is "import" or "launch"; it disambiguates stages that share an
	// identifier space across the two compositions.
	Phase        string `json:"phase"`
	Status       Status `json:"status"`
	Detail       string `json:"detail,omitempty"`
	RecoveryHint string `json:"recovery_hint,omitempty"`
	// Project is set by the import phase once a project is usable (already
	// recognized or newly registered); the launch phase receives it.
	Project string `json:"project,omitempty"`
	// ConsoleURL is set by the handoff stage once the console entry is
	// verified reachable.
	ConsoleURL string `json:"console_url,omitempty"`
}

// ImportRequest is one import hook invocation.
type ImportRequest struct {
	Stage   ImportStage
	Context *PostReadyContext
	// Repository is the customer-entered repository location (local path or
	// URL). Selecting it is the entry UI's job, not a hook's.
	Repository string
	// Confirmed is the customer's explicit confirmation of the previewed
	// scope. The sequence refuses to run ImportRegister without it, even
	// when a register hook is registered.
	Confirmed bool
}

// LaunchRequest is one launch hook invocation.
type LaunchRequest struct {
	Stage   LaunchStage
	Context *PostReadyContext
	// Project is the usable project the import phase produced.
	Project string
}

// ImportHook performs one import stage. Implementations must be idempotent
// and resumable: an interrupted run re-derives its facts from disk and never
// creates a second database, a second writer or a wider adoption scope.
type ImportHook func(ctx context.Context, req ImportRequest) StepResult

// LaunchHook performs one launch stage. Implementations must recognize an
// already running or existing instance instead of starting a second one.
type LaunchHook func(ctx context.Context, req LaunchRequest) StepResult

// ImportHooks maps import stages to their hooks. A stage without an entry is
// reported StatusNotImplemented and never as ready.
type ImportHooks map[ImportStage]ImportHook

// LaunchHooks maps launch stages to their hooks.
type LaunchHooks map[LaunchStage]LaunchHook

// RunPostReady executes the post-ready sequence: the import stages in order,
// then — only when the import produced a usable project — the launch stages
// in order. Invariants the sequence itself enforces:
//
//   - stages run strictly in OrderedImportStages / OrderedLaunchStages order;
//   - the sequence stops at the first stage that is not StatusReady;
//   - ImportRegister never runs unless req.Confirmed is true, whatever the
//     hooks claim;
//   - the launch phase never runs unless the import phase ended ready with a
//     usable project;
//   - a stage with no registered hook is reported StatusNotImplemented.
//
// The result list preserves the canonical order with the phase each step
// belongs to, so the entry can render one report for the whole post-ready
// run. An empty or partially filled composition is a normal state of this
// skeleton: it reports what is not implemented instead of pretending ready.
func RunPostReady(ctx context.Context, pctx *PostReadyContext, req ImportRequest, imports ImportHooks, launches LaunchHooks) []StepResult {
	out := make([]StepResult, 0, len(OrderedImportStages)+len(OrderedLaunchStages))
	var project string
	for _, stage := range OrderedImportStages {
		if ctx.Err() != nil {
			out = append(out, StepResult{Stage: string(stage), Phase: "import", Status: StatusFailed,
				Detail:       "run was interrupted before " + string(stage),
				RecoveryHint: "re-run this entry; completed stages are re-derived from disk and skipped"})
			break
		}
		hook := imports[stage]
		if hook == nil {
			out = append(out, StepResult{Stage: string(stage), Phase: "import", Status: StatusNotImplemented,
				Detail:       "no hook for this import stage is implemented in this build; readiness is unknown",
				RecoveryHint: "re-run with a build that includes this stage"})
			break
		}
		req.Stage = stage
		if stage == ImportRegister && !req.Confirmed {
			out = append(out, StepResult{Stage: string(stage), Phase: "import", Status: StatusMissing,
				Detail:       "the customer has not confirmed the previewed adoption scope",
				RecoveryHint: "confirm the previewed branch, labels, history scope and checks to adopt the project"})
			break
		}
		res := hook(ctx, req)
		res.Stage = string(stage)
		res.Phase = "import"
		out = append(out, res)
		if res.Status != StatusReady {
			break
		}
		if res.Project != "" {
			project = res.Project
		}
	}
	if project == "" {
		return out
	}
	for _, stage := range OrderedLaunchStages {
		if ctx.Err() != nil {
			out = append(out, StepResult{Stage: string(stage), Phase: "launch", Status: StatusFailed,
				Detail:       "run was interrupted before " + string(stage),
				RecoveryHint: "re-run this entry; running services are recognized, not started twice"})
			break
		}
		hook := launches[stage]
		if hook == nil {
			out = append(out, StepResult{Stage: string(stage), Phase: "launch", Status: StatusNotImplemented,
				Detail:       "no hook for this launch stage is implemented in this build; readiness is unknown",
				RecoveryHint: "re-run with a build that includes this stage"})
			break
		}
		res := hook(ctx, LaunchRequest{Stage: stage, Context: pctx, Project: project})
		res.Stage = string(stage)
		res.Phase = "launch"
		out = append(out, res)
		if res.Status != StatusReady {
			break
		}
	}
	return out
}

// EntryPostReadyHooks is the shipped post-ready composition: the single
// registration point downstream implementations plug into. It registers no
// hooks yet, so a build with only this skeleton reports every post-ready
// stage StatusNotImplemented and the entry keeps its pre-skeleton behavior.
// When an implementation is supplied it is added here and takes effect by
// default — never behind a flag or a configuration switch.
func EntryPostReadyHooks() (ImportHooks, LaunchHooks) {
	return ImportHooks{}, LaunchHooks{}
}
