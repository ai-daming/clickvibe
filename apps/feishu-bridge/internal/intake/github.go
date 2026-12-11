package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/ghcli"
)

// IssueRef identifies one GitHub issue.
type IssueRef struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	// State reflects gh's raw wire casing ("OPEN"/"CLOSED", compared
	// case-insensitively); empty means unknown. It is optional so existing
	// callers and stored JSON keep working.
	State string `json:"state,omitempty"`
	// Body is the raw multi-line issue text when known; empty means unknown.
	// It is optional so existing callers and stored JSON keep working.
	Body string `json:"body,omitempty"`
}

// CreateIssueRequest is the payload for a new issue.
type CreateIssueRequest struct {
	Title string
	Body  string
}

// GitHub is the narrow GitHub access interface used by the service. All
// implementations must be bounded, typed and offline-fakeable; no real
// network calls happen in tests. The attachment-upload capability
// (GitHubAttachments) is part of the same surface: orchestration code must
// depend on this interface, never on the concrete *GH.
type GitHub interface {
	GitHubAttachments
	ListOpenIssues(ctx context.Context, ghConfigDir, repo string) ([]IssueRef, error)
	GetIssue(ctx context.Context, ghConfigDir, repo string, number int) (IssueRef, error)
	CreateIssue(ctx context.Context, ghConfigDir, repo string, in CreateIssueRequest) (IssueRef, error)
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*$`)

var (
	diagnosticURL        = regexp.MustCompile(`(?i)(?:https?|socks5h?)://[^\s"'<>]+`)
	diagnosticToken      = regexp.MustCompile(`(?i)\b(?:(?:gh[pousr]|github_pat)_[a-z0-9_]+|(?:bearer|basic)\s+[a-z0-9._~+/=-]+)`)
	diagnosticAssignment = regexp.MustCompile(`(?i)\b(?:authorization|cookie|[a-z0-9_-]*(?:token|secret|password|api[_-]?key))\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^\s,;]+)`)
)

// envPrefixes that would make gh fall back to generic user credentials or
// ambient git/github behaviour; they are all replaced deterministically so
// only explicitly configured values are visible to the child process.
var ghAmbientEnvPrefixes = []string{"GH_", "GITHUB_", "GIT_"}

// GH runs the GitHub CLI (`gh`) with per-route GH_CONFIG_DIR, bounded stdout
// and typed JSON validation. It never shells out through a shell.
type GH struct {
	// Bin overrides the gh binary (tests inject a fake via PATH).
	Bin string
	// Timeout bounds every subprocess call (default 60s).
	Timeout time.Duration
	// MaxOutput bounds stdout/stderr captured per call (default 1MB).
	MaxOutput int64
}

// NewGH returns a GitHub implementation backed by the gh CLI.
func NewGH() *GH {
	return &GH{Bin: "gh", Timeout: 60 * time.Second, MaxOutput: 1 << 20}
}

// env builds the child environment deterministically:
//
//   - every ambient GH_*/GITHUB_*/GIT_* variable is dropped (no fallback to
//     ambient keys, hosts, repos, enterprise endpoints or git prompting);
//   - for the default route (cfgDir == "") a token from the ambient
//     environment is preserved so gh can still authenticate, matching the
//     credential behaviour the original configuration allowed;
//   - for a route-specific cfgDir no ambient credential fallback exists at
//     all: only GH_CONFIG_DIR points at the route's keyring;
//   - non-interactive gates are always set explicitly.
func (g *GH) env(cfgDir string) []string {
	out := make([]string, 0, 24)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if isAmbientGHEnv(name) {
			// Default route keeps a token only if ambient env provided one;
			// routed configs must never inherit ambient credentials.
			if cfgDir == "" && (name == "GH_TOKEN" || name == "GITHUB_TOKEN") {
				// keep
			} else {
				continue
			}
		}
		out = append(out, kv)
	}
	if cfgDir != "" {
		out = append(out, "GH_CONFIG_DIR="+cfgDir)
	}
	return append(out, ghNonInteractiveEnv()...)
}

func isAmbientGHEnv(name string) bool {
	for _, p := range ghAmbientEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// runBin resolves the binary without mutating the receiver, so concurrent
// calls never race on the Bin fallback.
func (g *GH) runBin() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "gh"
}

