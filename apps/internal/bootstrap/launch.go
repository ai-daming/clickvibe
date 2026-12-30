// Service lifecycle and console handoff for the standalone initialization
// entry (Issue #1028). This file is the launch composition's only home: it
// orders the start-or-recognize steps for the selected prebuilt services
// and the console handoff with its session-limit reporting. Each service's
// own rules live beside it: the Server in launch_server.go, the Runner in
// launch_runner.go, the Intake in launch_intake.go, the read-only probes in
// launch_http.go, the detached process handling in launch_service.go and
// launch_process_*.go.
//
// Composition order. Start/recover in dependency order: Intake, then the
// Server that may forward to it, then the Runner that claims from the
// Server. Nothing starts on an unknown outcome: an address whose state is
// unknown before any start, or a start whose outcome stays unknown, fails
// the launch with an actionable cause and never produces a second writer —
// the next run recognizes whichever instance exists.
//
// Server-side single-writer backstops. A second Server on the same data
// directory is stopped by the Server's own data-dir lock; a second Server
// on the same project repository from another root, data directory or
// listen address is stopped by the Server's own repository ownership lock,
// which its startup takes before any host opens the repository and holds
// for its lifetime. Both bounded diagnostics surface from the service log.
//
// Credential separation. The service environment grants each process only
// the credentials its entry reads (see serviceEnv): the Server receives
// CV_SERVER_TOKEN, CV_ADMIN_PASSWORD and the optional channel and Intake
// credentials, the Runner only CV_SERVER_TOKEN, the Intake only
// CV_INTAKE_TOKEN. Credential values are read from the run's environment
// live at start time — never copied into the PostReadyContext, a record or
// a log line; they appear only in the child process environment. No secret
// URL is ever printed: the console address carries no token.
//
// Session limits. Services are started detached (own session/process
// group), so closing this entry leaves them running. They stay bound to
// the current login session — on Windows a logoff ends them — and the
// entry never promises unattended operation: after a reboot re-running the
// entry recognizes the existing instance and resumes the same
// configuration. The handoff states this explicitly.
package bootstrap

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// Launch timing bounds. Each is a hard upper bound; a shorter run context
// deadline always wins.
var (
	launchProbeTimeout  = 3 * time.Second  // one HTTP or dial probe
	launchStartWait     = 15 * time.Second // wait for a just-started Server to verify
	launchRunnerWait    = 20 * time.Second // wait for a just-started Runner to appear online
	launchIntakeWait    = 10 * time.Second // wait for a just-started Intake to listen
	launchPollInterval  = 250 * time.Millisecond
	launchBrowserWindow = 5 * time.Second // bounded best-effort browser open
)

