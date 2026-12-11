package browserqa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
)

type scenario struct {
	URL     string   `json:"url,omitempty"`
	Path    string   `json:"path,omitempty"`
	Service *service `json:"service,omitempty"`
	Steps   []step   `json:"steps"`
}

type service struct {
	Command []string `json:"command"`
	Ready   string   `json:"ready"`
}

type step struct {
	Action   string  `json:"action"`
	Selector string  `json:"selector"`
	Text     *string `json:"text,omitempty"`
}

type assertion struct {
	Step    int    `json:"step"`
	Action  string `json:"action"`
	Passed  bool   `json:"passed"`
	Message string `json:"message,omitempty"`
}

type networkError struct {
	URL     string `json:"url"`
	Status  int    `json:"status,omitempty"`
	Message string `json:"message,omitempty"`
}

type browserResult struct {
	Assertions    []assertion    `json:"assertions"`
	ConsoleErrors []string       `json:"console_errors"`
	PageErrors    []string       `json:"page_errors"`
	NetworkErrors []networkError `json:"network_errors"`
	Failure       string         `json:"failure,omitempty"`
}

type report struct {
	browserResult
	Status        string `json:"status"`
	Driver        string `json:"driver"`
	Revision      string `json:"revision"`
	WorktreeDirty bool   `json:"worktree_dirty"`
	ReportPath    string `json:"report_path"`
	Screenshot    string `json:"screenshot,omitempty"`
}

type invocation struct {
	URL   string
	Steps []step
	Run   string
}

type driver interface {
	run(context.Context, invocation) (browserResult, error)
}

const help = `Usage: clickvibe-daemon browser-qa --scenario PATH [--driver playwright] [--timeout 1m]

Run from the Git worktree being verified. A scenario is one JSON object.

Existing loopback service:
  {"url":"http://127.0.0.1:4173/","steps":[{"action":"click","selector":"#go"},{"action":"expect_text","selector":"#status","text":"Done"}]}

To launch a service, replace "url" with "path":"/" and
"service":{"command":["node","qa-server.cjs"],"ready":"/healthz"}.
The foreground command receives HOST=127.0.0.1, PORT=0, and BROWSER_QA_PORT_FILE.
After binding, write the actual port atomically to that file. A 2xx readiness
response starts the browser; the CLI owns cleaning up the managed service.

Each step uses a Playwright selector. Actions are click, expect_visible,
and expect_text (exact text with flexible whitespace). Include an assertion.
Node.js, playwright ` + playwrightVersion + ` in BROWSER_QA_PLAYWRIGHT_DIR, and its matching Chromium
are required. The JSON report and screenshot stay outside Git in a private temp
directory. See docs/design/browser-qa.md in the ClickVibe repository.
`

// CLI operates as the invoking agent. It uses no daemon configuration or RPC.
func CLI(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("browser-qa", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("scenario", "", "scenario JSON")
	driverName := flags.String("driver", "playwright", "browser driver")
	timeout := flags.Duration("timeout", time.Minute, "service and browser deadline")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_, err = io.WriteString(stdout, help)
			return err
		}
		return fmt.Errorf("browser QA options: %s", diagnostic(err.Error()))
	}
	if *path == "" || flags.NArg() != 0 || *timeout <= 0 {
		return errors.New("browser QA requires --scenario PATH and a positive --timeout")
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("browser QA working directory: %w", err)
	}
	top, err := gitRead(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	revision, err := gitRead(ctx, cwd, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	dirty, err := gitRead(ctx, cwd, "status", "--porcelain")
	if err != nil {
		return err
	}
	run, err := artifactDir(top)
	if err != nil {
		return err
	}
	output := report{
		Status: "fail", Driver: diagnostic(*driverName), Revision: revision,
		WorktreeDirty: dirty != "", ReportPath: filepath.Join(run, "report.json"),
	}
	switch *driverName {
	case "playwright":
		spec, loadErr := loadScenario(*path)
		if loadErr == nil {
			output.browserResult, err = runScenario(ctx, playwright{}, spec, cwd, run)
		} else {
			err = loadErr
		}
	default:
		err = fmt.Errorf("browser QA driver %q is unavailable; use playwright", diagnostic(*driverName))
	}
	if err != nil {
		output.Failure = diagnostic(err.Error())
	}
	output.clean()
	if output.Failure == "" && len(output.ConsoleErrors)+len(output.PageErrors)+len(output.NetworkErrors) != 0 {
		output.Failure = "browser reported console, page or network errors"
	}
	if output.Failure == "" {
		output.Status = "pass"
	}
	root, err := os.OpenRoot(run)
	if err != nil {
		return fmt.Errorf("open Browser QA artifact directory: %w", err)
	}
	defer root.Close()
	if info, statErr := root.Stat("screenshot.png"); statErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
		output.Screenshot = filepath.Join(run, "screenshot.png")
	} else if output.Status == "pass" {
		output.Status, output.Failure = "fail", "Playwright did not produce a nonempty screenshot"
	}
	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Browser QA report: %w", err)
	}
	data = append(data, '\n')
	if err := root.WriteFile("report.json", data, 0o600); err != nil {
		return fmt.Errorf("write Browser QA report: %w", err)
	}
	if _, err := stdout.Write(data); err != nil {
		return fmt.Errorf("print Browser QA report: %w", err)
	}
	if output.Status != "pass" {
		return fmt.Errorf("browser QA: %s", output.Failure)
	}
	return nil
}

