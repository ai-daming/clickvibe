// Package bootstrap defines the shared contracts for the standalone
// initialization entry (Issues #1023, #1026): the ordered component model
// with an explicit check-versus-prepare and recovery boundary, the durable
// choice record that lets a re-run recognize a started installation, the
// environment hooks, and the post-readiness authorization phase that prepares
// service configuration, verifies access/connection and confirms role tools.
//
// Durable state stores only the choices the customer made. Readiness is never
// persisted: every component, configuration file and authorization result is
// probed live against the current machine on each run, so a stale record can
// never misreport an already prepared step. A run that is interrupted simply
// runs again; steps that are already prepared are found ready by their probe
// and skipped, nothing else is stored.
//
// A component whose hook is not registered is reported as
// StatusNotImplemented and never as ready.
package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Component identifies one prerequisite the init entry can check or prepare.
type Component string

// Components in the canonical order the entry presents them. Applicability
// follows the customer's selections (see Applicable).
const (
	CompPlatform    Component = "platform"     // OS and architecture report
	CompRoot        Component = "root"         // working/install root creatable and writable
	CompSpace       Component = "space"        // free writable space at the root
	CompGit         Component = "git"          // Git on PATH or reusable
	CompCLIRuntime  Component = "cli-runtime"  // runtime the selected model CLI needs (e.g. Node)
	CompModelCLI    Component = "model-cli"    // the selected model CLI itself
	CompIsolation   Component = "isolation"    // sandbox-exec / bubblewrap / Windows MXC
	CompHostingTool Component = "hosting-tool" // hosting client such as gh (GitHub hosting only)
)

// OrderedComponents is the single authoritative presentation order. Every
// run walks exactly this list; non-applicable components come back as
// StatusNotApplicable.
var OrderedComponents = []Component{
	CompPlatform, CompRoot, CompSpace, CompGit,
	CompCLIRuntime, CompModelCLI, CompIsolation, CompHostingTool,
}

// Status is the outcome of one component check.
type Status string

// Check statuses. A check with no registered hook in this build reports
// StatusNotImplemented explicitly: it is neither ready nor a verified failure.
const (
	StatusReady          Status = "ready"         // verified usable now
	StatusMissing        Status = "missing"       // absent; preparation required
	StatusFailed         Status = "failed"        // present but not usable; RecoveryHint names the action
	StatusNotImplemented Status = "unimplemented" // no hook in this build; readiness unknown
	StatusNotApplicable  Status = "n/a"           // not required by the current selections
)

// CheckResult is the verified outcome for one component. Detail is a short,
// bounded, human-readable fact. RecoveryHint (only for missing or failed)
// states the permission or recovery action the customer can take. Resolved
// carries paths a later step or downstream consumer needs (for example the
// managed tool's bin directory); it is delivered through the Context and
// result only, never by mutating the ambient PATH.
type CheckResult struct {
	Component    Component `json:"component"`
	Status       Status    `json:"status"`
	Detail       string    `json:"detail,omitempty"`
	RecoveryHint string    `json:"recovery_hint,omitempty"`
	Resolved     string    `json:"resolved,omitempty"`
}

// Context is the run-scoped input handed to every hook. Root is the resolved
// working/install root the customer confirmed; BinDir is the existing manual
// program layout under it (<Root>/bin); Choices are the customer's durable
// selections. Hooks never change the ambient PATH or environment.
type Context struct {
	Root    string
	BinDir  string
	Choices Choices
}

// NewContext resolves Paths for root and stamps the choices.
func NewContext(root string, choices Choices) *Context {
	r, bin := ResolvePaths(root)
	return &Context{Root: r, BinDir: bin, Choices: choices}
}

// ResolvePaths derives the resolved root and program bin directory for a
// chosen root, matching the existing manual-install layout (<root>/bin).
func ResolvePaths(root string) (string, string) {
	root = filepath.Clean(root)
	return root, filepath.Join(root, "bin")
}

// Mode is whether this machine hosts a new installation or only joins an
// existing Server.
type Mode string

