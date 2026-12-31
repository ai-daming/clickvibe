// Terminal collection of the run-scoped InitConfigInputs for the
// authorization phase (Issue #1026). After every required component is
// verified ready, the entry asks the customer — on the same terminal the
// flow uses — for the values the configuration step needs, and the result is
// attached to the AuthRequest handed to the authorization steps. Nothing
// collected here is persisted: the only durable writes remain the
// configuration files the PrepareConfig hook itself writes, and the choice
// record keeps only its existing fields.
//
// Collection rules (one authoritative order):
//  1. An existing, valid runner.json is recognized before any default is
//     collected. In join mode its connection is explicitly kept or the run
//     is cancelled — it is never silently migrated or rewritten; on resume
//     nothing is rewritten either. Its role commands are reused as
//     confirmed argv instead of being asked again. A file that exists but
//     fails to load is left to the configuration step's own report; this
//     step asks nothing that would be discarded.
//  2. A brand-new Runner uses confirmed argv from the documented examples
//     (apps/examples/runner.json for codex, runner-pi.json for pi) after the
//     customer confirms them; where no trustworthy documented default exists
//     (claude, or any declined default) the entry asks for one JSON argv
//     array per needed role. The same rule applies to a new intake.json
//     (apps/examples/intake.json). No credential is ever collected through
//     echoed input or argv: model commands are non-secret argv, and the
//     service identity prerequisite — the CLI must already be logged in
//     under the account this installation will use — is stated before any
//     command is asked. No service is started here.
//  3. A new installation names exactly one first-repository input per run:
//     the first project of an existing server.json (read through the shared
//     servercfg loader) wins; otherwise one question accepts an absolute
//     local checkout path or, for GitHub hosting, an owner/name pair for
//     the hosted API-only proof. Blank always means none: no path is ever
//     assumed from the working directory. The answer is used in this run
//     only and never written into server.json projects.
//  4. A repo-local commit identity is collected only when a local checkout
//     path was named and the customer explicitly wants one; blank keeps
//     whatever identity the repository already has. An owner/name answer
//     has no checkout, so no identity is offered for it.
//
// Join mode ends after the Runner connection and role values: it never
// names a first repository and never asks or writes a Git identity, even
// when a stale server.json exists under the install root.
package bootstrap

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/intake"
	"github.com/ai-daming/clickvibe/apps/internal/node"
	"github.com/ai-daming/clickvibe/apps/internal/servercfg"
)

// Documented example argv (apps/examples/runner.json, runner-pi.json,
// intake.json). These are the only built-in defaults; a CLI without a
// documented example has none.
var (
	documentedCodexLead     = []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}
	documentedCodexWorker   = []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}
	documentedCodexReviewer = []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "runner", "-"}
	documentedPiRole        = []string{"pi", "--provider", "zai-coding-cn", "--model", "glm-5.3-flash", "--thinking", "off", "--no-extensions", "--tools", "read,bash,edit,write,grep,find,ls", "-p"}
	documentedCodexIntake   = []string{"codex", "exec", "--skip-git-repo-check", "--sandbox", "read-only", "-"}
)

