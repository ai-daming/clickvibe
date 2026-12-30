// Service lifecycle and console handoff for the standalone initialization
// entry (Issue #1028). This file is the launch composition's only home: it
// owns starting or recognizing the selected prebuilt services, the
// single-writer checks and the console handoff with its session-limit
// reporting.
//
// Recognition and single-writer rules. A running Server is reused only
// after its identity is confirmed against this installation: the address
// from server.json answers the health probe AND the read-only execution
// verification endpoint accepts this installation's CV_SERVER_TOKEN AND the
// status view already carries the imported project (an older instance
// predating the import never silently serves it). Any other outcome — the
// address occupied by something that rejects the token, an instance that
// cannot answer the identity probe, or an unknown result after a start —
// is a needs-action failure: the entry never starts a second Server writer
// on the occupied address, and a second Server on the same data directory
// is stopped by the Server's own data-dir lock, whose bounded diagnostic is
// surfaced from the service log. A running Runner is recognized by its
// stable RunnerID appearing online in the Server's status view; an
// Intake by its configured address already listening.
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
	"github.com/ai-daming/clickvibe/apps/internal/node"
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
	if intakeCfg != nil {
		if res := ensureIntake(ctx, launchIntakeSpec{program: programs["clickvibe-intake"], cfg: *intakeCfg,
			cfgPath: pctx.IntakeConfigPath(), root: c.Root, token: intakeTok}); res != nil {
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
	var runnerLine string
	if c.Choices.Services.Runner {
		var res *StepResult
		runnerLine, res = ensureRunner(ctx, launchRunnerSpec{program: programs["clickvibe-runner"],
			cfgPath: pctx.RunnerConfigPath(), root: c.Root, token: token,
			statusAdmin: makeLaunchStatusCredential(serverCfg, adminPW)})
		if res != nil {
			return *res
		}
	}

	return launchHandoff(ctx, term, c, join, serverURL, project, runnerLine)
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
// browser best-effort, and prints the fallback URL, the Runner connection
// line and the explicit session limits. Everything printed is derived from
// verified configuration facts and carries no credential.
func launchHandoff(ctx context.Context, term *Terminal, c *Context, join bool, serverURL, project, runnerLine string) StepResult {
	console := serverURL
	if !join && project != "" {
		console = serverURL + "/?project=" + url.QueryEscape(project)
	}
	// Verify reachability before claiming the console entry is usable.
	reachable := false
	if serverURL != "" {
		if ok, err := probeHealthz(ctx, serverURL); ok && err == nil {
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

	// Authoritative eligibility facts for the creation entrance: reuse the
	// console's own per-project task summary instead of a second source.
	creationNote := ""
	if !join {
		if avail, err := projectAvailableCount(ctx, serverURL, project); err != nil {
			creationNote = "\n  eligible issues: unknown (" + err.Error() + "); the console shows the authoritative state and its issue-creation entrance"
		} else if avail == 0 {
			creationNote = "\n  no eligible issues yet: create the first (trial) issue through the console's issue-creation entrance"
		} else {
			creationNote = fmt.Sprintf("\n  eligible issues waiting: %d", avail)
		}
	}

	fmt.Fprintf(term.Out, "\nClickVibe services are running.\n")
	if !join {
		fmt.Fprintf(term.Out, "  project: %s\n", project)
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

// launchServerSpec is one Server launch's verified inputs.
type launchServerSpec struct {
	program     string
	cfg         servercfg.Config
	cfgPath     string
	root        string
	url         string
	token       string
	adminPW     string
	intakeToken string
	wantIntake  bool
}

// ensureServer starts or recognizes the Server and confirms its identity
// before reuse. It returns nil when the Server is verified serving this
// installation's imported project; a non-nil result is the failure to show.
func ensureServer(ctx context.Context, s launchServerSpec, project string) *StepResult {
	reachable, err := probeHealthz(ctx, s.url)
	if err != nil && ctx.Err() != nil {
		return &StepResult{Status: StatusFailed, Detail: "launch was interrupted before the Server check",
			RecoveryHint: "re-run this entry; a running Server is recognized, not started twice"}
	}
	if reachable {
		return verifyRunningServer(ctx, s, project)
	}
	// Nothing answers the health probe: start the prebuilt Server detached.
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{serverToken: s.token, adminPW: s.adminPW, intakeToken: s.intakeToken, feishuSecret: true}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-server.log"))
	if err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-server: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchStartWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Server was starting",
				RecoveryHint: "check <root>/logs/clickvibe-server.log, then re-run this entry; a running instance is recognized"}
		}
		if proc.exited() {
			return &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-server exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause, then re-run this entry"}
		}
		if ok, perr := probeHealthz(ctx, s.url); ok && perr == nil {
			return verifyRunningServer(ctx, s, project)
		}
		time.Sleep(launchPollInterval)
	}
	// Unknown outcome: the process may still be coming up. Never claim
	// ready, never start a second one; the next run recognizes whichever
	// instance exists.
	return &StepResult{Status: StatusFailed,
		Detail:       "clickvibe-server startup outcome unknown after " + launchStartWait.String() + " (process " + proc.describe() + ")",
		RecoveryHint: "check the current state of " + displayServerAddr(s.url) + " and <root>/logs/clickvibe-server.log before re-running this entry"}
}

// verifyRunningServer confirms a running instance's identity before reuse:
// the read-only verification endpoint must accept this installation's
// token, and the status view must already carry the imported project.
func verifyRunningServer(ctx context.Context, s launchServerSpec, project string) *StepResult {
	if _, err := node.VerifyServer(ctx, s.url, s.token); err != nil {
		return &StepResult{Status: StatusFailed, Detail: serverIdentityFailure(err, s.url),
			RecoveryHint: "verify what is running on " + displayServerAddr(s.url) + " before re-running this entry; the entry never starts a second Server writer on an occupied address"}
	}
	cred := makeLaunchStatusCredential(&s.cfg, s.adminPW)
	view, err := fetchLaunchStatus(ctx, s.url, cred)
	if err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server verified its identity but its status view is unreadable: " + err.Error(),
			RecoveryHint: "check the console login settings and the running instance, then re-run this entry"}
	}
	if s.wantIntake && !view.intakePresent() {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server predates the selected Intake endpoint and does not forward to it",
			RecoveryHint: "stop the running Server and re-run this entry so it starts with the Intake endpoint"}
	}
	if !view.hasProject(project) {
		return &StepResult{Status: StatusFailed,
			Detail:       "the running Server predates the imported project and does not serve it",
			RecoveryHint: "stop the running Server and re-run this entry so it loads server.json with the imported project"}
	}
	return nil
}