// Installation modes.
const (
	ModeNew  Mode = "new"  // new installation on this machine
	ModeJoin Mode = "join" // join an existing Server with a local Runner
)

// Valid reports whether m is a known mode.
func (m Mode) Valid() bool { return m == ModeNew || m == ModeJoin }

// ServiceSet records which services the customer selected. Join mode has a
// fixed local service: a Runner only (see Choices.Services).
type ServiceSet struct {
	Server bool `json:"server,omitempty"`
	Runner bool `json:"runner,omitempty"`
	Intake bool `json:"intake,omitempty"`
}

// Empty reports whether no service was selected.
func (s ServiceSet) Empty() bool { return !s.Server && !s.Runner && !s.Intake }

// JoinServices is the fixed service set of ModeJoin: only a local Runner
// talks to the existing Server. No local Server, no project hosting and no
// primary repository are created.
var JoinServices = ServiceSet{Runner: true}

// Hosting is where the customer's repositories live. It is decided only when
// this machine hosts an installation of its own (mode new).
type Hosting string

// Hosting choices. HostingNone means undecided or not applicable.
const (
	HostingLocal  Hosting = "local"  // project repositories hosted on this machine
	HostingGitHub Hosting = "github" // hosted on GitHub; needs a hosting client such as gh
	HostingNone   Hosting = ""
)

// ModelCLIs are the supported model command-line clients the customer can
// select when a model CLI is needed (Runner, Intake, or any new installation).
// Account login and the selected role tools are verified by the
// post-readiness authorization phase (#1026).
var ModelCLIs = []string{"codex", "claude", "pi"}

// Choices is the durable record: only the decisions needed to resume an
// interrupted run. Readiness is never part of it.
type Choices struct {
	Mode     Mode       `json:"mode"`
	Services ServiceSet `json:"services,omitempty"`
	Hosting  Hosting    `json:"hosting,omitempty"`
	ModelCLI string     `json:"model_cli,omitempty"`
}

// NeedsModelCLI reports whether the selections need a model CLI on this
// machine: joining existing always needs the local Runner's model CLI; a new
// installation needs one only when it includes Runner or Intake (a Server-only
// installation never runs a model).
func (c Choices) NeedsModelCLI() bool {
	if c.Mode == ModeJoin {
		return true
	}
	return c.Mode == ModeNew && (c.Services.Runner || c.Services.Intake)
}

// Valid reports whether the choices are internally consistent.
func (c Choices) Valid() error {
	if !c.Mode.Valid() {
		return fmt.Errorf("bootstrap: unknown mode %q", c.Mode)
	}
	switch c.Mode {
	case ModeJoin:
		if c.Services != JoinServices {
			return errors.New("bootstrap: join mode always installs a local Runner only and carries no other service")
		}
		if c.Hosting != HostingNone {
			return errors.New("bootstrap: join mode does not choose hosting or create a local repository")
		}
	case ModeNew:
		if c.Services.Empty() {
			return errors.New("bootstrap: new mode requires at least one service")
		}
		// A new installation hosts its own projects: local or GitHub.
		if c.Hosting != HostingLocal && c.Hosting != HostingGitHub {
			return errors.New("bootstrap: new mode must choose local or github hosting")
		}
	}
	if c.NeedsModelCLI() {
		if c.ModelCLI == "" {
			return errors.New("bootstrap: the selected services need a model CLI")
		}
		if _, err := SanitizeModelCLI(c.ModelCLI); err != nil {
			return err
		}
	} else if c.ModelCLI != "" {
		return errors.New("bootstrap: a server-only local installation needs no model CLI")
	}
	return nil
}

// Applicable reports whether comp must be checked for the given selections.
// A Server-only local installation needs no model CLI, isolation or hosting
// client. Joining an existing Server runs a local Runner against the existing
// project hosting: it needs Git, the model CLI and its runtime, and the
// Runner's isolation facility, but no hosting client and no local repository.
func Applicable(comp Component, c Choices) bool {
	switch comp {
	case CompPlatform, CompRoot, CompSpace, CompGit:
		return true
	case CompCLIRuntime, CompModelCLI:
		return c.NeedsModelCLI()
	case CompIsolation:
		return c.Mode == ModeJoin || (c.Mode == ModeNew && c.Services.Runner)
	case CompHostingTool:
		return c.Mode == ModeNew && c.Hosting == HostingGitHub
	}
	return false
}

