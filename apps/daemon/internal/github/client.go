// Package github adapts the GitHub CLI to the daemon's repository-scoped calls.
package github

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

type Client struct {
	Proxy   config.Proxy
	resolve func(context.Context, string) (config.Repo, error)
	// retryDelays overrides the read-only backoffs; tests point it at fast
	// delays so the retry path is exercised without slowing the suite.
	// Nil (the zero value) keeps the production defaults.
	retryDelays *[2]time.Duration
	// OnDiagnostic, when non-nil, receives one typed diagnostic per surfaced
	// gh failure or cancellation — the egress hand-off of the source
	// diagnostic chain. It runs synchronously on the calling goroutine; the
	// raw pre-redaction stderr rides only Diagnostic.Stderr and only when
	// provably complete, so Error(), ordinary formatting and persistence stay
	// bounded and redacted without it.
	OnDiagnostic func(ctx context.Context, d Diagnostic)
}

func New(resolve func(context.Context, string) (config.Repo, error)) *Client {
	return &Client{resolve: resolve}
}

// report hands one diagnostic to the egress consumer, if any.
func (c *Client) report(ctx context.Context, d Diagnostic) {
	if c.OnDiagnostic != nil {
		c.OnDiagnostic(ctx, d)
	}
}

type commandError struct {
	tool      string
	mode      string
	attempt   int
	code      int
	noChecks  bool
	notFound  bool
	detail    string
	transient bool
	state     string // stderr source integrity label (Source* constants)
	source    string // raw bounded stderr; nonempty only when state == SourceComplete
}

func (e *commandError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf("GitHub CLI exited with status %d: %s", e.code, e.detail)
	}
	return fmt.Sprintf("GitHub CLI exited with status %d", e.code)
}

func (e *commandError) retryable() bool {
	return e.transient && !e.noChecks && !e.notFound
}

const stderrSummaryLimit = 240

const (
	redacted        = "[REDACTED]"
	credentialValue = `[A-Za-z0-9._~+/=-]+`
	credentialQuote = "[\"'`]"
)

