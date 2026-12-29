// Configuration preparation for the standalone initialization entry
// (Issue #1026, authorization step "config"). This file implements the
// PrepareConfig hook declared in authorization.go: it prepares or recognizes
// server.json, runner.json and intake.json under Context.Root for the
// selected services, validates the pairwise credential isolation, and applies
// the project commit identity repo-locally.
//
// Reuse facts:
//   - server.json is decoded and defaulted through apps/internal/servercfg,
//     the schema lifted verbatim from apps/cmd/clickvibe-server.
//   - runner.json is a real node.Config validated with (*node.Config).Validate.
//   - intake.json follows the intake entry's admission rules
//     (intake.ValidateModelCommand and the same structural checks).
//   - Role and Intake model commands are never invented here: they come from
//     the entry's collection wave through InitConfigInputs; a missing command
//     is a needs-action result, not a guessed default.
//
// Behavior invariants: existing configuration files are kept as-is — a file
// that fails validation is reported needs-action and never rewritten; a join
// runner.json whose Server address differs from the collected address is
// reported, not silently replaced; a run interrupted mid-step keeps every
// already valid file; commit identity is written only repo-locally with the
// verified Git binary and never touches global Git configuration; no secret
// value ever appears in a result detail, recovery hint or log.
package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// InitConfigInputs carries the customer-confirmed values the entry's
// collection wave gathered before this step runs. The configuration step
// never invents them: a missing value needed for a selected service is a
// needs-action result with the exact missing item. It is attached to
// AuthRequest (see authorization.go) as the run-scoped input; the access and
// role steps read the same promoted fields, and no package-global source
// exists.
type InitConfigInputs struct {
	// JoinServerURL is the address of the existing Server in join mode
	// (for example http://127.0.0.1:8787). Empty in join mode means the
	// address has not been confirmed yet.
	JoinServerURL string
	// RoleCommands maps lead, worker and reviewer to the customer-confirmed
	// model command (argv) for each role. A role without a non-empty argv
	// blocks runner.json creation.
	RoleCommands map[string][]string
	// IntakeModel is the customer-confirmed Intake model command (argv).
	IntakeModel []string
	// FirstRepoPath is the first repository the customer named this run, if
	// any. This step never writes it into server.json projects (the first
	// repository import is a later step); it is used only as the target of
	// the repo-local commit identity so the access and role steps see one
	// consistent same-run input instead of new persisted state.
	FirstRepoPath string
	// CommitName and CommitEmail form the project commit identity. They are
	// written repo-locally (git config without --global) to the first
	// repository path named this run; empty keeps existing identities.
	CommitName  string
	CommitEmail string
}

// Default service addresses follow the documented single-machine defaults
// (docs/install.zh-CN.md): the Server listens on 127.0.0.1:8787, Intake on
// 127.0.0.1:8788, and the Runner and Intake point back at the Server URL.
const (
	defaultServerListen = "127.0.0.1:8787"
	defaultServerURL    = "http://127.0.0.1:8787"
	defaultIntakeListen = "127.0.0.1:8788"
	defaultIntakeURL    = "http://127.0.0.1:8788"
)

// prepareInitServiceConfig is the Authorization.PrepareConfig hook. It reads
// the collection wave's run-scoped inputs from req and delegates to
// prepareInitServiceConfigInputs.
func prepareInitServiceConfig(ctx context.Context, req AuthRequest) AuthResult {
	return prepareInitServiceConfigInputs(ctx, req, req.InitConfigInputs)
}

