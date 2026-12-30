// Authorization phase for the standalone initialization entry (Issue #1026).
//
// The component hooks in this package establish only that the machine can run
// the selected services. After every required component is verified ready,
// the entry has one additional phase: prepare or re-check the local service
// configuration, verify repository access (new installation) or connection to
// the existing Server (join), and verify the configured roles through the real
// Team launch capability. EntryAuthorization wires the three implementations;
// this file declares the contracts, runs them in canonical order and gates the
// billable role checks on the earlier configuration/access results.
//
// Reuse facts (no second copy of these rules):
//   - Service configuration: server.json/runner.json/intake.json are the
//     filenames consumed by startup.go and Recognize in root.go. Runner uses
//     apps/internal/node.Config and (*Config).Validate; Server uses the shared
//     apps/internal/servercfg loader (the same schema, strict decode and
//     defaults as apps/cmd/clickvibe-server); Intake uses intake.LoadConfig and
//     intake.ValidateConfig. Credential rules are enforced at service startup:
//     CV_SERVER_TOKEN is shared by Server and Runner, CV_INTAKE_TOKEN by
//     Server and Intake, CV_ADMIN_PASSWORD is Server-only, and all configured
//     values must differ.
//   - Repository/connection access: local Git uses verified component paths
//     from Results, never the ambient environment or global Git configuration.
//     Join-mode connection checks reuse the existing Server read-only
//     /api/v1/exec/verify surface with the shared CV_SERVER_TOKEN; never
//     verify access with a claim, push, merge or write.
//   - Role verification: real role commands come from
//     protocol.Models.Command(role) for lead, worker and reviewer, validated by
//     node.Config.Validate(). Role verification reuses the real Team/Intake
//     launch capability and asks for explicit confirmation (purpose and cost
//     source) through Term before any billable call. It never starts a
//     simulated Team or creates task/repository side effects.
package bootstrap

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// AuthStep identifies one step of the post-readiness authorization phase.
type AuthStep string

// Authorization steps in canonical order.
const (
	AuthPrepareConfig AuthStep = "config" // prepare or recognize local service configuration
	AuthVerifyAccess  AuthStep = "access" // repository access (new) or Server connection (join)
	AuthVerifyRoles   AuthStep = "roles"  // verify configured roles through the real Team entry
)

// OrderedAuthSteps is the single authoritative authorization order.
var OrderedAuthSteps = []AuthStep{AuthPrepareConfig, AuthVerifyAccess, AuthVerifyRoles}

// AuthApplicable reports whether step is required by the current selections.
// Configuration and access/connection are needed by both modes; role
// verification is needed exactly when the selected services need a model CLI
// (a Server-only local installation runs no roles).
func AuthApplicable(step AuthStep, c Choices) bool {
	switch step {
	case AuthPrepareConfig, AuthVerifyAccess:
		return true
	case AuthVerifyRoles:
		return c.NeedsModelCLI()
	}
	return false
}

// AuthStatus is the outcome of one authorization step.
type AuthStatus string

// Authorization statuses. An unimplemented step is never reported ready; an
// unverified permission stays unknown rather than being marked usable. An
// unverified write permission (no push/merge/close probe) is a reported fact
// only and must not turn an otherwise verified Access step into NeedsAction.
const (
	AuthReady          AuthStatus = "ready"         // verified ready or already valid and reused
	AuthNeedsAction    AuthStatus = "needs-action"  // login, permission, quota, connection or tool action required
	AuthNotImplemented AuthStatus = "unimplemented" // no implementation in this build; readiness unknown
	AuthNotApplicable  AuthStatus = "n/a"           // not required by the current selections
	AuthCancelled      AuthStatus = "cancelled"     // the run was interrupted before completion
)

// AuthResult is the verified outcome for one authorization step. Detail is a
// short, bounded, secret-free fact. RecoveryHint states the action the
// customer can take. Credentials and login material must never appear in
// either field or in logs.
type AuthResult struct {
	Step         AuthStep   `json:"step"`
	Status       AuthStatus `json:"status"`
	Detail       string     `json:"detail,omitempty"`
	RecoveryHint string     `json:"recovery_hint,omitempty"`
}