// serverIdentityFailure reduces a verification error to a bounded,
// credential-free cause. Never starting a second writer is unconditional:
// even an unauthorized or unverifiable answer means the address is
// occupied.
func serverIdentityFailure(err error, serverURL string) string {
	switch {
	case err == nil:
		return ""
	case node.ErrVerifyUnauthorized.Error() == err.Error() || isUnauthorizedVerify(err):
		return "an instance is answering on " + displayServerAddr(serverURL) + " but rejects this installation's CV_SERVER_TOKEN (possible Server from another installation)"
	case isUnsupportedVerify(err):
		return "an instance is answering on " + displayServerAddr(serverURL) + " but offers no read-only identity probe (older build); its identity is unverified"
	case isInterruptedVerify(err):
		return "the running-Server identity check was interrupted before an answer"
	default:
		return "the running-Server identity check did not complete: " + err.Error()
	}
}

func isUnauthorizedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyUnauthorized.Error())
}
func isUnsupportedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyUnsupported.Error())
}
func isInterruptedVerify(err error) bool {
	return err != nil && strings.Contains(err.Error(), node.ErrVerifyInterrupted.Error())
}

// displayServerAddr renders a safe scheme://host form of the configured
// Server address (no path, no credentials).
func displayServerAddr(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return raw
}

// launchRunnerSpec is one Runner launch's verified inputs.
type launchRunnerSpec struct {
	program     string
	cfgPath     string
	root        string
	token       string
	statusAdmin launchStatusCredential
}