// prepareInitServiceConfigInputs prepares or recognizes the local service
// configuration for req.Context.Choices. Every recognized or written file is
// re-validated through its real entry loader before the step reports ready.
func prepareInitServiceConfigInputs(ctx context.Context, req AuthRequest, in InitConfigInputs) AuthResult {
	c := req.Context
	if c == nil {
		return AuthResult{Status: AuthNeedsAction, Detail: "no confirmed install context", RecoveryHint: "re-run this entry and confirm the install directory first"}
	}
	if err := ctx.Err(); err != nil {
		return AuthResult{Status: AuthCancelled, Detail: "configuration step did not run", RecoveryHint: "re-run this entry; recorded choices and valid configuration are kept"}
	}
	if err := c.Choices.Valid(); err != nil {
		return AuthResult{Status: AuthNeedsAction, Detail: "recorded selections are inconsistent: " + err.Error(), RecoveryHint: "re-run this entry and confirm the service selections"}
	}
	if res := credentialConflictResult(); res != nil {
		return *res
	}
	root := c.Root
	join := c.Choices.Mode == ModeJoin

	// server.json: prepared only when this machine hosts the Server. An
	// existing file is recognized and kept; it is never rewritten.
	var serverCfg *servercfg.Config
	scaffold := false
	if !join && c.Choices.Services.Server {
		cfg, res := recognizeServerConfig(filepath.Join(root, "server.json"))
		if res != nil {
			return *res
		}
		if cfg == nil {
			written, res := writeDefaultServerConfig(ctx, root, c.Choices.Services.Intake)
			if res != nil {
				return *res
			}
			cfg, scaffold = written, true
		}
		serverCfg = cfg
	}
	// A freshly generated server.json is a scaffold pending the first
	// repository import, not a start-ready configuration: the Server entry
	// rejects zero-project documents at startup. The detail states this
	// fact; the unusable startup command itself is suppressed by the
	// startup-command attach on this result.
	// The Runner and Intake point at the Server endpoint this installation
	// actually listens on; with no local server.json the documented default
	// applies.
	serverURL := defaultServerURL
	if serverCfg != nil && serverCfg.Listen != "" {
		serverURL = "http://" + serverCfg.Listen
	}

	// runner.json: needed whenever the selections include a Runner (both
	// modes). Existing configuration is recognized and kept; a join address
	// mismatch is reported, never silently replaced. A newly prepared local
	// Runner always uses the Server endpoint this installation actually
	// listens on, never the documented default behind an existing custom
	// listen address.
	if c.Choices.Services.Runner {
		res := prepareRunnerConfig(ctx, root, join, serverURL, in)
		if res != nil {
			return *res
		}
	}

	// intake.json: prepared only when Intake was selected. It is optional and
	// never force-installed.
	if !join && c.Choices.Services.Intake {
		res := prepareIntakeConfig(ctx, root, serverURL, in)
		if res != nil {
			return *res
		}
		// The Server's intake endpoint must point at the Intake this machine
		// runs; a mismatch would leave the selected Intake disconnected.
		// Both sides are compared even when one carries the documented
		// default: a default intake.url beside a custom intake.json listen is
		// the same defect as the reverse.
		if serverCfg != nil && serverCfg.Intake.URL != "" {
			if listen, ok := intakeListen(root); ok && "http://"+listen != serverCfg.Intake.URL {
				return AuthResult{
					Status:       AuthNeedsAction,
					Detail:       "server.json intake.url does not match the intake.json listen address; the existing configurations are kept unchanged",
					RecoveryHint: "edit server.json intake.url or intake.json listen so both name the same Intake endpoint, then re-run this entry",
				}
			}
		}
	}

	// Commit identity: repo-local only, applied to the first repository the
	// customer named this run. Never global Git, never a server.json project
	// write; an unconfirmed identity keeps whatever repo-local identity
	// already exists.
	if in.FirstRepoPath != "" {
		if res := applyCommitIdentity(ctx, req, []p.Project{{Name: filepath.Base(in.FirstRepoPath), Path: in.FirstRepoPath}}, in); res != nil {
			return *res
		}
	}
	return AuthResult{Status: AuthReady, Detail: authConfigDetail(c.Choices, serverCfg, scaffold)}
}

// credentialConflictResult reports pairwise credential isolation among the
// configured environment values. Missing values stay with the documented
// startup steps; only a collision between configured values is a
// configuration defect. Values never appear in the result.
func credentialConflictResult() *AuthResult {
	names := []string{"CV_SERVER_TOKEN", "CV_ADMIN_PASSWORD", "CV_INTAKE_TOKEN"}
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			vi, vj := os.Getenv(names[i]), os.Getenv(names[j])
			if vi != "" && vj != "" && vi == vj {
				return &AuthResult{
					Status:       AuthNeedsAction,
					Detail:       "credential conflict: " + names[i] + " and " + names[j] + " hold the same value, but each credential must be distinct",
					RecoveryHint: "generate a separate random value for each credential (password manager), update the processes that use them, then re-run this entry",
				}
			}
		}
	}
	return nil
}