// launchEntry is the launch composition of the post-ready sequence: start
// or recognize the selected prebuilt services for the imported project and
// hand the customer to the project console. The wiring calls it only after
// the import produced a usable project; a blank project is refused.
//
// The returned StepResult carries ConsoleURL once the console entry is
// verified reachable; StatusReady means every selected service holds its
// verified role now (Server identity confirmed, Runner online — with any
// explicitly observed unavailable capability stated, Intake listening).
func launchEntry(ctx context.Context, pctx *PostReadyContext, term *Terminal, project string) StepResult {
	if pctx == nil || pctx.Bootstrap == nil || term == nil || term.Out == nil {
		return StepResult{Status: StatusFailed,
			Detail:       "no confirmed launch context",
			RecoveryHint: "re-run this entry and confirm the install directory first"}
	}
	if err := ctx.Err(); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "launch did not run: the entry was interrupted",
			RecoveryHint: "re-run this entry; running services are recognized, not started twice"}
	}
	if strings.TrimSpace(project) == "" {
		return StepResult{Status: StatusFailed,
			Detail:       "no usable project to launch for",
			RecoveryHint: "complete the first-repository import before launching the services"}
	}
	c := pctx.Bootstrap
	if err := c.Choices.Valid(); err != nil {
		return StepResult{Status: StatusFailed,
			Detail:       "recorded selections are inconsistent; the launch refused to start services",
			RecoveryHint: "re-run this entry and confirm the service selections"}
	}
	join := c.Choices.Mode == ModeJoin

	programs, missing := locateLaunchPrograms(c)
	if missing != "" {
		return StepResult{Status: StatusMissing, Detail: missing,
			RecoveryHint: "place the matching prebuilt programs beside the entry or in <root>/bin, then re-run this entry"}
	}

	// Credentials are read live from the run's environment, exactly as the
	// authorization step verified them; none is ever copied or logged.
	token := os.Getenv("CV_SERVER_TOKEN")
	if token == "" && (c.Choices.Services.Server || c.Choices.Services.Runner) {
		return StepResult{Status: StatusMissing,
			Detail:       "CV_SERVER_TOKEN is not set in this environment",
			RecoveryHint: "set the shared Server/Runner token, then re-run clickvibe-init"}
	}
	adminPW := ""
	var serverCfg *servercfg.Config
	var serverURL string
	if c.Choices.Services.Server {
		var res *StepResult
		serverCfg, res = loadServerLaunchConfig(pctx.ServerConfigPath())
		if res != nil {
			return *res
		}
		host, port, err := net.SplitHostPort(serverCfg.Listen)
		if err != nil || port == "" {
			return StepResult{Status: StatusFailed,
				Detail:       "server.json listen address is not host:port",
				RecoveryHint: "fix the listen address in server.json, then re-run this entry"}
		}
		if host == "" {
			host = "127.0.0.1"
		}
		serverURL = "http://" + net.JoinHostPort(host, port)
		adminPW = os.Getenv("CV_ADMIN_PASSWORD")
	}
	intakeTok := ""
	var intakeCfg *intake.Config
	if c.Choices.Services.Intake {
		cfg, err := intake.LoadConfig(pctx.IntakeConfigPath())
		if err != nil {
			return StepResult{Status: StatusFailed,
				Detail:       "intake.json is missing or invalid for the selected Intake",
				RecoveryHint: "fix intake.json, then re-run this entry"}
		}
		intakeTok = os.Getenv("CV_INTAKE_TOKEN")
		if intakeTok == "" {
			return StepResult{Status: StatusMissing,
				Detail:       "CV_INTAKE_TOKEN is not set in this environment",
				RecoveryHint: "set the separate Intake token, then re-run clickvibe-init"}
		}
		intakeCfg = &cfg
	}

	// Start/recover in dependency order: Intake, then the Server that may
	// forward to it, then the Runner that claims from the Server.
	var intakeLine string
	if intakeCfg != nil {
		var res *StepResult
		intakeLine, res = ensureIntake(ctx, launchIntakeSpec{program: programs["clickvibe-intake"], cfg: *intakeCfg,
			cfgPath: pctx.IntakeConfigPath(), root: c.Root, token: intakeTok})
		if res != nil {
			return *res
		}
	}
	if c.Choices.Services.Server {
		if res := ensureServer(ctx, launchServerSpec{program: programs["clickvibe-server"],
			cfg: *serverCfg, cfgPath: pctx.ServerConfigPath(), root: c.Root, url: serverURL,
			token: token, adminPW: adminPW, intakeToken: intakeTok,
			wantIntake: c.Choices.Services.Intake}, project); res != nil {
			return *res
		}
	}
	statusAdmin := makeLaunchStatusCredential(serverCfg, adminPW)
	var runnerLine string
	if c.Choices.Services.Runner {
		var res *StepResult
		runnerLine, res = ensureRunner(ctx, launchRunnerSpec{program: programs["clickvibe-runner"],
			cfgPath: pctx.RunnerConfigPath(), root: c.Root, token: token,
			statusAdmin: statusAdmin})
		if res != nil {
			return *res
		}
	}

	return launchHandoff(ctx, term, c, join, serverURL, project, runnerLine, intakeLine, serverCfg, statusAdmin)
}

// launchProgramNames are the prebuilt programs the launch can start.
var launchProgramNames = []string{"clickvibe-server", "clickvibe-runner", "clickvibe-intake"}

// locateLaunchPrograms finds each prebuilt program under the confirmed
// root: the manual <root>/bin layout first, then beside the entry. Only the
// selected services are required.
func locateLaunchPrograms(c *Context) (map[string]string, string) {
	out := map[string]string{}
	var missing []string
	for _, name := range launchProgramNames {
		if !serviceSelected(c.Choices, name) {
			continue
		}
		found := ""
		for _, dir := range []string{c.BinDir, c.Root} {
			p := filepath.Join(dir, exeName(name))
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				found = p
				break
			}
		}
		if found == "" {
			missing = append(missing, name)
		} else {
			out[name] = found
		}
	}
	if len(missing) > 0 {
		return out, "prebuilt program(s) not found under the confirmed root: " + strings.Join(missing, ", ")
	}
	return out, ""
}