// AuthRequest is the run-scoped input handed to an authorization step.
// Results are the live component results that made the run ready. AfterPrepare
// distinguishes the two ready paths: false when the initial check was already
// ready (an existing installation/configuration), true when readiness was
// reached by preparing missing components. Term is the same terminal the flow
// uses, so a step may explain a billable action and ask for confirmation.
//
// InitConfigInputs carries the collection wave's customer-confirmed values
// for exactly this run (the existing Server address in join mode, the
// confirmed role and Intake model commands, the first repository path and
// the commit identity). It is embedded, so downstream steps read the
// promoted fields directly (req.JoinServerURL, req.RoleCommands,
// req.IntakeModel, req.FirstRepoPath, req.CommitName, req.CommitEmail).
// This is the exact contract for the access and role steps: read the same
// promoted fields, never a package-global source, and never persist any of
// them beyond the file writes the configuration step itself performs. The
// zero value means every externally supplied value is unconfirmed.
type AuthRequest struct {
	Context      *Context
	Results      []CheckResult
	AfterPrepare bool
	Term         *Terminal
	InitConfigInputs
}

// Authorization is the single composition point for the three downstream
// contracts. Each function has the same minimal signature: it reads live state
// from the machine, prepares or reuses valid configuration idempotently, and
// returns a bounded result. A nil function means that step is not implemented
// in this build and is reported as AuthNotImplemented, never as ready. A
// completed step must keep already valid configuration on interruption or
// failure so a re-run can continue from it. Each step reports its own result
// so probe failures are shown per stage; an earlier failing step does not
// erase saved valid configuration or hide the later stages' results.
type Authorization struct {
	// PrepareConfig prepares or recognizes server.json/runner.json/intake.json
	// for the selected services under Context.Root.
	PrepareConfig func(ctx context.Context, req AuthRequest) AuthResult
	// VerifyAccess verifies repository access for a new installation or the
	// existing Server connection and Runner authorization for join mode.
	// Read/pull verification may be ready while write permission is reported as
	// unverified; unverified write permission is a fact, never a blocker, and
	// no push, merge or close probe is used.
	VerifyAccess func(ctx context.Context, req AuthRequest) AuthResult
	// VerifyRoles verifies the configured Lead/Worker/Reviewer tools through
	// the real role launch capability without task or repository side effects.
	VerifyRoles func(ctx context.Context, req AuthRequest) AuthResult
}

// EntryAuthorization returns the authorization hooks this build ships: the
// configuration preparation step, the read-only access/connection step and
// the confirmed role tool verification step. A zero Authorization (used only
// by component-only tests) keeps the pre-authorization behavior unchanged.
func EntryAuthorization() Authorization {
	return Authorization{
		PrepareConfig: prepareInitServiceConfig,
		VerifyAccess:  verifyInitAccess,
		VerifyRoles:   verifyInitRoleTools,
	}
}

func (a Authorization) configured() bool {
	return a.PrepareConfig != nil || a.VerifyAccess != nil || a.VerifyRoles != nil
}

func (a Authorization) stepHook(step AuthStep) func(context.Context, AuthRequest) AuthResult {
	switch step {
	case AuthPrepareConfig:
		return a.PrepareConfig
	case AuthVerifyAccess:
		return a.VerifyAccess
	case AuthVerifyRoles:
		return a.VerifyRoles
	}
	return nil
}