// collectInitInputs asks the customer for this run's InitConfigInputs on the
// flow's terminal. Cancellation (EOF/Ctrl+C or context) returns ErrCancelled
// and leaves nothing behind.
func (f *Flow) collectInitInputs(ctx context.Context, c *Context) (InitConfigInputs, error) {
	t := f.Term
	var in InitConfigInputs

	join := c.Choices.Mode == ModeJoin

	// Service identity prerequisite, stated once and before anything is
	// collected. Nothing is started here; the authorization step runs and
	// confirms the authorized role commands later in the flow.
	if c.Choices.NeedsModelCLI() {
		fmt.Fprintln(t.Out, "\nThe model CLI must already be logged in under the account this installation will use (the service identity).")
		fmt.Fprintln(t.Out, "This step only records the commands the services will use; it starts no service, and the authorization step later runs and confirms the authorized role commands.")
	}

	// 1. Existing runner.json first: recognize before collecting any default.
	var runnerCfg *node.Config
	runnerPath := filepath.Join(c.Root, "runner.json")
	runnerFileExists := false
	if _, err := os.Stat(runnerPath); err == nil {
		runnerFileExists = true
		cfg, loadErr := node.LoadConfig(runnerPath)
		if loadErr == nil {
			runnerCfg = &cfg
		}
	}

	// Join mode collects the Runner connection and role values and then
	// returns: no first repository and no Git identity is ever asked in
	// join mode, even when a stale server.json exists under the root.
	if join {
		switch {
		case runnerCfg != nil:
			if problem := node.ServerURLProblem(runnerCfg.Server); problem != "" {
				// Decoded but not usable as a connection: the configuration
				// step reports it and recovers, so no replacement is asked
				// here and the raw value is never printed.
				fmt.Fprintln(t.Out, "An existing runner.json is present here, but its Server address is not a usable credential-free http(s) endpoint.")
				fmt.Fprintln(t.Out, "The configuration step reports it next; nothing is asked here.")
				return in, nil
			}
			// A passing URL cannot carry credentials, a query or a fragment,
			// so scheme://host is safe to show; the raw value never is.
			choice, err := t.choose(ctx, fmt.Sprintf("An existing runner.json already connects this machine to %s.", roleSafe(safeServerHost(runnerCfg.Server))),
				[]string{"keep the existing runner.json connection (recommended)", "cancel this run and use a different install root"}, 0, "")
			if err != nil {
				return in, err
			}
			if choice != 0 {
				return in, ErrCancelled
			}
			in.RoleCommands = roleCommandsFromConfig(runnerCfg)
		case runnerFileExists:
			// The file exists but cannot be read as a runner configuration:
			// the configuration step reports it and recovers. Nothing is
			// asked here, so no collected replacement goes unused.
			fmt.Fprintln(t.Out, "An existing runner.json file is present here but could not be read as a runner configuration.")
			fmt.Fprintln(t.Out, "The configuration step reports it next; nothing is asked here.")
			return in, nil
		default:
			addr, err := askServerAddress(ctx, t)
			if err != nil {
				return in, err
			}
			in.JoinServerURL = addr
			if c.Choices.Services.Runner {
				roleCommands, err := collectRoleCommands(ctx, t, c.Choices.ModelCLI)
				if err != nil {
					return in, err
				}
				in.RoleCommands = roleCommands
			}
		}
		return in, nil
	}

	// Role commands for a brand-new Runner (join mode returned above).
	// When a runner.json exists but is not usable, the configuration step
	// reports it and never rewrites it, so no collected default would be
	// used; skip the questions in that case.
	if c.Choices.Services.Runner && len(in.RoleCommands) == 0 && runnerCfg == nil && !runnerFileExists {
		roleCommands, err := collectRoleCommands(ctx, t, c.Choices.ModelCLI)
		if err != nil {
			return in, err
		}
		in.RoleCommands = roleCommands
	}

	// Intake model for a new Intake; an existing intake.json is recognized
	// and its model reused without asking. A file that exists but is not
	// usable is left to the configuration step's report and no default is
	// collected, exactly like runner.json above.
	if !join && c.Choices.Services.Intake {
		existing := existingIntakeModel(c.Root)
		in.IntakeModel = existing
		if !intakeFileExists(c.Root) && len(existing) == 0 {
			model, err := collectIntakeModel(ctx, t, c.Choices.ModelCLI)
			if err != nil {
				return in, err
			}
			in.IntakeModel = model
		}
	}

	// 3. The one first-repository input of a new installation; join mode
	// never reaches this point.
	repo, err := collectFirstRepoPath(ctx, f, c)
	if err != nil {
		return in, err
	}
	in.FirstRepoPath = repo

	// 4. Optional repo-local commit identity, only for a named local
	// checkout and only when the customer explicitly wants one. An
	// owner/name answer (GitHub, hosted API-only proof) names no local
	// path, so no repo-local identity is offered for it.
	if in.FirstRepoPath != "" && filepath.IsAbs(in.FirstRepoPath) {
		want, err := t.confirm("Set a repo-local commit identity (user.name / user.email) for this repository? Existing identities are kept otherwise.", false)
		if err != nil {
			return in, err
		}
		if want {
			name, err := t.ask("user.name to set in this repository (for example ClickVibe Demo): ")
			if err != nil {
				return in, err
			}
			email, err := t.ask("user.email to set in this repository: ")
			if err != nil {
				return in, err
			}
			in.CommitName, in.CommitEmail = name, email
		}
	}
	return in, nil
}