// ensureRunner starts or recognizes the local Runner and verifies its
// online association with the Server through the Server's own status view
// (matched by the stable RunnerID). Any capability the Runner explicitly
// reports unavailable is carried in the returned handoff line instead of
// being read as ready.
func ensureRunner(ctx context.Context, s launchRunnerSpec) (string, *StepResult) {
	cfg, err := node.LoadConfig(s.cfgPath)
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "runner.json is missing or invalid for the selected Runner",
			RecoveryHint: "fix runner.json, then re-run this entry"}
	}
	if problem := node.ServerURLProblem(cfg.Server); problem != "" {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "runner.json server address is unusable",
			RecoveryHint: "fix the server address in runner.json, then re-run this entry"}
	}
	runnerID := node.RunnerID(cfg.Runtime)
	view, err := fetchLaunchStatus(ctx, cfg.Server, s.statusAdmin)
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "the Server status view is unreadable, so the Runner association cannot be checked: " + err.Error(),
			RecoveryHint: "check the Server first, then re-run this entry"}
	}
	if r := view.runnerByID(runnerID); r != nil && r.Online {
		return runnerHandoffLine(r, true), nil
	}
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{serverToken: s.token}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-runner.log"))
	if err != nil {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-runner: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchRunnerWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Runner was starting",
				RecoveryHint: "check <root>/logs/clickvibe-runner.log, then re-run this entry; a running Runner is recognized"}
		}
		if proc.exited() {
			return "", &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-runner exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause (typically a CV_SERVER_TOKEN mismatch with the Server), then re-run this entry"}
		}
		if view, err := fetchLaunchStatus(ctx, cfg.Server, s.statusAdmin); err == nil {
			if r := view.runnerByID(runnerID); r != nil && r.Online {
				return runnerHandoffLine(r, false), nil
			}
		}
		time.Sleep(launchPollInterval)
	}
	if proc.exited() {
		return "", &StepResult{Status: StatusFailed,
			Detail:       "clickvibe-runner exited: " + proc.cause(),
			RecoveryHint: "fix the reported cause, then re-run this entry"}
	}
	return "", &StepResult{Status: StatusFailed,
		Detail:       "the Runner process is alive but has not appeared online in the Server status view within " + launchRunnerWait.String(),
		RecoveryHint: "check that runner.json's server address and CV_SERVER_TOKEN match the running Server, then re-run this entry"}
}

// runnerHandoffLine is the customer-facing Runner connection fact, with any
// explicitly observed unavailable capability stated, never absorbed into
// ready.
func runnerHandoffLine(r *launchRunnerView, reused bool) string {
	verb := "started"
	if reused {
		verb = "already running"
	}
	line := "Runner " + verb + " and online"
	if note := r.unavailableNote(); note != "" {
		line += "; " + note
	}
	return line
}

// launchIntakeSpec is one Intake launch's verified inputs.
type launchIntakeSpec struct {
	program string
	cfg     intake.Config
	cfgPath string
	root    string
	token   string
}

// ensureIntake starts or recognizes the optional Intake. Recognition is the
// configured address already listening — the Intake entry itself validated
// the token at its start; the launch adds no second credential channel.
func ensureIntake(ctx context.Context, s launchIntakeSpec) *StepResult {
	listen := s.cfg.Listen
	if listen == "" {
		listen = "127.0.0.1:8788"
	}
	if dialLaunch(ctx, listen) {
		return nil // already listening; recognized, not started twice
	}
	proc, err := startLaunchService(s.program, []string{"-config", s.cfgPath},
		serviceEnv(credentialGrants{intakeToken: s.token}),
		s.root, filepath.Join(s.root, "logs", "clickvibe-intake.log"))
	if err != nil {
		return &StepResult{Status: StatusFailed,
			Detail:       "could not start clickvibe-intake: " + err.Error(),
			RecoveryHint: "check the prebuilt program and permissions, then re-run this entry"}
	}
	deadline := time.Now().Add(launchIntakeWait)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return &StepResult{Status: StatusFailed, Detail: "launch was interrupted while the Intake was starting",
				RecoveryHint: "check <root>/logs/clickvibe-intake.log, then re-run this entry"}
		}
		if proc.exited() {
			return &StepResult{Status: StatusFailed,
				Detail:       "clickvibe-intake exited during startup: " + proc.cause(),
				RecoveryHint: "fix the reported cause (typically a CV_INTAKE_TOKEN conflict), then re-run this entry"}
		}
		if dialLaunch(ctx, listen) {
			return nil
		}
		time.Sleep(launchPollInterval)
	}
	return &StepResult{Status: StatusFailed,
		Detail:       "clickvibe-intake startup outcome unknown after " + launchIntakeWait.String(),
		RecoveryHint: "check " + listen + " and <root>/logs/clickvibe-intake.log before re-running this entry"}
}
