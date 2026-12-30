package bootstrap

// Role tool verification for the standalone initialization authorization
// phase (Issue #1026).
//
// The step reads the real configured entry files under the confirmed install
// root (runner.json when the Runner is selected, intake.json only when the
// optional Intake is selected), resolves the actual role commands through
// the same binding/specialist validation a production launch uses, explains
// and confirms the billable batch, then runs one real model tool call per
// selected role entry through the production Team/Intake launch and tool
// transport in a controlled isolated directory.
//
// Success requires a received and successfully executed structured tool
// request (the minimal read-only probe). CLI version, model text or a
// configured command alone never counts as success. The step creates no
// Team, job, issue, repository or service; it never claims, pushes, merges
// or closes anything, never starts a service and never writes configuration.
// A failure keeps the existing valid configuration and authorization so a
// fixed re-run resumes safely.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/roleprobe"
	"github.com/ai-daming/clickvibe/apps/internal/team"
)

// roleRunnerConfig reads and validates the real runner.json configuration
// through the shared node.LoadConfig decoder (the same rules the Runner
// service uses), then applies Config.Validate as the Runner entry does.
func roleRunnerConfig(path string) (node.Config, error) {
	cfg, err := node.LoadConfig(path)
	if err != nil {
		return node.Config{}, fmt.Errorf("runner configuration is not valid: %s", configLoadFailure(err))
	}
	if err := cfg.Validate(); err != nil {
		return node.Config{}, fmt.Errorf("runner configuration fails validation: %s", runnerValidationFailure(err))
	}
	return cfg, nil
}

// roleIntakeConfig reads and validates the selected intake.json through the
// shared intake.LoadConfig decoder (strict decoding plus the shared
// ValidateConfig rules).
func roleIntakeConfig(path string) (intake.Config, error) {
	cfg, err := intake.LoadConfig(path)
	if err != nil {
		return intake.Config{}, fmt.Errorf("intake configuration is not valid: %s", configLoadFailure(err))
	}
	return cfg, nil
}

type roleProbeSpec struct {
	label     string // runner/lead, runner/worker, runner/reviewer, intake
	kind      string // runner or intake
	role      string
	argv      []string
	timeout   time.Duration
	intakeCfg intake.Config
}