// StateFileName is the choice record stored directly under the working root.
const StateFileName = "bootstrap-state.json"

// StatePath returns the choice record path under root.
func StatePath(root string) string { return filepath.Join(root, StateFileName) }

// RecordState describes how the choice record was found on disk.
type RecordState string

// Choice record states.
const (
	RecordAbsent     RecordState = "absent"     // no earlier run under this root
	RecordPresent    RecordState = "present"    // valid choices from an earlier run
	RecordUnreadable RecordState = "unreadable" // exists but could not be read
	RecordInvalid    RecordState = "invalid"    // exists but is not a valid record
)

// LoadChoices reads the choice record if it exists. A missing or unreadable
// record is reported as state, distinct from a corrupt one: a corrupt record
// is named and never silently ignored or overwritten by a blind save.
func LoadChoices(root string) (Choices, RecordState, error) {
	var c Choices
	data, err := os.ReadFile(StatePath(root))
	if errors.Is(err, os.ErrNotExist) {
		return c, RecordAbsent, nil
	}
	if err != nil {
		return c, RecordUnreadable, fmt.Errorf("bootstrap: read %s: %w", StatePath(root), err)
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, RecordInvalid, fmt.Errorf("bootstrap: %s is not a valid choice record: %w", StatePath(root), err)
	}
	if err := c.Valid(); err != nil {
		return c, RecordInvalid, fmt.Errorf("bootstrap: %s: %w", StatePath(root), err)
	}
	return c, RecordPresent, nil
}

// SaveChoices atomically writes the choice record, creating the root if
// needed. It never stores step results.
func SaveChoices(root string, c Choices) error {
	if err := c.Valid(); err != nil {
		return fmt.Errorf("bootstrap: refuse to save: %w", err)
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return fmt.Errorf("bootstrap: create root %s: %w", root, err)
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("bootstrap: encode choices: %w", err)
	}
	target := StatePath(root)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("bootstrap: write choices: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("bootstrap: publish choices: %w", err)
	}
	return nil
}

// Stage is what the entry is doing for one component.
type Stage string

// Stages. Every run starts at StageCheck for every applicable component and
// visits StagePrepare only for a component whose check reported StatusMissing
// or StatusFailed and whose registered hook can prepare it.
const (
	StageCheck   Stage = "check"
	StagePrepare Stage = "prepare"
)

// Request is one hook invocation: the component, the stage, and the run
// Context. The context carries cancellation so an interrupted run (Ctrl+C,
// closed console) stops a hook without leaving partial durable results; any
// partial work must be re-derivable from the filesystem on the next run.
type Request struct {
	Component Component
	Stage     Stage
	Context   *Context
}

// Hook is the single registration point for one component. Check must be
// read-only and safe to call at any time; it reports the live state of the
// machine and never trusts earlier results.
type Hook struct {
	// Check reports the live state. A nil Check means the component has no
	// probe in this build and is reported StatusNotImplemented.
	Check func(ctx context.Context, req Request) CheckResult
	// Prepare is called only after Check returned StatusMissing or
	// StatusFailed. It must be idempotent and resumable, must not grant
	// system privileges, and returns the post-prepare check result. A nil
	// Prepare means the component cannot be prepared in this build: the check
	// status stands and the customer sees the recovery hint.
	Prepare func(ctx context.Context, req Request) CheckResult
}

// Hooks maps components to their single hook. There is no second registry: a
// component without an entry (or with a nil Check) is reported
// StatusNotImplemented and never as ready.
type Hooks map[Component]Hook

// RunRequest is one full run at one stage over the selections in ctx.
type RunRequest struct {
	Context *Context
	Stage   Stage
}

