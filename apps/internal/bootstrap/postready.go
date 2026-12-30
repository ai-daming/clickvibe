// Shared contracts for the post-ready phases of the standalone
// initialization entry (Issue #1028): after the pre-ready run is verified
// ready (Issues #1023, #1026) and authorized, the first repository is
// imported with the customer's explicit confirmation and the selected
// services are brought up and handed to the console.
//
// Ownership. This file owns only the shared request/result shapes and the
// interactive wiring rules. The implementations live with their owners:
// project-import owns importEntry (import.go: repository validation, the
// customer-confirmed preview, idempotent registration in server.json);
// service-launch owns launchEntry (launch.go: service lifecycle, single-writer
// recognition, console handoff with session limits). The interactive flow
// (postready_flow.go) calls these two entries and nothing else; there is no
// generic stage registry — with exactly two callers the sequencing invariants
// live directly in the wiring, each guarded by its own test.
//
// Sharing rules. An entry receives the run's bootstrap Context and the
// verified pre-ready results plus the derived configuration paths, and the
// flow terminal for its own prompts. It never receives or copies credentials,
// tokens or durable records beyond what the bootstrap Context already
// carries. Everything an entry learns is either derived from disk live or
// returned in its StepResult; nothing is written to the choice record.
//
// Invariants the wiring enforces (see postready_flow.go and its tests):
//   - the post-ready phase runs only in new-installation mode with a local
//     Server selected, and only after authorization is verified ready, so
//     launch never precedes verified authorization and a ready project;
//   - launchEntry is called only when importEntry returned StatusReady with a
//     non-empty Project (no usable project, no launch);
//   - customer confirmation before anything is persisted is importEntry's
//     responsibility and is tested there;
//   - a nil entry (or a build without the downstream implementation) is
//     reported StatusNotImplemented and is never ready.
package bootstrap

import (
	"context"
	"path/filepath"
)

// PostReadyContext is the shared input for both post-ready entries: the
// bootstrap run context (root, bin dir, durable choices), the verified
// pre-ready results of this run, and the service configuration paths
// derived from the root. Only paths are shared; file contents, credentials
// and persistent records are read by the entries that need them, live.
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

// StepResult is the shared outcome of one post-ready entry. StatusReady
// means the phase's facts are verified usable now (import: a project is
// recognized or newly registered; launch: services run and the console is
// reachable), StatusMissing or StatusFailed means the customer must act
// (RecoveryHint names the action), StatusNotImplemented means the entry is
// not part of this build (readiness unknown, never ready).
type StepResult struct {
	Status       Status `json:"status"`
	Detail       string `json:"detail,omitempty"`
	RecoveryHint string `json:"recovery_hint,omitempty"`
	// Project is set by importEntry once a project is usable (already
	// recognized or newly registered); launchEntry receives it.
	Project string `json:"project,omitempty"`
	// ConsoleURL is set by launchEntry once the console entry is verified
	// reachable.
	ConsoleURL string `json:"console_url,omitempty"`
}

// ImportEntryFunc is the first-repository import entry: it validates and
// previews the named repository, obtains the customer's explicit
// confirmation of the adoption scope (branch, labels, history scope,
// checks) and registers the project idempotently under the single-writer
// rule. It must be resumable: an interrupted or repeated run re-derives its
// facts from disk and never creates a second database, a second writer or a
// wider adoption scope.
type ImportEntryFunc func(ctx context.Context, pctx *PostReadyContext, term *Terminal, repository string) StepResult

// LaunchEntryFunc is the service launch and console handoff entry: it
// starts or recognizes the selected services for the given project, never
// starting a second writer for the same project repository, and reports the
// console URL and the session limits (for example Windows logon-session
// restrictions: services keep running in the session they were started in,
// unattended background sessions are not supported).
type LaunchEntryFunc func(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult

// PostReadyEntries is one run's post-ready composition. A nil entry is
// reported StatusNotImplemented, never ready.
type PostReadyEntries struct {
	ImportEntry ImportEntryFunc
	LaunchEntry LaunchEntryFunc
}

// EntryPostReady returns the post-ready composition this build ships: the
// first-repository import entry and the service launch entry. They take
// effect by default — never behind a flag or a configuration switch.
func EntryPostReady() PostReadyEntries {
	return PostReadyEntries{ImportEntry: importEntry, LaunchEntry: launchEntry}
}