// recognizeServerConfig loads an existing server.json. ok=false means the
// file does not exist (prepare it); a present but unusable file returns a
// needs-action result and is never rewritten.
func recognizeServerConfig(path string) (*servercfg.Config, *AuthResult) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, &AuthResult{Status: AuthNeedsAction, Detail: "cannot read the existing server.json: " + err.Error(), RecoveryHint: "check the file's read permission, then re-run this entry"}
	}
	cfg, err := servercfg.Load(path)
	if err != nil {
		return nil, &AuthResult{
			Status:       AuthNeedsAction,
			Detail:       "the existing server.json is kept unchanged but is not usable as-is: " + err.Error(),
			RecoveryHint: "fix the named server.json problem in the file, then re-run this entry; this entry never replaces an existing configuration silently",
		}
	}
	return &cfg, nil
}

// writeDefaultServerConfig writes the documented single-machine server.json
// scaffold with no projects: the first repository import is a later step and
// the Server's minimum-project rule is unchanged, so the written document is
// a pending scaffold, not a start-ready configuration. The written file is
// re-read through the server entry's own loader before it counts. If another
// run created the file concurrently, that file is recognized and kept.
func writeDefaultServerConfig(ctx context.Context, root string, withIntake bool) (*servercfg.Config, *AuthResult) {
	doc := struct {
		Listen   string      `json:"listen"`
		Admin    string      `json:"admin"`
		DataDir  string      `json:"data_dir"`
		Board    bool        `json:"board"`
		Projects []p.Project `json:"projects"`
		Intake   *struct {
			URL     string `json:"url"`
			Timeout int    `json:"timeout"`
		} `json:"intake,omitempty"`
	}{
		Listen:   defaultServerListen,
		Admin:    "admin",
		DataDir:  filepath.Join(root, "data"),
		Board:    true,
		Projects: []p.Project{},
	}
	if withIntake {
		doc.Intake = &struct {
			URL     string `json:"url"`
			Timeout int    `json:"timeout"`
		}{URL: defaultIntakeURL, Timeout: 210}
	}
	if err := writeConfigJSON(ctx, filepath.Join(root, "server.json"), doc); err != nil {
		if errors.Is(err, errConfigAlreadyExists) {
			// Another preparation created server.json first; keep it.
			cfg, res := recognizeServerConfig(filepath.Join(root, "server.json"))
			if res != nil {
				return nil, res
			}
			if cfg != nil {
				return cfg, nil
			}
		}
		return nil, &AuthResult{Status: AuthNeedsAction, Detail: "writing server.json failed: " + err.Error(), RecoveryHint: "check the write permission of the install root, then re-run this entry; valid configuration already written is kept"}
	}
	cfg, err := servercfg.Load(filepath.Join(root, "server.json"))
	if err != nil {
		return nil, &AuthResult{Status: AuthNeedsAction, Detail: "the written server.json does not re-validate: " + err.Error(), RecoveryHint: "remove the written server.json and re-run this entry to prepare it again"}
	}
	return &cfg, nil
}