func gitRead(ctx context.Context, cwd string, args ...string) (string, error) {
	cmd := gitexec.Command(ctx, append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = cwd
	cmd.WaitDelay = time.Second
	var stdout, stderr clippedBuffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", commandError("read Git worktree", err, stderr.String())
	}
	return strings.TrimRight(stdout.String(), "\r\n"), nil
}

func artifactDir(worktree string) (string, error) {
	tree, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", fmt.Errorf("resolve Git worktree: %w", err)
	}
	temp, err := filepath.Abs(os.TempDir())
	if err == nil {
		temp, err = filepath.EvalSymlinks(temp)
	}
	if err != nil {
		return "", fmt.Errorf("resolve Browser QA temporary root: %w", err)
	}
	if temp == tree || strings.HasPrefix(temp, tree+string(filepath.Separator)) || tree == string(filepath.Separator) {
		return "", errors.New("Browser QA temporary directory must be outside the Git worktree; set TMPDIR")
	}
	dir, err := os.MkdirTemp(temp, "clickvibe-browser-qa-")
	if err != nil {
		return "", fmt.Errorf("make Browser QA artifact directory: %w", err)
	}
	return dir, nil
}

func loadScenario(path string) (scenario, error) {
	file, err := os.Open(path)
	if err != nil {
		return scenario{}, fmt.Errorf("open Browser QA scenario: %w", err)
	}
	defer file.Close()
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return scenario{}, fmt.Errorf("read Browser QA scenario: %w", err)
	}
	if len(data) > limit {
		return scenario{}, errors.New("Browser QA scenario exceeds 64 KiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var spec scenario
	if err := decoder.Decode(&spec); err != nil {
		return scenario{}, fmt.Errorf("parse Browser QA scenario: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return scenario{}, errors.New("Browser QA scenario must be one JSON object")
	}
	return spec, spec.validate()
}

func (spec scenario) validate() error {
	switch {
	case spec.Service == nil:
		parsed, err := url.Parse(spec.URL)
		if err != nil || !loopbackURL(parsed) || spec.Path != "" {
			return errors.New("Browser QA requires a loopback HTTP(S) url when service is omitted")
		}
	case spec.URL != "" || !localPath(spec.Path) || !localPath(spec.Service.Ready):
		return errors.New("managed Browser QA requires local path and service.ready, without url")
	case len(spec.Service.Command) == 0 || strings.TrimSpace(spec.Service.Command[0]) == "":
		return errors.New("managed Browser QA requires service.command as a nonempty argv array")
	}

	if len(spec.Steps) == 0 || len(spec.Steps) > 50 {
		return errors.New("Browser QA requires 1 to 50 steps")
	}
	assertions := 0
	for i, step := range spec.Steps {
		switch step.Action {
		case "click":
		case "expect_text", "expect_visible":
			assertions++
		default:
			return fmt.Errorf("Browser QA step %d action must be click, expect_text or expect_visible", i+1)
		}
		if strings.TrimSpace(step.Selector) == "" || (step.Action == "expect_text") != (step.Text != nil) {
			return fmt.Errorf("Browser QA step %d requires a selector; only expect_text requires text", i+1)
		}
	}
	if assertions == 0 {
		return errors.New("Browser QA requires at least one expect_text or expect_visible assertion")
	}
	return nil
}

func localPath(path string) bool {
	parsed, err := url.ParseRequestURI(path)
	return err == nil && strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") &&
		!strings.Contains(path, "\\") && parsed.Host == "" && parsed.Scheme == ""
}

func loopbackURL(parsed *url.URL) bool {
	if parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), "localhost") || net.ParseIP(parsed.Hostname()).IsLoopback()
}

func (r *report) clean() {
	// Keep empty results as arrays so machine consumers don't need to handle null.
	r.Assertions = append(make([]assertion, 0, len(r.Assertions)), r.Assertions...)
	r.ConsoleErrors = append(make([]string, 0, len(r.ConsoleErrors)), r.ConsoleErrors...)
	r.PageErrors = append(make([]string, 0, len(r.PageErrors)), r.PageErrors...)
	r.NetworkErrors = append(make([]networkError, 0, len(r.NetworkErrors)), r.NetworkErrors...)
	r.Failure = diagnostic(r.Failure)
	for i := range r.Assertions {
		r.Assertions[i].Message = diagnostic(r.Assertions[i].Message)
	}
	for i := range r.ConsoleErrors {
		r.ConsoleErrors[i] = diagnostic(r.ConsoleErrors[i])
	}
	for i := range r.PageErrors {
		r.PageErrors[i] = diagnostic(r.PageErrors[i])
	}
	for i := range r.NetworkErrors {
		r.NetworkErrors[i].URL = diagnostic(r.NetworkErrors[i].URL)
		r.NetworkErrors[i].Message = diagnostic(r.NetworkErrors[i].Message)
	}
}