// safeServerHost renders a Server address that passed ServerURLProblem as
// scheme://host only. It is called only after the shared URL rule refused
// credential-carrying values, so the rendered form never includes userinfo,
// a query or a fragment.
func safeServerHost(server string) string {
	u, err := url.Parse(server)
	if err != nil || node.ServerURLProblem(server) != "" {
		return "an address that is not shown"
	}
	return u.Scheme + "://" + u.Host
}

// askServerAddress asks one actionable question for the existing Server
// address in join mode and re-asks until the answer passes the same
// side-effect-free URL rule as node.Config.Validate (credential-free
// http(s), no query or fragment). The typed answer is never printed back:
// only the fixed refusal guidance is shown.
func askServerAddress(ctx context.Context, t *Terminal) (string, error) {
	for {
		if ctx.Err() != nil {
			return "", ErrCancelled
		}
		ans, err := t.ask("Address of the existing Server to connect this Runner to (for example http://127.0.0.1:8787): ")
		if err != nil {
			return "", err
		}
		if ans == "" {
			fmt.Fprintln(t.Out, "An address is needed to connect this Runner; answer with the Server's http(s) address.")
			continue
		}
		if problem := node.ServerURLProblem(ans); problem != "" {
			fmt.Fprintln(t.Out, "That is not a usable Server address: give http or https with a host only — no credentials, query or fragment — for example http://127.0.0.1:8787.")
			continue
		}
		return ans, nil
	}
}

// collectRoleCommands offers the documented example argv for the selected
// CLI as one confirmation, or asks for one JSON argv per role when no
// trustworthy default exists.
func collectRoleCommands(ctx context.Context, t *Terminal, cli string) (map[string][]string, error) {
	lead, worker, reviewer, known := documentedRoleDefaults(cli)
	if known {
		fmt.Fprintln(t.Out, fmt.Sprintf("Default %s commands from the documented examples:", cli))
		fmt.Fprintf(t.Out, "  lead:     %s\n", strings.Join(lead, " "))
		fmt.Fprintf(t.Out, "  worker:   %s\n", strings.Join(worker, " "))
		fmt.Fprintf(t.Out, "  reviewer: %s\n", strings.Join(reviewer, " "))
		want, err := t.confirm("Use these commands for runner.json?", true)
		if err != nil {
			return nil, err
		}
		if want {
			return map[string][]string{"lead": lead, "worker": worker, "reviewer": reviewer}, nil
		}
	} else {
		fmt.Fprintf(t.Out, "No documented example command exists for the selected CLI %q; each role needs its command.\n", cli)
	}
	out := map[string][]string{}
	for _, role := range []string{"lead", "worker", "reviewer"} {
		argv, err := askJSONArgv(ctx, t, role)
		if err != nil {
			return nil, err
		}
		out[role] = argv
	}
	return out, nil
}

// documentedRoleDefaults returns the documented example argv for cli, if a
// trustworthy documented default exists.
func documentedRoleDefaults(cli string) (lead, worker, reviewer []string, known bool) {
	switch cli {
	case "codex":
		return documentedCodexLead, documentedCodexWorker, documentedCodexReviewer, true
	case "pi":
		return documentedPiRole, documentedPiRole, documentedPiRole, true
	}
	return nil, nil, nil, false
}

// collectIntakeModel offers the documented example intake model for codex or
// asks for one JSON argv.
func collectIntakeModel(ctx context.Context, t *Terminal, cli string) ([]string, error) {
	if cli == "codex" {
		fmt.Fprintln(t.Out, fmt.Sprintf("Default intake model from the documented example: %s", strings.Join(documentedCodexIntake, " ")))
		want, err := t.confirm("Use this model command for intake.json?", true)
		if err != nil {
			return nil, err
		}
		if want {
			return documentedCodexIntake, nil
		}
	} else {
		fmt.Fprintf(t.Out, "No documented example intake model exists for the selected CLI %q.\n", cli)
	}
	return askJSONArgv(ctx, t, "intake model")
}