// prepareRunnerConfig recognizes or prepares runner.json. An existing file is
// validated with the Runner entry's own rules and kept; a join address
// mismatch names only the confirmed address, never the file's raw value. A
// new file carries the customer-confirmed role commands and points at the
// actual Server endpoint; an endpoint address that cannot be resolved is
// reported instead of being written. node.Config.Validate creates the
// runtime directory, which is the step's only runtime side effect.
func prepareRunnerConfig(ctx context.Context, root string, join bool, serverURL string, in InitConfigInputs) *AuthResult {
	path := filepath.Join(root, "runner.json")
	if _, err := os.Stat(path); err == nil {
		cfg, err := node.LoadConfig(path)
		if err != nil {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       "the existing runner.json is kept unchanged but is not usable as-is: " + err.Error(),
				RecoveryHint: "fix the named runner.json problem in the file, then re-run this entry; this entry never replaces an existing configuration silently",
			}
		}
		if join && in.JoinServerURL != "" && cfg.Server != in.JoinServerURL {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       "runner.json already connects this Runner to a different Server endpoint than the confirmed address " + in.JoinServerURL + "; the existing connection is kept",
				RecoveryHint: "keep the existing connection and re-run with the runner.json address, or edit runner.json server explicitly to move this Runner, then re-run this entry",
			}
		}
		if err := cfg.Validate(); err != nil {
			return &AuthResult{Status: AuthNeedsAction, Detail: "the existing runner.json fails Runner validation and is kept unchanged: " + err.Error(), RecoveryHint: "fix the named runner.json problem in the file, then re-run this entry"}
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return &AuthResult{Status: AuthNeedsAction, Detail: "cannot read runner.json: " + err.Error(), RecoveryHint: "check the file's read permission, then re-run this entry"}
	}

	// Prepare a new runner.json.
	if join {
		serverURL = strings.TrimSpace(in.JoinServerURL)
		if serverURL == "" {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       "no runner.json exists yet and the existing Server address has not been confirmed, so this Runner cannot be connected",
				RecoveryHint: "re-run this entry and confirm the existing Server's address (for example http://127.0.0.1:8787) to continue",
			}
		}
	}
	if err := endpointResolvable(serverURL); err != nil {
		return &AuthResult{
			Status:       AuthNeedsAction,
			Detail:       "the Server endpoint for the new runner.json cannot be resolved (" + err.Error() + "); nothing was written",
			RecoveryHint: "check that the Server address is correct and reachable by name, then re-run this entry",
		}
	}
	runtime := filepath.Join(root, "runtime")
	if abs, err := filepath.Abs(runtime); err == nil {
		runtime = abs
	}
	cfg := node.Config{
		Server:      serverURL,
		Runtime:     runtime,
		Capacity:    1,
		PollSeconds: 5,
		Models: p.Models{
			MaxWorkers:     2,
			TimeoutSeconds: 1800,
		},
	}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		argv := in.RoleCommands[role]
		if len(argv) == 0 || argv[0] == "" {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       "no runner.json exists yet and no confirmed " + role + " command was recorded, so runner.json cannot be written",
				RecoveryHint: "re-run this entry and confirm the " + role + " model command to continue",
			}
		}
		switch role {
		case "lead":
			cfg.Models.Lead = argv
		case "worker":
			cfg.Models.Worker = argv
		case "reviewer":
			cfg.Models.Reviewer = argv
		}
	}
	// Validate before anything is written, so a failure leaves no file.
	if err := cfg.Validate(); err != nil {
		return &AuthResult{Status: AuthNeedsAction, Detail: "the prepared runner configuration fails Runner validation: " + err.Error(), RecoveryHint: "re-run this entry and confirm the named configuration value; nothing was written"}
	}
	if err := writeConfigJSON(ctx, path, cfg); err != nil {
		if errors.Is(err, errConfigAlreadyExists) {
			// Another preparation created runner.json first; recognize it.
			if res := prepareRunnerConfig(ctx, root, join, serverURL, in); res != nil {
				return res
			}
			return nil
		}
		return &AuthResult{Status: AuthNeedsAction, Detail: "writing runner.json failed: " + err.Error(), RecoveryHint: "check the write permission of the install root, then re-run this entry; valid configuration already written is kept"}
	}
	if _, err := node.LoadConfig(path); err != nil {
		return &AuthResult{Status: AuthNeedsAction, Detail: "the written runner.json does not re-validate: " + err.Error(), RecoveryHint: "remove the written runner.json and re-run this entry to prepare it again"}
	}
	return nil
}

