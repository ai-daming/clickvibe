// The no-argument interactive entry: confirm the install root, recognize or
// ask for the customer's choices, save only those choices, and show the live
// checks. Ctrl+C (context cancellation), EOF on a closed console or an
// explicit quit stop the run where it is; re-running resumes, because every
// step is re-checked from the filesystem.
package bootstrap

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// ErrCancelled reports that the customer exited the flow; choices confirmed
// so far are kept on disk and the next run resumes from them.
var ErrCancelled = errors.New("bootstrap: cancelled")

// Terminal is the minimal line-based interaction the entry uses.
type Terminal struct {
	In        *bufio.Scanner
	Out       io.Writer
	Prompt    string
	cancelled bool
}

// NewTerminal wraps the process's input/output for the line-based flow.
func NewTerminal(in io.Reader, out io.Writer) *Terminal {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return &Terminal{In: sc, Out: out, Prompt: "> "}
}

// ask prints label and reads one line. EOF (closed console) is cancellation.
func (t *Terminal) ask(label string) (string, error) {
	fmt.Fprint(t.Out, label)
	if !t.In.Scan() {
		fmt.Fprintln(t.Out)
		if err := t.In.Err(); err != nil {
			return "", err
		}
		t.cancelled = true
		return "", ErrCancelled
	}
	return strings.TrimSpace(t.In.Text()), nil
}

// wasCancelled reports whether an earlier prompt on this terminal ended on a
// closed console/EOF (ErrCancelled). It stays run-scoped and is reset by
// Flow.Run; the post-ready wiring uses it to map an entry that turned that
// cancellation into a StepResult back to an interrupted exit instead of a
// needs-action failure.
func (t *Terminal) wasCancelled() bool { return t.cancelled }

// confirm asks a yes/no question; the default answer is returned on a blank
// line. EOF is cancellation.
func (t *Terminal) confirm(label string, def bool) (bool, error) {
	hint := "y/N"
	if def {
		hint = "Y/n"
	}
	for {
		ans, err := t.ask(fmt.Sprintf("%s [%s] ", label, hint))
		if err != nil {
			return false, err
		}
		switch strings.ToLower(ans) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		fmt.Fprintln(t.Out, "Please answer y or n.")
	}
}

// choose prints numbered options and returns the selected index. A blank
// line selects def (the numbered default). The quit word (q) cancels.
func (t *Terminal) choose(ctx context.Context, title string, options []string, def int, quit string) (int, error) {
	if len(options) == 0 {
		return 0, errors.New("bootstrap: no options")
	}
	if ctx.Err() != nil {
		return -1, ErrCancelled
	}
	fmt.Fprintln(t.Out, title)
	for i, opt := range options {
		mark := " "
		if i == def {
			mark = "*"
		}
		fmt.Fprintf(t.Out, "  %s %d) %s\n", mark, i+1, opt)
	}
	for {
		ans, err := t.ask(fmt.Sprintf("Choose [%d]: ", def+1))
		if err != nil {
			return -1, err
		}
		if quit != "" && strings.EqualFold(ans, quit) {
			t.cancelled = true
			return -1, ErrCancelled
		}
		if ans == "" {
			return def, nil
		}
		for i := range options {
			if ans == fmt.Sprint(i+1) {
				return i, nil
			}
		}
		fmt.Fprintf(t.Out, "Enter a number from 1 to %d.\n", len(options))
	}
}

// Flow is one interactive run.
type Flow struct {
	Term      *Terminal
	Hooks     Hooks
	Auth      Authorization    // post-readiness authorization phase; zero value keeps component-only behavior
	PostReady PostReadyEntries // first-import and launch entries (Issue #1028); nil entries report unimplemented
	CWD       string           // working directory the entry was started in (default root)
	CheckOnly bool             // show live checks and options only, without saving or preparing

	// AuthResults is the last run's authorization results (nil when the
	// phase did not run). It is run-scoped and never persisted.
	AuthResults []AuthResult
	// PostReadyResults is the last run's post-ready outcomes in call order
	// (empty when the phase did not run). It is run-scoped and never
	// persisted.
	PostReadyResults []PostReadyResult

	// resumedChoices records that this run reused a choice record from an
	// earlier run rather than choosing fresh. It stays run-scoped and lets
	// the post-ready phase distinguish recovery of an already imported
	// project from a fresh first import.
	resumedChoices bool
}