// verifyInitRoleTools is the authorization step that verifies every selected
// role entry's tool channel. It never writes config, starts a service, or
// performs repository/task side effects.
func verifyInitRoleTools(ctx context.Context, req AuthRequest) AuthResult {
	fail := func(detail, hint string) AuthResult {
		return AuthResult{Status: AuthNeedsAction, Detail: roleBound(detail), RecoveryHint: roleBound(hint)}
	}
	if ctx.Err() != nil {
		return AuthResult{
			Status:       AuthCancelled,
			Detail:       "roles: run was interrupted before role verification started; valid configuration is kept",
			RecoveryHint: "re-run clickvibe-init to resume; recorded choices and valid configuration are kept",
		}
	}
	if req.Context == nil {
		return fail("roles/config: missing initialization context", "re-run clickvibe-init from the install root")
	}
	choices := req.Context.Choices
	needRunner := choices.Services.Runner
	needIntake := choices.Services.Intake
	if !needRunner && !needIntake {
		return AuthResult{Status: AuthNotApplicable, Detail: "no Runner roles or Intake model entry are selected"}
	}

	pathDirs, rejected := VerifiedToolDirs(req.Results)
	if len(rejected) > 0 {
		r := rejected[0]
		return fail(
			fmt.Sprintf("roles/cli: verified tool directory for %s cannot be placed on the service PATH (%s)", r.Component, r.Reason),
			"fix that verified tool directory's location, then re-run clickvibe-init; no billable call was started and valid configuration is kept",
		)
	}

	var probes []roleProbeSpec
	if needRunner {
		cfg, err := roleRunnerConfig(filepath.Join(req.Context.Root, "runner.json"))
		if err != nil {
			return fail(
				"roles/config: runner.json is missing or invalid for the selected Runner: "+roleSafe(err.Error()),
				"complete the configuration step or fix runner.json, then re-run clickvibe-init; no billable call was started",
			)
		}
		commands, err := team.ResolveRoleCommands(cfg.Models)
		if err != nil {
			return fail(
				"roles/config: Runner role binding/allowlist is invalid; check specialists, bindings and role tools in runner.json",
				"fix the role commands/bindings/specialists in runner.json, then re-run clickvibe-init; no billable call was started",
			)
		}
		timeout := time.Duration(cfg.Models.TimeoutSeconds) * time.Second
		for _, role := range []string{"lead", "worker", "reviewer"} {
			argv := commands[role]
			if len(argv) == 0 || argv[0] == "" {
				return fail(
					fmt.Sprintf("roles/config: runner.json has no configured command for the %s role", role),
					fmt.Sprintf("configure the Runner %s role command in runner.json, then re-run clickvibe-init; no billable call was started", role),
				)
			}
			probes = append(probes, roleProbeSpec{
				label: "runner/" + role, kind: "runner", role: role,
				argv: append([]string(nil), argv...), timeout: timeout,
			})
		}
	}
	if needIntake {
		cfg, err := roleIntakeConfig(filepath.Join(req.Context.Root, "intake.json"))
		if err != nil {
			return fail(
				"roles/config: intake.json is missing or invalid for the selected Intake: "+roleSafe(err.Error()),
				"complete the configuration step or fix intake.json, then re-run clickvibe-init; no billable call was started",
			)
		}
		probes = append(probes, roleProbeSpec{
			label: "intake", kind: "intake", role: "intake",
			argv: append([]string(nil), cfg.Model...), timeout: time.Duration(cfg.ModelTimeout) * time.Second,
			intakeCfg: cfg,
		})
	}
	if len(probes) == 0 {
		return AuthResult{Status: AuthNotApplicable, Detail: "no Runner roles or Intake model entry are selected"}
	}

	// Preflight launch prerequisites before asking about billable calls, so
	// a plainly missing executable or isolation facility is reported as a CLI
	// failure without starting any chargeable call.
	if needRunner {
		if err := team.SandboxToolUsable(); err != nil {
			return fail(
				"roles/cli: platform isolation facility is unavailable for the selected Runner: "+roleSafe(err.Error()),
				"repair the platform isolation facility, then re-run clickvibe-init; no billable call was started and valid configuration is kept",
			)
		}
	}
	controlled := procenv.ControlledPath("", pathDirs, filepath.SplitList(os.Getenv("PATH")))
	for _, p := range probes {
		if _, err := procenv.ExecutableLookup(p.argv[0], controlled); err != nil {
			return fail(
				fmt.Sprintf("roles/%s cli: configured command is not executable in the verified service PATH", p.label),
				roleRecoveryHint(p, roleprobe.FailureCLI),
			)
		}
	}

	// Every batch of billable calls is explained and explicitly confirmed
	// before the first call. A declined or unavailable confirmation starts
	// nothing and keeps all current configuration.
	if req.Term == nil {
		return fail(
			"roles/billing: paid role tool verification skipped because the billable call batch cannot be confirmed without an interactive terminal; no model call was started",
			"run clickvibe-init interactively to review the purpose/cost source and confirm the batch; valid configuration is kept",
		)
	}
	if err := confirmInitRoleProbes(req.Term, probes); err != nil {
		if errors.Is(err, ErrCancelled) {
			return AuthResult{
				Status:       AuthCancelled,
				Detail:       "roles/billing: run was interrupted before confirming the billable call batch; paid role tool verification was skipped, no model call was started and valid configuration is kept",
				RecoveryHint: "re-run clickvibe-init to review the purpose and cost source, confirm the batch, and resume; recorded choices and valid configuration are kept",
			}
		}
		if errors.Is(err, errRoleDeclined) {
			return fail(
				"roles/billing: billable call batch was declined; paid role tool verification was skipped, no model call was started and valid configuration is kept",
				"review the listed purpose and cost source, then re-run clickvibe-init and confirm the batch to resume",
			)
		}
		return fail(
			"roles/billing: paid role tool verification skipped because the confirmation could not be read; no model call was started",
			"re-run clickvibe-init and confirm the listed purpose/cost source; valid configuration is kept",
		)
	}

	verified := make([]string, 0, len(probes))
	for i, p := range probes {
		if ctx.Err() != nil {
			return AuthResult{
				Status:       AuthCancelled,
				Detail:       roleCancelledDetail(verified, probes[i:]),
				RecoveryHint: "re-run clickvibe-init to resume; already verified results are rechecked live and valid configuration is kept",
			}
		}
		var res roleprobe.Result
		switch p.kind {
		case "runner":
			res = team.ProbeRoleTool(ctx, p.role, p.argv, team.RoleToolProbeOptions{PathDirs: pathDirs, Timeout: p.timeout})
		case "intake":
			res = intake.ProbeModelTool(ctx, p.intakeCfg, intake.ModelToolProbeOptions{PathDirs: pathDirs, Timeout: p.timeout})
		}
		if res.Failure == roleprobe.FailureCancelled || ctx.Err() != nil {
			return AuthResult{
				Status:       AuthCancelled,
				Detail:       roleCancelledDetail(verified, probes[i:]),
				RecoveryHint: "re-run clickvibe-init to resume; valid configuration and existing authorization are kept",
			}
		}
		if !res.OK {
			notRun := probeLabels(probes[i+1:])
			detail := fmt.Sprintf("roles/%s %s", p.label, roleStageLabel(res.Failure))
			if len(verified) > 0 {
				detail += "; verified before this failure: " + strings.Join(verified, ", ")
			}
			if len(notRun) > 0 {
				detail += "; not run after this failure: " + strings.Join(notRun, ", ")
			}
			if res.Cause != "" {
				detail += "; cause: " + res.Cause
			}
			return AuthResult{
				Status:       AuthNeedsAction,
				Detail:       roleBound(detail),
				RecoveryHint: roleBound(roleRecoveryHint(p, res.Failure)),
			}
		}
		verified = append(verified, p.label)
	}

	return AuthResult{
		Status: AuthReady,
		Detail: roleBound(fmt.Sprintf(
			"verified tool channel for selected role entries (%s) with a read-only probe under the current OS account and service PATH; this proves those role entry tool channels only, not all production tools or project permissions",
			strings.Join(verified, ", "),
		)),
	}
}