func serviceSelected(c Choices, program string) bool {
	switch program {
	case "clickvibe-server":
		return c.Mode == ModeNew && c.Services.Server
	case "clickvibe-runner":
		return c.Services.Runner
	case "clickvibe-intake":
		return c.Mode == ModeNew && c.Services.Intake
	}
	return false
}

func loadServerLaunchConfig(path string) (*servercfg.Config, *StepResult) {
	cfg, err := servercfg.Load(path)
	if err != nil {
		return nil, &StepResult{Status: StatusFailed,
			Detail:       "server.json is missing or invalid for the selected Server",
			RecoveryHint: "fix server.json, then re-run this entry"}
	}
	return &cfg, nil
}

// launchHandoff verifies the console entry is reachable, opens the default
// browser best-effort, and prints the fallback URL, the service lines and
// the explicit session limits. Everything printed is derived from verified
// configuration facts and carries no credential.
func launchHandoff(ctx context.Context, term *Terminal, c *Context, join bool, serverURL, project, runnerLine, intakeLine string, serverCfg *servercfg.Config, statusAdmin launchStatusCredential) StepResult {	console := serverURL
	if !join && project != "" {
		console = serverURL + "/?project=" + url.QueryEscape(project)
	}
	// Verify reachability before claiming the console entry is usable.
	reachable := false
	if serverURL != "" {
		if ok, _ := probeHealthz(ctx, serverURL); ok {
			reachable = true
		}
	} else {
		// Join mode hands to the existing installation's console, which the
		// access step already verified reachable.
		reachable = true
	}
	if !reachable {
		return StepResult{Status: StatusFailed,
			Detail:       "the console entry did not answer its health probe",
			RecoveryHint: "check the service logs under <root>/logs, then re-run this entry; a running instance is recognized, not started twice"}
	}

	// Best-effort, bounded, sandboxed-to-http(s) browser open; the printed
	// fallback URL always stands.
	if serverURL != "" {
		openBrowserBestEffort(ctx, console)
	}

	// Authoritative eligibility facts for the creation handoff: reuse the
	// console's own per-project task summary instead of a second source.
	creationNote := ""
	if !join {
		if avail, err := projectAvailableCount(ctx, serverURL, project, statusAdmin); err != nil {
			creationNote = "\n  eligible issues: unknown (" + err.Error() + "); the console shows the authoritative state"
		} else if avail == 0 {
			creationNote = "\n  no eligible issues yet: " + creationHandoff(serverCfg, project, c.Choices.Services.Intake)
		} else {
			creationNote = fmt.Sprintf("\n  eligible issues waiting: %d", avail)
		}
	}

	fmt.Fprintf(term.Out, "\nClickVibe services are running.\n")
	if !join {
		fmt.Fprintf(term.Out, "  project: %s\n", project)
	}
	if intakeLine != "" {
		fmt.Fprintf(term.Out, "  %s\n", intakeLine)
	}
	if runnerLine != "" {
		fmt.Fprintf(term.Out, "  %s\n", runnerLine)
	}
	fmt.Fprintf(term.Out, "  console: %s\n", console)
	fmt.Fprint(term.Out, creationNote+"\n")
	fmt.Fprintf(term.Out, "  session: closing this entry leaves the services running; they stay bound to your current login session%s, so they are not unattended — after a machine reboot, re-run clickvibe-init and the running-or-stopped instances are recognized and the same configuration resumes.\n", sessionLimitNote())

	detail := "services running; console reachable at " + console
	if runnerLine != "" {
		detail = "services running (" + runnerLine + "); console reachable at " + console
	}
	return StepResult{Status: StatusReady, Detail: detail, ConsoleURL: console}
}

// sessionLimitNote states the per-platform session restriction explicitly:
// on Windows the services live inside the logged-on desktop session and a
// logoff stops them; on Unix they are background processes of the current
// login session and logout ends them.
func sessionLimitNote() string {
	if runtime.GOOS == "windows" {
		return " (on Windows: signing out of Windows stops them)"
	}
	return " (logging out of this session stops them)"
}