// safeDir returns a directory outside any user worktree for cmd.Dir so the
// child process never picks up repo-local git config or hooks.
func safeDir() string {
	return os.TempDir()
}

func (g *GH) run(ctx context.Context, cfgDir string, args ...string) ([]byte, error) {
	return g.runStdin(ctx, cfgDir, nil, args...)
}

// ghNonInteractiveEnv is the deterministic non-interactive gate set shared
// by every gh child process.
func ghNonInteractiveEnv() []string {
	return []string{
		"GH_PROMPT_DISABLED=1",
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_SPINNER_DISABLED=1",
		"GH_PAGER=cat",
		"GH_FORCE_TTY=0",
		"NO_COLOR=1",
		"TERM=dumb",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=echo",
		"GH_TOKEN_PLACEHOLDER_NEVER_SET=1",
	}
}

// runStdin runs gh with bounded capture and optional stdin payload (used to
// pass issue bodies without leaking them into the process argv).
func (g *GH) runStdin(ctx context.Context, cfgDir string, stdin []byte, args ...string) ([]byte, error) {
	stdout, stderr, runErr := g.runCapture(ctx, g.env(cfgDir), stdin, args...)
	if runErr == nil {
		return []byte(stdout), nil
	}
	if ghTerminal(runErr) {
		return nil, runErr
	}
	return nil, ghProcessError(args[0], stderr, runErr)
}

// ghTerminalError marks subprocess failures runCapture has already rendered
// final (output limit, cancellation, timeout); failure classifiers must not
// reinterpret them.
type ghTerminalError struct{ err error }

func (e *ghTerminalError) Error() string { return e.err.Error() }
func (e *ghTerminalError) Unwrap() error { return e.err }

func ghTerminal(err error) bool {
	var t *ghTerminalError
	return errors.As(err, &t)
}

// runCapture is the single subprocess engine for every gh child: the given
// environment, bounded stdout/stderr capture via limitedBuffer, a temp dir
// outside any worktree, no inherited tty, and per-call deadline handling.
// It returns the captured streams and err: nil on clean exit; a terminal
// *ghTerminalError (output limit, ctx cancellation, per-call timeout); or
// the raw process error (*exec.ExitError, exec.Error, …) for callers that
// classify failures with stream context.
func (g *GH) runCapture(ctx context.Context, env []string, stdin []byte, args ...string) (stdout, stderr string, err error) {
	bin := g.runBin()
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	max := g.MaxOutput
	if max <= 0 {
		max = 1 << 20
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := ghcli.Command(cctx, bin, env, 2*time.Second, args...)
	cmd.Dir = safeDir()
	var stdoutBuf, stderrBuf limitedBuffer
	stdoutBuf.limit = max
	stderrBuf.limit = max
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	} else {
		cmd.Stdin = nil // never inherit an interactive tty
	}
	runErr := cmd.Run()
	stdout, stderr = stdoutBuf.String(), stderrBuf.String()
	if stdoutBuf.limitExceeded || stderrBuf.limitExceeded {
		detail := ""
		if stderrBuf.limitExceeded {
			detail = ghTruncatedDiagnostic(stderr)
		} else {
			detail = ghDiagnostic(stderr)
		}
		if detail == "" {
			detail = "no complete diagnostic on stderr"
		}
		return stdout, stderr, &ghTerminalError{fmt.Errorf("gh %s: output exceeded %d bytes: %s", args[0], max, detail)}
	}
	if ctx.Err() != nil {
		// Parent cancellation keeps the retained (redacted, single-line)
		// stderr diagnostic and wraps ctx.Err() so errors.Is still matches
		// for callers; a bare context error must not erase the evidence.
		detail := ghDiagnostic(stderr)
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return stdout, stderr, &ghTerminalError{fmt.Errorf("gh %s: %w: %s", args[0], ctx.Err(), detail)}
	}
	if cctx.Err() == context.DeadlineExceeded {
		detail := ghDiagnostic(stderr)
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return stdout, stderr, &ghTerminalError{fmt.Errorf("gh %s: timeout after %s: %s", args[0], timeout, detail)}
	}
	return stdout, stderr, runErr
}