// askJSONArgv asks one actionable question for a command as a JSON array of
// strings and re-asks until the answer parses into a usable argv. The value
// is ordinary command argv, never a credential; if the customer's answer
// contains something that looks like a token assignment the entry still
// refuses to repeat it back and asks again without echoing it.
func askJSONArgv(ctx context.Context, t *Terminal, what string) ([]string, error) {
	fmt.Fprintf(t.Out, "Enter the %s command as a JSON array of strings, for example [\"codex\",\"exec\",\"--skip-git-repo-check\",\"--sandbox\",\"runner\",\"-\"]: ", what)
	for {
		if ctx.Err() != nil {
			return nil, ErrCancelled
		}
		ans, err := t.ask("")
		if err != nil {
			return nil, err
		}
		var argv []string
		if err := json.Unmarshal([]byte(ans), &argv); err != nil || len(argv) == 0 || argv[0] == "" {
			fmt.Fprintln(t.Out, "That is not a usable JSON array of strings with a non-empty first item; enter the command again as a JSON array.")
			continue
		}
		secret := false
		for _, a := range argv {
			if looksLikeSecret(a) {
				secret = true
				break
			}
		}
		if secret {
			fmt.Fprintln(t.Out, "Commands must not carry credentials; keep tokens in the CLI's own login and enter the command without them.")
			continue
		}
		return argv, nil
	}
}

// looksLikeSecret reports whether a single argv item carries what looks like
// an inline credential assignment or an embedded secret URL userinfo.
func looksLikeSecret(item string) bool {
	lower := strings.ToLower(item)
	for _, key := range []string{"token=", "password=", "apikey=", "api_key=", "secret=", "authorization:"} {
		if strings.Contains(lower, key) {
			return true
		}
	}
	u, err := url.Parse(item)
	return err == nil && u.User != nil && u.User.String() != ""
}

// roleCommandsFromConfig copies an existing runner.json's role commands as
// confirmed argv; slices are copied so later edits cannot alias the parsed
// configuration.
func roleCommandsFromConfig(cfg *node.Config) map[string][]string {
	copyArgv := func(a []string) []string {
		out := make([]string, len(a))
		copy(out, a)
		return out
	}
	return map[string][]string{
		"lead":     copyArgv(cfg.Models.Lead),
		"worker":   copyArgv(cfg.Models.Worker),
		"reviewer": copyArgv(cfg.Models.Reviewer),
	}
}

// existingIntakeModel reads the model command of an existing intake.json
// through the shared Intake loader. A missing file yields nil; a file that
// exists but is not usable is left to the configuration step's report and
// also yields nil, so nothing collected here would be discarded.
// intakeFileExists reports whether an intake.json file is present.
func intakeFileExists(root string) bool {
	_, err := os.Stat(filepath.Join(root, "intake.json"))
	return err == nil
}

func existingIntakeModel(root string) []string {
	cfg, err := intake.LoadConfig(filepath.Join(root, "intake.json"))
	if err != nil || len(cfg.Model) == 0 {
		return nil
	}
	out := make([]string, len(cfg.Model))
	copy(out, cfg.Model)
	return out
}

// collectFirstRepoPath resolves the one first-repository input of a new
// installation: the first project of an existing server.json wins (read
// through the shared servercfg loader); otherwise one prompt accepts an
// absolute local checkout path or, for GitHub hosting, an owner/name pair
// for the hosted API-only proof (the access step proves the actual pull
// only with a checkout). Blank always means none: no path is ever assumed
// from the working directory, so no convenience default is collected
// unrequested. The answer stays in this run's inputs and is never
// persisted.
func collectFirstRepoPath(ctx context.Context, f *Flow, c *Context) (string, error) {
	if cfg, err := servercfg.Load(filepath.Join(c.Root, "server.json")); err == nil && len(cfg.Projects) > 0 {
		return cfg.Projects[0].Path, nil
	}
	if ctx.Err() != nil {
		return "", ErrCancelled
	}
	github := c.Choices.Hosting == HostingGitHub
	label := "First repository for this run, used for the repo-local commit identity and the access check"
	if github {
		label += " (absolute local checkout path, or owner/name for the hosted API-only proof"
	} else {
		label += " (absolute local checkout path"
	}
	label += "; blank = none): "
	for {
		ans, err := f.Term.ask(label)
		if err != nil {
			// EOF/cancellation: leave the input unset and stop the run.
			return "", err
		}
		if ans == "" {
			return "", nil
		}
		if github && ownerNamePattern.MatchString(ans) {
			return ans, nil
		}
		if !filepath.IsAbs(ans) {
			if github {
				fmt.Fprintln(f.Term.Out, "Please give an absolute local checkout path, or owner/name for the hosted API-only proof (paths must not use ~ or $HOME).")
			} else {
				fmt.Fprintln(f.Term.Out, "Please give an absolute local path (paths must not use ~ or $HOME).")
			}
			continue
		}
		return ans, nil
	}
}