// Run executes the applicable authorization steps in canonical order. It
// checks cancellation before every step, never invokes a nil hook, and leaves
// the remaining steps as cancelled once a step reports cancellation.
func (a Authorization) Run(ctx context.Context, req AuthRequest) []AuthResult {
	out := make([]AuthResult, 0, len(OrderedAuthSteps))
	cancelled := false
	for _, step := range OrderedAuthSteps {
		if !AuthApplicable(step, req.Context.Choices) {
			out = append(out, AuthResult{Step: step, Status: AuthNotApplicable, Detail: "not required by the current selections"})
			continue
		}
		if cancelled || ctx.Err() != nil {
			cancelled = true
			out = append(out, authCancelled(step))
			continue
		}
		hook := a.stepHook(step)
		if hook == nil {
			out = append(out, authNotImplemented(step))
			continue
		}
		if step == AuthVerifyRoles {
			if gap := rolesPrerequisiteGap(out); gap != "" {
				out = append(out, AuthResult{
					Step:   step,
					Status: AuthNeedsAction,
					Detail: "roles: paid role tool verification skipped because " + gap + "; no billable model call was started",
					RecoveryHint: "resolve the configuration or access action named above, then re-run clickvibe-init to verify " +
						"the selected role tools; valid configuration and existing authorization are kept",
				})
				continue
			}
		}
		result := hook(ctx, req)
		result.Step = step
		if result.Status == "" {
			result.Status = AuthNotImplemented
			result.Detail = "authorization step returned no status; readiness is unknown"
			result.RecoveryHint = "re-run this entry with a build that implements this authorization step"
		}
		out = append(out, result)
		if result.Status == AuthCancelled {
			cancelled = true
		}
	}
	return out
}

func authCancelled(step AuthStep) AuthResult {
	return AuthResult{
		Step:         step,
		Status:       AuthCancelled,
		Detail:       "run was interrupted before the " + string(step) + " authorization step completed",
		RecoveryHint: "re-run this entry; recorded choices and already valid configuration are kept",
	}
}

// rolesPrerequisiteGap names the earlier authorization results that must be
// verified before any billable role tool call may start. Configuration and
// service identity/access are always applicable, so a non-ready outcome means
// the paid role checks are skipped and reported clearly instead of spending
// against unverified configuration or identity.
func rolesPrerequisiteGap(prior []AuthResult) string {
	var gaps []string
	for _, r := range prior {
		switch r.Step {
		case AuthPrepareConfig:
			if r.Status != AuthReady {
				gaps = append(gaps, "configuration is not verified ("+string(r.Status)+")")
			}
		case AuthVerifyAccess:
			if r.Status != AuthReady {
				gaps = append(gaps, "service identity/access is not verified ("+string(r.Status)+")")
			}
		}
	}
	return strings.Join(gaps, "; ")
}

func authNotImplemented(step AuthStep) AuthResult {
	return AuthResult{
		Step:         step,
		Status:       AuthNotImplemented,
		Detail:       "no " + string(step) + " authorization probe is implemented in this build; readiness is unknown",
		RecoveryHint: "re-run this entry with a build that includes this authorization step",
	}
}

// SummarizeAuth derives the overall authorization state of one run. An
// unimplemented or cancelled step is never folded into ready.
func SummarizeAuth(results []AuthResult) RecoveryState {
	state := RecoveryReady
	for _, r := range results {
		switch r.Status {
		case AuthNotImplemented, AuthCancelled:
			return RecoveryIncomplete
		case AuthNeedsAction:
			state = RecoveryNeedsAction
		}
	}
	return state
}

func authCancelledAny(results []AuthResult) bool {
	for _, r := range results {
		if r.Status == AuthCancelled {
			return true
		}
	}
	return false
}