// Run walks the entry: root -> choices -> live checks -> optional prepare.
// It returns the results of the last stage it ran (check only when the
// customer exits early). ErrCancelled is returned as a value, not an error
// message: the caller decides the exit code and prints the resume note.
func (f *Flow) Run(ctx context.Context) ([]CheckResult, error) {
	f.AuthResults = nil
	f.PostReadyResults = nil
	f.resumedChoices = false
	if f.Term != nil {
		f.Term.cancelled = false
	}
	t := f.Term
	fmt.Fprintln(t.Out, "ClickVibe initialization (runs before any service starts)")
	fmt.Fprintf(t.Out, "This machine: %s\n", HostOSArch())

	root, choices, resumed, err := f.resolveRoot(ctx)
	if err != nil {
		return nil, err
	}
	f.resumedChoices = resumed
	if !resumed {
		choices, err = f.chooseFlow(ctx)
		if err != nil {
			return nil, err
		}
		if !f.CheckOnly {
			if err := SaveChoices(root, choices); err != nil {
				return nil, err
			}
		}
	}
	fctx := NewContext(root, choices)
	fmt.Fprintf(t.Out, "\nInstall root: %s\nPrograms: %s\n", fctx.Root, fctx.BinDir)
	fmt.Fprint(t.Out, FormatChoices(choices))

	results := f.Hooks.Run(ctx, RunRequest{Context: fctx, Stage: StageCheck})
	fmt.Fprintln(t.Out, "\nChecks:")
	state := writeReport(t.Out, fctx.Root, results, f.Auth.configured() && !f.CheckOnly)
	if state == RecoveryReady {
		if err := f.componentsReady(ctx, fctx, results, false); err != nil {
			return results, err
		}
	}
	if f.CheckOnly || state != RecoveryNeedsAction || ctx.Err() != nil {
		return results, nil
	}
	// Installation (network downloads, writes beyond the choice record)
	// never happens by accident: an explicit yes is required, so a blank
	// answer or a closed console only declines and leaves the choices saved.
	do, err := t.confirm("Prepare the components marked missing or failed now? (downloads and writes happen only on an explicit yes)", false)
	if err != nil {
		return results, err
	}
	if !do {
		fmt.Fprintln(t.Out, "Choices are saved. Re-run this entry from the same directory to check or prepare again.")
		return results, nil
	}
	prepared := f.Hooks.Run(ctx, RunRequest{Context: fctx, Stage: StagePrepare})
	fmt.Fprintln(t.Out, "\nAfter prepare:")
	state = writeReport(t.Out, fctx.Root, prepared, f.Auth.configured() && !f.CheckOnly)
	if state == RecoveryReady {
		if err := f.componentsReady(ctx, fctx, prepared, true); err != nil {
			return prepared, err
		}
	}
	return prepared, nil
}