func probeLabels(probes []roleProbeSpec) []string {
	out := make([]string, 0, len(probes))
	for _, p := range probes {
		out = append(out, p.label)
	}
	return out
}

func roleCancelledDetail(verified []string, remaining []roleProbeSpec) string {
	detail := "roles: run was interrupted during role verification; valid configuration is kept"
	if len(verified) > 0 {
		detail += "; verified before interruption: " + strings.Join(verified, ", ")
	}
	if labels := probeLabels(remaining); len(labels) > 0 {
		detail += "; not run: " + strings.Join(labels, ", ")
	}
	return roleBound(detail)
}

func roleStageLabel(kind roleprobe.FailureKind) string {
	switch kind {
	case roleprobe.FailureLogin:
		return "login failed"
	case roleprobe.FailureQuota:
		return "quota/billing failed"
	case roleprobe.FailureConnection:
		return "connection failed"
	case roleprobe.FailureTool:
		return "tool channel failed"
	case roleprobe.FailureCancelled:
		return "interrupted"
	default:
		return "CLI failed"
	}
}

func roleRecoveryHint(p roleProbeSpec, kind roleprobe.FailureKind) string {
	cli := roleCLILabel(p.argv)
	configFile := "runner.json"
	if p.kind == "intake" {
		configFile = "intake.json"
	}
	switch kind {
	case roleprobe.FailureLogin:
		return fmt.Sprintf("sign in again with the configured %s CLI using its existing account and authorization (do not delete or reset other credentials), then re-run clickvibe-init to resume; valid configuration is kept", cli)
	case roleprobe.FailureQuota:
		return fmt.Sprintf("wait for the quota/reset window or add quota/credit to the account configured for the %s CLI (provider %s), then re-run clickvibe-init to resume; valid configuration and existing authorization are kept", cli, roleProviderLabel(p.argv))
	case roleprobe.FailureConnection:
		return fmt.Sprintf("check network access, proxy and TLS trust to the configured %s model endpoint, then re-run clickvibe-init to resume; valid configuration and existing authorization are kept", cli)
	case roleprobe.FailureTool:
		return fmt.Sprintf("the configured %s CLI started but did not complete the read-only role tool call; check that the selected model supports MCP/tool calls for this role, then re-run clickvibe-init to resume; valid configuration and existing authorization are kept", cli)
	default:
		return fmt.Sprintf("repair the configured %s command or its runtime in %s (and the platform isolation facility if named in the detail), then re-run clickvibe-init to resume; valid configuration and existing authorization are kept", cli, configFile)
	}
}