// WriteAuthReport prints one authorization run's results in canonical order
// and a closing statement. It writes nothing when no authorization step ran,
// preserving the existing output when EntryAuthorization is the zero value.
func WriteAuthReport(w io.Writer, results []AuthResult) RecoveryState {
	if len(results) == 0 {
		return RecoveryReady
	}
	for _, r := range results {
		fmt.Fprintf(w, "  %-14s %-13s %s\n", r.Step, r.Status, r.Detail)
		if r.RecoveryHint != "" {
			fmt.Fprintf(w, "  %-14s %-13s %s\n", "", "→ action", r.RecoveryHint)
		}
	}
	state := SummarizeAuth(results)
	fmt.Fprintln(w)
	switch {
	case state == RecoveryReady:
		fmt.Fprintln(w, "Service authorization is ready.")
	case authCancelledAny(results):
		fmt.Fprintln(w, "Authorization was interrupted before completion; valid configuration is kept. Re-run clickvibe-init to resume.")
	case state == RecoveryNeedsAction:
		fmt.Fprintln(w, "Service authorization needs action (see → action above). Valid configuration is kept; fix what is named, then re-run clickvibe-init to resume.")
	default:
		fmt.Fprintln(w, "Some authorization steps are not implemented; authorization readiness is unknown. Re-run clickvibe-init to resume.")
	}
	return state
}

// componentsReady is the single wiring point reached from both ready paths:
// the initial check being ready (AfterPrepare=false, an existing installation)
// and readiness reached after preparing missing components
// (AfterPrepare=true). CheckOnly skips the authorization phase and keeps the
// component-only startup-command behavior. With no authorization hooks
// configured the output and behavior are unchanged. When hooks are configured,
// startup commands are emitted only after authorization is ready; a failure or
// interruption never advertises overall readiness or starts commands, and
// cancellation stops the phase with ErrCancelled while recorded choices and
// valid configuration remain on disk.
func (f *Flow) componentsReady(ctx context.Context, fctx *Context, results []CheckResult, afterPrepare bool) error {
	if f.CheckOnly || !f.Auth.configured() {
		WriteStartupCommands(f.Term.Out, fctx.Root, fctx.Choices, results)
		return nil
	}
	inputs, err := f.collectInitInputs(ctx, fctx)
	if err != nil {
		return err
	}
	auth := f.Auth
	// Recovery of an existing imported setup recognizes the matching
	// project from the earlier choice record, server.json and the repository
	// the access step verifies live. Paid role tools are not re-probed just
	// to recover/restart that already-authorized service; the result states
	// that explicitly and config/access are still verified. A fresh first
	// import (no earlier choice record or no matching configured project)
	// keeps full role verification.
	if postReadyApplicable(fctx.Choices) && auth.VerifyRoles != nil {
		if project, ok := f.recoveredProject(fctx.Root, inputs.FirstRepoPath); ok {
			name := roleSafe(project)
			auth.VerifyRoles = func(context.Context, AuthRequest) AuthResult {
				return AuthResult{
					Status: AuthReady,
					Detail: "existing imported project " + name + " recovery: role tool readiness was not re-probed and no billable model call was started",
				}
			}
		}
	}
	authResults := auth.Run(ctx, AuthRequest{
		Context:          fctx,
		Results:          results,
		AfterPrepare:     afterPrepare,
		Term:             f.Term,
		InitConfigInputs: inputs,
	})
	f.AuthResults = authResults
	fmt.Fprintln(f.Term.Out, "\nAuthorization:")
	state := WriteAuthReport(f.Term.Out, authResults)
	if ctx.Err() != nil || authCancelledAny(authResults) {
		return ErrCancelled
	}
	if state != RecoveryReady {
		return nil
	}
	fmt.Fprintf(f.Term.Out, "All required components are ready under %s.\n", fctx.Root)
	// Post-ready phase (Issue #1028): only after components AND authorization
	// are verified ready does the entry import the first repository and
	// launch the selected services. A cancelled terminal or context stops
	// the run with ErrCancelled; completed facts stay on disk and a re-run
	// recognizes them.
	if err := f.runPostReady(ctx, fctx, results, inputs.FirstRepoPath); err != nil {
		return err
	}
	if len(f.PostReadyResults) == 0 {
		// The post-ready phase did not record an outcome (not applicable, no
		// composition, or no verified repository): keep the previous
		// ready-to-copy startup commands and withheld-Server note. Once an
		// entry ran, its launch handoff (or failure recovery hint) is the
		// single start path, so no second manual start command is printed.
		WriteStartupCommands(f.Term.Out, fctx.Root, fctx.Choices, results)
	}
	return nil
}