// Run executes the requested stage for every component in canonical order.
// StageCheck probes each applicable component; StagePrepare calls only the
// hooks whose Check reported missing or failed, in the same order. The
// returned results are in OrderedComponents order; a result carries the stage
// that produced it.
func (h Hooks) Run(ctx context.Context, req RunRequest) []CheckResult {
	out := make([]CheckResult, 0, len(OrderedComponents))
	for _, comp := range OrderedComponents {
		if !Applicable(comp, req.Context.Choices) {
			out = append(out, CheckResult{Component: comp, Status: StatusNotApplicable, Detail: "not required by the current selections"})
			continue
		}
		hook := h[comp]
		if hook.Check == nil {
			out = append(out, notImplemented(comp, req.Stage))
			continue
		}
		if ctx.Err() != nil {
			out = append(out, cancelled(comp, req.Stage))
			continue
		}
		result := hook.Check(ctx, Request{Component: comp, Stage: StageCheck, Context: req.Context})
		result.Component = comp
		if req.Stage == StageCheck || hook.Prepare == nil || (result.Status != StatusMissing && result.Status != StatusFailed) {
			out = append(out, result)
			continue
		}
		if ctx.Err() != nil {
			out = append(out, result)
			continue
		}
		prepared := hook.Prepare(ctx, Request{Component: comp, Stage: StagePrepare, Context: req.Context})
		prepared.Component = comp
		out = append(out, prepared)
	}
	return out
}

// cancelled reports an interruption before the component's stage ran.
func cancelled(comp Component, stage Stage) CheckResult {
	return CheckResult{
		Component:    comp,
		Status:       StatusFailed,
		Detail:       "run was interrupted before " + string(stage),
		RecoveryHint: "re-run this entry; already prepared components are re-checked from disk and skipped",
	}
}

// notImplemented is the honest answer for a component whose environment probe
// or preparation hook is not part of this build. It never claims readiness
// and never presents a verified failure.
func notImplemented(comp Component, stage Stage) CheckResult {
	return CheckResult{
		Component:    comp,
		Status:       StatusNotImplemented,
		Detail:       string(stage) + ": no probe for this component is implemented in this build; readiness is unknown",
		RecoveryHint: "re-check with a build that includes this component's probe",
	}
}

// HostOSArch renders the runtime host's OS and architecture.
func HostOSArch() string { return runtime.GOOS + "/" + runtime.GOARCH }

// SanitizeModelCLI keeps a model CLI selection a short, path-safe identifier.
func SanitizeModelCLI(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 60 {
		return "", errors.New("bootstrap: model CLI name must be 1-60 characters")
	}
	if strings.ContainsAny(name, "/\\ \t\r\n:") || strings.Contains(name, "..") {
		return "", fmt.Errorf("bootstrap: model CLI name %q must be a single path-safe identifier", name)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("bootstrap: model CLI name %q contains control characters", name)
		}
	}
	return name, nil
}

// SupportedModelCLI reports whether name is one of the supported model CLIs.
func SupportedModelCLI(name string) bool {
	for _, m := range ModelCLIs {
		if m == name {
			return true
		}
	}
	return false
}

// RecoveryState classifies the whole run for the customer and for a re-run.
// It is derived, never stored.
type RecoveryState string

// Recovery states.
const (
	RecoveryReady       RecoveryState = "ready"        // every applicable component verified ready
	RecoveryNeedsAction RecoveryState = "needs-action" // at least one component is missing or failed with a recovery hint
	RecoveryIncomplete  RecoveryState = "incomplete"   // at least one applicable component is not implemented in this build
)

// Summarize derives the overall state of one run's results. Incomplete
// (a component without a probe) is never folded into ready.
func Summarize(results []CheckResult) RecoveryState {
	state := RecoveryReady
	for _, r := range results {
		switch r.Status {
		case StatusNotImplemented:
			return RecoveryIncomplete
		case StatusMissing, StatusFailed:
			state = RecoveryNeedsAction
		}
	}
	return state
}