var (
	// gh OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_ prefixes) and fine-grained
	// PATs, including suffixes that contain underscores.
	ghTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// Authorization material, including short credentials.
	authHeaderPattern      = regexp.MustCompile(`(?i)\b(bearer\s+|authorization["']?\s*[:=]\s*["']?(?:bearer\s+|basic\s+|token\s+)?)(?:\[REDACTED\]|` + credentialValue + `)`)
	tokenAssignmentPattern = regexp.MustCompile(`(?i)\b((?:[a-z][a-z0-9_-]*[_-])?token` + credentialQuote + `?\s*[:=]\s*` + credentialQuote + `?)` + credentialValue)
	tokenSchemePattern     = regexp.MustCompile(`(?i)\b(token\s+)(` + credentialQuote + `?)(` + credentialValue + `)`)
	urlUserinfoPattern     = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>]+@`)
)

// Transient faults gh reports for backend hiccups (HTTP 5xx) and flaky
// networks, matched case-insensitively against the folded stderr.
var transientStderrPattern = regexp.MustCompile(`(?i)\bhttp 5(?:00|02|03|04)\b|\bconnection reset\b|\beof\b|\bi/o timeout\b|\btls handshake timeout\b|\btemporary failure\b|\bcould not resolve host\b`)

// Permanent statuses must never be replayed, even when the same stderr also
// carries a transient-looking keyword.
var permanentStderrPattern = regexp.MustCompile(`(?i)\bhttp 4(?:00|01|03|04|22)\b`)

func isTransientCLIError(stderr string) bool {
	message := strings.Join(strings.Fields(stderr), " ")
	return !permanentStderrPattern.MatchString(message) && transientStderrPattern.MatchString(message)
}

// sanitizeCLIError folds a gh stderr into a single-line summary safe to embed
// in errors and notifications: whitespace is collapsed, credential-looking
// strings are redacted, and long output is rune-truncated with an ellipsis.
func sanitizeCLIError(stderr string) string {
	return SummarizeDiagnostic(stderr)
}

// RedactDiagnostic removes credentials from GitHub evidence before it is logged or displayed.
func RedactDiagnostic(detail string) string {
	detail = urlUserinfoPattern.ReplaceAllString(detail, "${1}"+redacted+"@")
	detail = authHeaderPattern.ReplaceAllString(detail, "${1}"+redacted)
	detail = tokenAssignmentPattern.ReplaceAllString(detail, "${1}"+redacted)
	detail = tokenSchemePattern.ReplaceAllStringFunc(detail, func(match string) string {
		parts := tokenSchemePattern.FindStringSubmatch(match)
		if parts[2] != "" {
			return parts[1] + parts[2] + redacted
		}
		value := strings.TrimRight(parts[3], ".")
		// Unquoted words following "token" can be part of the diagnosis
		// or instructions. Explicit assignments always redact the value.
		switch strings.ToLower(value) {
		case "", "-", "=", "and", "before", "can", "cannot", "could", "expired", "expires",
			"for", "from", "has", "if", "in", "invalid", "is", "missing", "must", "not", "or",
			"rejected", "required", "revoked", "should", "to", "was", "when", "will", "with":
			return match
		}
		return parts[1] + parts[2] + redacted + parts[3][len(value):]
	})
	return ghTokenPattern.ReplaceAllString(detail, redacted)
}

// SummarizeDiagnostic renders GitHub evidence as a redacted, bounded single line.
func SummarizeDiagnostic(detail string) string {
	line := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
	line = RedactDiagnostic(strings.Join(strings.Fields(line), " "))
	runes := []rune(line)
	if len(runes) > stderrSummaryLimit {
		return string(runes[:stderrSummaryLimit]) + "..."
	}
	return line
}

// Command runs one executable invocation, single-shot. Cancellation (parent
// context or the command's own 60s budget) and exit failures surface as typed
// Diagnostic values (see diagnostic.go) that keep the context/exit identity
// and the latest bounded redacted stderr; the raw source never rides the
// error text. Spawn failures stay untyped local errors without an egress
// diagnostic: no gh process ran, so there is no CLI evidence to hand off.
func (c *Client) Command(ctx context.Context, repo config.Repo, executable string, args ...string) ([]byte, error) {
	return c.command(ctx, repo, ModeSingle, 1, executable, args...)
}

func (c *Client) command(ctx context.Context, repo config.Repo, mode string, attempt int, executable string, args ...string) ([]byte, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("invalid GitHub repository identity")
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Env = c.Environment(repo)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Cancelled in flight (F18): keep the context identity and the
			// captured stderr — redacted and bounded in Error(), raw only via
			// Diagnostic.Stderr. A killed process cannot prove it finished
			// writing, so the capture is never marked complete.
			raw := stderr.String()
			state, source := c.partialCaptureIntegrity(raw)
			failure := &cliFailure{
				mode: mode, attempt: attempt, cancel: ctxErr,
				summary: sanitizeCLIError(c.Proxy.RedactURLCredentials(raw)),
				state:   state,
				source:  source,
			}
			c.report(ctx, failure)
			return nil, failure
		}
		if exit, ok := err.(*exec.ExitError); ok {
			message := strings.TrimSpace(stderr.String())
			state, source := c.sourceIntegrity(stderr.String())
			failure := &commandError{
				mode: mode, attempt: attempt,
				code: exit.ExitCode(),
				noChecks: strings.HasSuffix(message, "' branch") &&
					(strings.HasPrefix(message, "no checks reported on the '") ||
						strings.HasPrefix(message, "no required checks reported on the '")),
				notFound:  strings.Contains(message, "(HTTP 404)"),
				detail:    sanitizeCLIError(message),
				transient: isTransientCLIError(message),
				state:     state,
				source:    source,
			}
			c.report(ctx, failure)
			return stdout.Bytes(), failure
		}
		return nil, fmt.Errorf("start GitHub CLI: %w", err)
	}
	return stdout.Bytes(), nil
}

func (c *Client) Environment(repo config.Repo) []string {
	out := make([]string, 0, len(os.Environ())+4)
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "GH_HOST", "GH_REPO", "GH_PROMPT_DISABLED", "GH_NO_UPDATE_NOTIFIER", "LC_ALL", "GH_DEBUG":
			continue
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_CONFIG_DIR":
			if repo.GHConfigDir != "" {
				continue
			}
		}
		out = append(out, kv)
	}
	out = append(out, "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "LC_ALL=C")
	if repo.GHConfigDir != "" {
		out = append(out, "GH_CONFIG_DIR="+repo.GHConfigDir)
	}
	return c.Proxy.ApplyEnv(out)
}

func (c *Client) run(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	return c.command(ctx, repo, ModeSingle, 1, "gh", args...)
}

func (c *Client) api(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	return c.run(ctx, repo, append([]string{"api", "--hostname", "github.com"}, args...)...)
}

// defaultReadRetryDelays bounds read-only commands at three total attempts
// (the initial run plus two retries) with short production backoffs.
var defaultReadRetryDelays = [2]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

// runReadOnly executes a gh command that is safe to repeat (pure reads) and
// runReadOnly executes a gh command that is safe to repeat (pure reads) and
// retries transient CLI failures within the retry budget. Cancellation in any
// window — at loop entry, in flight, around command completion, or during the
// backoff wait — surfaces exactly one typed abort carrying the context
// identity and the latest failed attempt's evidence (exit status, bounded
// redacted stderr, intact source when captured); the abort event is reported
// at most once per cancellation. Writes must never run through this wrapper:
// replaying them could duplicate irreversible side effects.
func (c *Client) runReadOnly(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	delays := defaultReadRetryDelays
	if c.retryDelays != nil {
		delays = *c.retryDelays
	}
	var last *commandError // latest failed attempt's evidence across the loop
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			// Cancelled before this attempt ran: context already dead at entry,
			// or the backoff timer won its race against a dying context.
			abort := readAbortFailure(attempt+1, err, last, "")
			c.report(ctx, abort)
			return nil, abort
		}
		out, err := c.command(ctx, repo, ModeRead, attempt+1, "gh", args...)
		var exit *commandError
		if errors.As(err, &exit) {
			last = exit
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if cli, ok := err.(*cliFailure); ok {
				// command() already reported this typed in-flight abort; pass it
				// through without re-reporting.
				return out, cli
			}
			// The context died around command() completing without an in-flight
			// abort (exit failure, success race or spawn failure): surface the
			// cancellation identity instead of the bare exit failure, keeping
			// the latest attempt's evidence when this attempt produced none.
			fallback := ""
			if last == nil && err != nil {
				fallback = sanitizeCLIError(c.Proxy.RedactURLCredentials(err.Error()))
			}
			abort := readAbortFailure(attempt+1, ctxErr, last, fallback)
			c.report(ctx, abort)
			return out, abort
		}
		if attempt >= len(delays) || exit == nil || !exit.retryable() {
			return out, err
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			// Cancelled during the read-only backoff (F18): keep the context
			// identity and the latest attempt's evidence.
			abort := readAbortFailure(attempt+1, ctx.Err(), last, "")
			c.report(ctx, abort)
			return out, abort
		case <-timer.C:
		}
	}
}

// apiGET runs an idempotent `gh api` GET against path with transient-failure
// retries; mutating calls remain on api and are always single-shot.
func (c *Client) apiGET(ctx context.Context, repo config.Repo, path string, args ...string) ([]byte, error) {
	return c.runReadOnly(ctx, repo,
		append([]string{"api", "--hostname", "github.com", path, "--method", "GET"}, args...)...)
}

func repoSlug(repo config.Repo) string {
	return repo.Repo
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9_.-]+$`)

func validRepo(name string) bool {
	_, short, _ := strings.Cut(name, "/")
	return repoPattern.MatchString(name) && short != "." && short != ".."
}
