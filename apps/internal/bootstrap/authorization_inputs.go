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
//  3. One first-repository input per run serves commit identity and the
//     later access step: the first project of an existing server.json (read
//     through the shared servercfg loader) wins; otherwise one question
//     accepts a local repository path (blank = none). The answer is used in
//     this run only and never written into server.json projects.
//  4. A repo-local commit identity is collected only when a checkout was
//     selected and the customer explicitly wants one; blank keeps whatever
//     identity the repository already has.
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
	documentedCodexWorker   = []string{"codex", "exec", "--sandbox", "runner", "-"}
	documentedCodexReviewer = []string{"codex", "exec", "--sandbox", "runner", "-"}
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
	// collected. Nothing is started and no model call is made here.
	if c.Choices.NeedsModelCLI() {
		fmt.Fprintln(t.Out, "\nThe model CLI must already be logged in under the account this installation will use (the service identity).")
		fmt.Fprintln(t.Out, "This entry never starts a service or runs a model call; it only records the commands the services will use.")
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

	// Join mode: keep the existing connection explicitly, or cancel. No URL
	// question when runner.json already exists — the configuration step
	// recognizes it and reports a mismatch with any later confirmed address.
	if join {
		if runnerCfg != nil {
			choice, err := t.choose(ctx, fmt.Sprintf("An existing runner.json already connects this machine to %s.", runnerCfg.Server),
				[]string{"keep the existing runner.json connection (recommended)", "cancel this run and use a different install root"}, 0, "")
			if err != nil {
				return in, err
			}
			if choice != 0 {
				return in, ErrCancelled
			}
			in.RoleCommands = roleCommandsFromConfig(runnerCfg)
		} else {
			addr, err := askServerAddress(ctx, t)
			if err != nil {
				return in, err
			}
			in.JoinServerURL = addr
		}
	}

	// Role commands for a brand-new Runner (join mode with an existing
	// runner.json already has them; no file or a not-yet-usable file is
	// handled by the configuration step).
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

	// 3. One first-repository input for this run.
	repo, err := collectFirstRepoPath(ctx, f, c)
	if err != nil {
		return in, err
	}
	in.FirstRepoPath = repo

	// 4. Optional repo-local commit identity, only for a selected checkout
	// and only when the customer explicitly wants one.
	if in.FirstRepoPath != "" {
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

// askServerAddress asks one actionable question for the existing Server
// address in join mode and re-asks until the answer parses as an http(s)
// endpoint. The address itself is not a credential and is echoed back in the
// confirmation of the customer's own input.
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
		u, err := url.Parse(ans)
		if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			fmt.Fprintln(t.Out, "That is not a usable http(s) address; include the scheme and host, for example http://127.0.0.1:8787.")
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
	fmt.Fprintf(t.Out, "Enter the %s command as a JSON array of strings, for example [\"codex\",\"exec\",\"--sandbox\",\"runner\",\"-\"]: ", what)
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

// collectFirstRepoPath resolves the one first-repository input of this run:
// the first project of an existing server.json wins (read through the shared
// servercfg loader); otherwise one question accepts a local repository path,
// with the current directory offered as the default when it is a checkout.
// The answer stays in this run's inputs and is never persisted.
func collectFirstRepoPath(ctx context.Context, f *Flow, c *Context) (string, error) {
	if cfg, err := servercfg.Load(filepath.Join(c.Root, "server.json")); err == nil && len(cfg.Projects) > 0 {
		return cfg.Projects[0].Path, nil
	}
	if ctx.Err() != nil {
		return "", ErrCancelled
	}
	def := ""
	if isGitCheckout(f.CWD) {
		def = f.CWD
	}
	label := "First repository for this run, used for the repo-local commit identity and the access check (absolute local path"
	if def != "" {
		label += fmt.Sprintf(", press Enter for %s", def)
	}
	label += "; blank = none): "
	for {
		ans, err := f.Term.ask(label)
		if err != nil {
			// EOF/cancellation: leave the input unset and stop the run.
			return "", err
		}
		if ans == "" {
			return def, nil
		}
		if !filepath.IsAbs(ans) {
			fmt.Fprintln(f.Term.Out, "Please give an absolute local path (JSON paths must not use ~ or $HOME).")
			continue
		}
		return ans, nil
	}
}

// isGitCheckout reports whether dir contains a Git repository marker.
func isGitCheckout(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil && (fi.IsDir() || fi.Mode().IsRegular())
}