// ghProcessError turns a raw process error into a single redacted bounded
// failure preserving the cause: the stderr diagnostic for normal non-zero
// exits, the signal for signal termination, the exec failure otherwise.
func ghProcessError(op, stderr string, runErr error) error {
	var ee *exec.ExitError
	if errors.As(runErr, &ee) {
		if ee.ExitCode() < 0 {
			// Signal-terminated: keep both the terminal reason and the
			// retained stderr diagnostic, redacted and single-line.
			sig := ghDiagnostic(ee.String())
			detail := ghDiagnostic(stderr)
			if detail == "" {
				return fmt.Errorf("gh %s: command killed (%s): no diagnostic on stderr", op, sig)
			}
			return fmt.Errorf("gh %s: command killed (%s): %s", op, sig, detail)
		}
		detail := ghDiagnostic(stderr)
		if detail == "" {
			detail = "no diagnostic on stderr"
		}
		return fmt.Errorf("gh %s: command failed (exit %d): %s", op, ee.ExitCode(), detail)
	}
	return fmt.Errorf("gh %s: command failed: %s", op, ghDiagnostic(runErr.Error()))
}

type limitedBuffer struct {
	b             []byte
	limit         int64
	limitExceeded bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if int64(len(l.b))+int64(len(p)) > l.limit {
		l.limitExceeded = true
		// Retain the leading bytes even when a single write blows past the
		// limit, so a safe stderr prefix survives for diagnostics; the
		// truncated tail is sanitized (incomplete trailing line dropped via
		// ghTruncatedDiagnostic) before it can reach any rendered error.
		if room := l.limit - int64(len(l.b)); room > 0 {
			l.b = append(l.b, p[:room]...)
			return int(room), io.ErrShortWrite
		}
		return 0, io.ErrShortWrite
	}
	l.b = append(l.b, p...)
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.b) }

// ghTruncatedDiagnostic renders a single-line redacted diagnostic from
// output that was captured only up to a hard byte limit. Everything after
// the last newline (the incomplete trailing line, cut mid-stream by the
// limit) is dropped before redaction so a secret split at the truncation
// boundary can never be partially rendered; when no complete line was
// captured, nothing is rendered at all.
func ghTruncatedDiagnostic(detail string) string {
	if i := strings.LastIndexByte(detail, '\n'); i >= 0 {
		detail = detail[:i+1]
	} else {
		detail = ""
	}
	return ghDiagnostic(detail)
}

func ghDiagnostic(detail string) string {
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN"} {
		if secret := os.Getenv(key); secret != "" {
			detail = strings.ReplaceAll(detail, secret, "[REDACTED]")
		}
	}
	detail = diagnosticURL.ReplaceAllString(detail, "[URL]")
	detail = diagnosticToken.ReplaceAllString(detail, "[REDACTED]")
	detail = diagnosticAssignment.ReplaceAllString(detail, "[REDACTED]")
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
	detail = strings.Join(strings.Fields(detail), " ")
	const maxRunes = 240
	if runes := []rune(detail); len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return detail
}

func lastLine(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\x00", ""))
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 200 {
		s = s[len(s)-200:]
	}
	return s
}

func validRepo(repo string) error {
	if !repoRe.MatchString(repo) {
		return fmt.Errorf("invalid repo id %q", repo)
	}
	return nil
}

func issueKey(repo string, number int) string {
	return fmt.Sprintf("%s#%d", repo, number)
}

// validIssueURL checks that url is exactly an issue URL of the given repo.
// The issue number is unconstrained (0).
func validIssueURL(repo string, raw string) error {
	_, err := validateIssueURL(repo, raw, 0)
	return err
}

// validateIssueURL strictly validates that raw is
// https://github.com/<owner>/<repo>/issues/<n> where owner/repo match repo
// case-insensitively and n matches number (any positive number when number
// is 0). Pull request URLs, encoded paths, credentials, query strings and
// fragments are always rejected.
func validateIssueURL(repo, raw string, number int) (int, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid issue url")
	}
	if u.Scheme != "https" {
		return 0, fmt.Errorf("unexpected issue url scheme")
	}
	if !strings.EqualFold(u.Host, "github.com") || u.Host != "github.com" {
		return 0, fmt.Errorf("unexpected issue url host")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return 0, fmt.Errorf("unexpected issue url components")
	}
	// Reject any percent-encoding in the path (encoded slashes, spaces,
	// traversal tricks): real issue URLs never contain escapes.
	if u.RawPath != "" {
		return 0, fmt.Errorf("unexpected issue url encoding")
	}
	segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(segs) != 4 || segs[2] != "issues" {
		return 0, fmt.Errorf("not an issue url")
	}
	owner, _, _ := strings.Cut(repo, "/")
	wantRepo := repo[len(owner)+1:]
	if !strings.EqualFold(segs[0], owner) || !strings.EqualFold(segs[1], wantRepo) {
		return 0, fmt.Errorf("issue url does not match repo")
	}
	n, err := strconv.Atoi(segs[3])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid issue number in url")
	}
	if number != 0 && n != number {
		return 0, fmt.Errorf("issue url number %d does not match %d", n, number)
	}
	return n, nil
}