// resolveRoot confirms the install root and returns the saved choices when
// an earlier run under it already recorded them. The current directory is
// the default; the customer may type another path instead.
func (f *Flow) resolveRoot(ctx context.Context) (string, Choices, bool, error) {
	t := f.Term
	cwd := f.CWD
	if cwd == "" {
		var err error
		if cwd, err = os.Getwd(); err != nil {
			return "", Choices{}, false, fmt.Errorf("bootstrap: cannot determine the current directory: %w", err)
		}
	}
	layout := Recognize(cwd)
	fmt.Fprintf(t.Out, "Install root: current directory %s\n", layout.Root)
	if layout.Isolated() {
		fmt.Fprintln(t.Out, "This looks like the downloaded artifact directory itself: the programs sit here and no configuration or earlier run exists yet.")
		fmt.Fprintln(t.Out, "Enter an install directory to use instead, or press Enter to install into this directory.")
	} else if layout.Known() {
		fmt.Fprintln(t.Out, "Recognized here: "+strings.Join(recognizedName(layout), ", ")+".")
	} else {
		fmt.Fprintln(t.Out, "Enter another install directory, or press Enter to use this directory.")
	}
	for {
		answer, err := t.ask("Install directory (Enter = " + layout.Root + "): ")
		if err != nil {
			return "", Choices{}, false, err
		}
		root := layout.Root
		if answer != "" {
			if root, err = ParseInstallDir(answer, cwd); err != nil {
				fmt.Fprintf(t.Out, "Cannot use that path: %v\n", err)
				continue
			}
		}
		choices, state, lerr := LoadChoices(root)
		switch state {
		case RecordAbsent:
			return root, Choices{}, false, nil
		case RecordPresent:
			fmt.Fprintf(t.Out, "An earlier run in %s recorded:\n%s", root, FormatChoices(choices))
			reuse, cerr := t.confirm("Re-check with these choices?", true)
			if cerr != nil {
				return "", Choices{}, false, cerr
			}
			if reuse {
				return root, choices, true, nil
			}
			return root, Choices{}, false, nil
		default:
			fmt.Fprintf(t.Out, "An earlier choice record in %s is not usable (%v).\n", root, lerr)
			replace, cerr := t.confirm("Replace it with new choices?", false)
			if cerr != nil {
				return "", Choices{}, false, cerr
			}
			if !replace {
				fmt.Fprintln(t.Out, "Fix or remove "+StatePath(root)+" first, or choose another directory.")
				continue
			}
			return root, Choices{}, false, nil
		}
	}
}

func recognizedName(l RecognizedLayout) []string {
	var names []string
	if l.ChoiceFile {
		names = append(names, StateFileName)
	}
	if l.ConfigFile {
		names = append(names, "service configuration")
	}
	if len(l.Programs) > 0 {
		names = append(names, "programs")
	}
	return names
}

// chooseFlow asks the choices in order: mode, then services, hosting and model
// CLI only where they apply. q at any step cancels without saving.
func (f *Flow) chooseFlow(ctx context.Context) (Choices, error) {
	t := f.Term
	var c Choices
	modeIdx, err := t.choose(ctx, "What is this machine doing?", []string{
		"New installation on this machine (Server, Runner and/or optional Intake)",
		"Join an existing Server (installs only a local Runner)",
	}, 0, "q")
	if err != nil {
		return c, err
	}
	if modeIdx == 1 {
		c.Mode = ModeJoin
		c.Services = JoinServices
	} else {
		c.Mode = ModeNew
		services, err := f.chooseServices(ctx)
		if err != nil {
			return c, err
		}
		c.Services = services
	}
	if c.Mode == ModeNew && (c.Services.Server || c.Services.Runner || c.Services.Intake) {
		hostingIdx, err := t.choose(ctx, "Where are the project repositories hosted?", []string{
			"On this machine (local Git repositories)",
			"GitHub (needs a hosting client such as gh)",
		}, 0, "q")
		if err != nil {
			return c, err
		}
		if hostingIdx == 1 {
			c.Hosting = HostingGitHub
		} else {
			c.Hosting = HostingLocal
		}
	}
	if c.NeedsModelCLI() {
		idx, err := t.choose(ctx, "Which model CLI will the selected services use? (account login is configured later)", ModelCLIs, 0, "q")
		if err != nil {
			return c, err
		}
		c.ModelCLI = ModelCLIs[idx]
	}
	if err := c.Valid(); err != nil {
		return c, err
	}
	return c, nil
}

// chooseServices asks which services a new installation includes. A blank
// answer accepts Server and Runner with Intake off.
func (f *Flow) chooseServices(ctx context.Context) (ServiceSet, error) {
	t := f.Term
	var s ServiceSet
	var err error
	if s.Server, err = t.confirm("Include the Server (Web Console and Feishu integration)?", true); err != nil {
		return s, err
	}
	if s.Runner, err = t.confirm("Include the Runner (claims work and runs teams on this machine)?", true); err != nil {
		return s, err
	}
	if s.Intake, err = t.confirm("Include the optional Intake (pre-issue requirement discussion)?", false); err != nil {
		return s, err
	}
	if s.Empty() {
		fmt.Fprintln(t.Out, "Select at least one service.")
		return f.chooseServices(ctx)
	}
	return s, nil
}