func roleCLILabel(argv []string) string {
	if name := protocol.CommandName(argv); name != "" {
		return name
	}
	if len(argv) > 0 && argv[0] != "" {
		return filepath.Base(argv[0])
	}
	return "configured model"
}

func roleProviderLabel(argv []string) string {
	if prov := protocol.DetectProvider(argv); prov != "" {
		return prov
	}
	return "unknown"
}

func roleModelFlag(argv []string) string {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		switch {
		case a == "--model" && i+1 < len(argv):
			return argv[i+1]
		case strings.HasPrefix(a, "--model="):
			return strings.TrimPrefix(a, "--model=")
		case a == "-m" && i+1 < len(argv):
			return argv[i+1]
		}
	}
	return ""
}

// roleCostSource derives the cost source only from what the actual
// configuration proves (CLI entry, explicit provider/model flags). Unknown
// contracts are reported as unknown rather than guessed.
func roleCostSource(argv []string) string {
	cli := roleSafe(roleCLILabel(argv))
	model := roleSafe(roleModelFlag(argv))
	modelPart := "configured default model"
	if model != "" {
		modelPart = "model " + model
	}
	provider := roleSafe(protocol.DetectProvider(argv))
	switch provider {
	case "openai", "anthropic", "zhipu":
		return fmt.Sprintf("billed to the account/credentials configured for the %s CLI on provider %s (%s); no pricing is assumed", cli, provider, modelPart)
	default:
		return fmt.Sprintf("unknown billing contract: the %s CLI is not a recognized provider entry and its configured endpoint/account decides the charge (%s)", cli, modelPart)
	}
}

func confirmInitRoleProbes(t *Terminal, probes []roleProbeSpec) error {
	fmt.Fprintln(t.Out, "Billable model calls are needed to verify the selected role tools:")
	for i, p := range probes {
		fmt.Fprintf(t.Out, "  %d. %s — purpose: verify the %s role tool channel with one read-only probe call; cost source: %s\n",
			i+1, p.label, p.role, roleCostSource(p.argv))
	}
	fmt.Fprintln(t.Out, "No pricing is guessed and no model call starts without your confirmation.")
	return func() error {
		ok, err := t.confirm(fmt.Sprintf("Run these %d billable model call(s) now?", len(probes)), false)
		if err != nil {
			return err
		}
		if !ok {
			return errRoleDeclined
		}
		return nil
	}()
}

var errRoleDeclined = errors.New("billable role verification declined")

func roleSafe(s string) string {
	return roleprobe.Sanitize(s)
}

func roleBound(s string) string {
	s = roleSafe(s)
	r := []rune(s)
	if len(r) > detailLimit {
		return string(r[:detailLimit]) + "…"
	}
	return s
}