// prepareIntakeConfig recognizes or prepares intake.json. An existing file is
// checked with the Intake entry's admission rules and kept; a new file
// carries the customer-confirmed Intake model command.
func prepareIntakeConfig(ctx context.Context, root, serverURL string, in InitConfigInputs) *AuthResult {
	path := filepath.Join(root, "intake.json")
	if _, err := os.Stat(path); err == nil {
		if err := validateIntakeFile(path); err != nil {
			return &AuthResult{
				Status:       AuthNeedsAction,
				Detail:       "the existing intake.json is kept unchanged but is not usable as-is: " + err.Error(),
				RecoveryHint: "fix the named intake.json problem in the file, then re-run this entry; this entry never replaces an existing configuration silently",
			}
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return &AuthResult{Status: AuthNeedsAction, Detail: "cannot read intake.json: " + err.Error(), RecoveryHint: "check the file's read permission, then re-run this entry"}
	}

	model := in.IntakeModel
	if len(model) == 0 || model[0] == "" {
		return &AuthResult{
			Status:       AuthNeedsAction,
			Detail:       "no intake.json exists yet and no confirmed Intake model command was recorded, so intake.json cannot be written",
			RecoveryHint: "re-run this entry and confirm the Intake model command to continue, or clear the Intake selection if this installation needs no discussion process",
		}
	}
	cfg := intake.Config{
		Listen:       defaultIntakeListen,
		Server:       serverURL,
		Model:        model,
		ModelTimeout: 90,
	}
	if err := intake.ValidateConfig(cfg); err != nil {
		return &AuthResult{Status: AuthNeedsAction, Detail: "the prepared intake configuration fails Intake validation: " + err.Error(), RecoveryHint: "re-run this entry and confirm the named configuration value; nothing was written"}
	}
	if err := writeConfigJSON(ctx, path, cfg); err != nil {
		if errors.Is(err, errConfigAlreadyExists) {
			// Another preparation created intake.json first; recognize it.
			if res := prepareIntakeConfig(ctx, root, serverURL, in); res != nil {
				return res
			}
			return nil
		}
		return &AuthResult{Status: AuthNeedsAction, Detail: "writing intake.json failed: " + err.Error(), RecoveryHint: "check the write permission of the install root, then re-run this entry; valid configuration already written is kept"}
	}
	if _, err := intake.LoadConfig(path); err != nil {
		return &AuthResult{Status: AuthNeedsAction, Detail: "the written intake.json does not re-validate: " + err.Error(), RecoveryHint: "remove the written intake.json and re-run this entry to prepare it again"}
	}
	return nil
}

// validateIntakeFile loads and validates an existing intake.json with the
// shared Intake entry rules (intake.LoadConfig).
func validateIntakeFile(path string) error {
	_, err := intake.LoadConfig(path)
	return err
}

// endpointResolvable reports whether the host of a Server URL resolves to at
// least one address. A literal IP needs no lookup; a refused connection is
// fine at this stage (the service may simply not be running yet), but an
// address that cannot be resolved would leave the prepared configuration
// pointing at an unreachable endpoint.
func endpointResolvable(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("not a usable http(s) endpoint address")
	}
	host := u.Hostname()
	if net.ParseIP(host) != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var r net.Resolver
	addrs, err := r.LookupHost(ctx, host)
	if err != nil || len(addrs) == 0 {
		return errors.New("host " + host + " does not resolve to any address")
	}
	return nil
}

// intakeListen reads the listen address of an existing intake.json.
func intakeListen(root string) (string, bool) {
	cfg, err := intake.LoadConfig(filepath.Join(root, "intake.json"))
	if err != nil || cfg.Listen == "" {
		return "", false
	}
	return cfg.Listen, true
}

// authConfigDetail is the bounded, secret-free summary of the configuration
// step's outcome.
func authConfigDetail(c Choices, serverCfg *servercfg.Config, scaffold bool) string {
	var parts []string
	if serverCfg != nil {
		if scaffold && len(serverCfg.Projects) == 0 {
			parts = append(parts, "server.json scaffold written (no projects yet; import the first repository before the Server can start)")
		} else {
			parts = append(parts, fmt.Sprintf("server.json ready (%d project(s) preserved)", len(serverCfg.Projects)))
		}
	}
	if c.Services.Runner {
		parts = append(parts, "runner.json ready")
	}
	if c.Services.Intake {
		parts = append(parts, "intake.json ready")
	}
	if len(parts) == 0 {
		return "local service configuration recognized; nothing needed preparation"
	}
	return strings.Join(parts, "; ")
}