// parseIssueList decodes and fully validates a bounded issue list for repo.
func parseIssueList(repo string, data []byte) ([]IssueRef, error) {
	var out []IssueRef
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("gh issue list: invalid json")
	}
	for i := range out {
		r := &out[i]
		if r.Number <= 0 {
			return nil, fmt.Errorf("gh issue list: invalid issue entry")
		}
		if _, err := validateIssueURL(repo, r.URL, r.Number); err != nil {
			return nil, fmt.Errorf("gh issue list: invalid issue entry")
		}
		if r.State != "" && !strings.EqualFold(r.State, "open") {
			return nil, fmt.Errorf("gh issue list: non-open issue entry")
		}
	}
	return out, nil
}

// ListOpenIssues returns recent open issues for duplicate checking.
func (g *GH) ListOpenIssues(ctx context.Context, cfgDir, repo string) ([]IssueRef, error) {
	if err := validRepo(repo); err != nil {
		return nil, err
	}
	data, err := g.run(ctx, cfgDir, "issue", "list", "-R", repo, "--state", "open", "--limit", "50",
		"--json", "number,title,url,state,body",
		// gh's native --jq caps each body before the JSON reaches stdout,
		// keeping the captured output bounded; map(...) retains ARRAY shape.
		"--jq", `map(.body = ((.body // "")[:600]))`)
	if err != nil {
		return nil, err
	}
	return parseIssueList(repo, data)
}

// GetIssue validates an existing issue before reuse. When gh reports a
// state, the issue must still be open.
func (g *GH) GetIssue(ctx context.Context, cfgDir, repo string, number int) (IssueRef, error) {
	if err := validRepo(repo); err != nil {
		return IssueRef{}, err
	}
	if number <= 0 {
		return IssueRef{}, fmt.Errorf("invalid issue number %d", number)
	}
	data, err := g.run(ctx, cfgDir, "issue", "view", strconv.Itoa(number), "-R", repo, "--json", "number,title,url,state,body")
	if err != nil {
		return IssueRef{}, err
	}
	var ref IssueRef
	if err := json.Unmarshal(data, &ref); err != nil || ref.Number != number {
		return IssueRef{}, fmt.Errorf("gh issue view: invalid json for #%d", number)
	}
	if _, err := validateIssueURL(repo, ref.URL, number); err != nil {
		return IssueRef{}, err
	}
	if ref.State != "" && !strings.EqualFold(ref.State, "open") {
		return IssueRef{}, fmt.Errorf("issue #%d is not open", number)
	}
	return ref, nil
}

// CreateIssue creates exactly one issue and reads it back by the returned ID.
// The body is passed via --body-file - on stdin so raw multi-line text is
// preserved and never leaks into the process argv. Callers must persist
// state=promoting first and treat any error here as promotion_unknown (the
// issue may or may not have been created).
func (g *GH) CreateIssue(ctx context.Context, cfgDir, repo string, in CreateIssueRequest) (IssueRef, error) {
	if err := validRepo(repo); err != nil {
		return IssueRef{}, err
	}
	out, err := g.runStdin(ctx, cfgDir, []byte(in.Body),
		"issue", "create", "-R", repo, "--title", in.Title, "--body-file", "-")
	if err != nil {
		return IssueRef{}, err
	}
	urlStr := lastLine(string(out))
	num, err := validateIssueURL(repo, urlStr, 0)
	if err != nil {
		return IssueRef{}, fmt.Errorf("gh issue create: cannot verify returned issue URL: %w", err)
	}
	ref, err := g.GetIssue(ctx, cfgDir, repo, num)
	if err != nil {
		return IssueRef{}, fmt.Errorf("verify created issue #%d: %w", num, err)
	}
	return ref, nil
}
