// Package github adapts the GitHub CLI to the daemon's repository-scoped calls.
package github

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/internal/ghcli"
	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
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
	// intakeTLSRoots and intakeAPIBaseOverride exist only for loopback TLS
	// tests of the single-shot intake create transport. Zero values keep the
	// production api.github.com base and the system root store.
	intakeTLSRoots        *x509.CertPool
	intakeAPIBaseOverride string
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
	tool                  string
	mode                  string
	attempt               int
	code                  int
	noChecks              bool
	notFound              bool
	detail                string
	transient             bool
	capture               ProcessCapture // intact bounded-complete stderr capture
	transientPRBodyUpdate bool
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

var prBodyHTTPStatus = regexp.MustCompile(`(?i)\bhttp(?:/[0-9.]+)?[[:space:]]+([45][0-9]{2})\b`)

// prBodyAwaitingHeadersPattern recognizes HTTP client timeouts that fired
// while awaiting response headers; uncertain only for PR body reconciliation.
var prBodyAwaitingHeadersPattern = regexp.MustCompile(`(?i)\bclient\.timeout exceeded while awaiting headers\b|\btimeout awaiting response headers\b`)

func isTransientPRBodyStderr(message string) bool {
	transientHTTP := false
	for _, status := range prBodyHTTPStatus.FindAllStringSubmatch(message, -1) {
		if status[1][0] == '4' && status[1] != "499" {
			return false
		}
		transientHTTP = true
	}
	// Keep reconciliation eligibility on the established transport signals.
	return transientHTTP || prBodyAwaitingHeadersPattern.MatchString(message) || transientStderrPattern.MatchString(message)
}

const stderrSummaryLimit = 240

var (
	// transientStderrPattern is the PR-body reconciliation vocabulary, a
	// separate eligibility question from the shared failure class below.
	transientStderrPattern = regexp.MustCompile(`(?i)\bhttp(?:/[0-9.]+)?[[:space:]]+5(?:00|02|03|04)\b|\bconnection reset\b|\beof\b|\bi/o timeout\b|\btls handshake timeout\b|\btemporary failure\b|\bcould not resolve host\b`)
	// httpClientErrorPattern also serves the CI evidence retry gate in
	// ci_diagnostics.go. Both spell the status token the way gh and Go's
	// HTTP/2 responses actually carry it, so the explicit 4xx veto cannot
	// be slipped around with an HTTP/2 spelling.
	httpClientErrorPattern = regexp.MustCompile(`(?i)\bhttp(?:/[0-9.]+)?[[:space:]]+4[0-9]{2}\b`)
)

// isTransientCLIError reads the GET transiency of one gh stderr through the
// shared classifier, so every layer classifies the same evidence the same
// way, including rate limits (HTTP 429 and a rate-limited 403).
func isTransientCLIError(stderr string) bool {
	return gitexec.ClassifyCLIEvidence(stderr) == gitexec.FailureWaitable
}

// sanitizeCLIError folds a gh stderr into a single-line summary safe to embed
// in errors and notifications: whitespace is collapsed, credential-looking
// strings are redacted, and long output is rune-truncated with an ellipsis.
func sanitizeCLIError(stderr string) string {
	return SummarizeDiagnostic(stderr)
}

// RedactDiagnostic removes credentials from GitHub evidence before it is
// logged or displayed: it applies exactly the value spans exposed by
// CredentialSpans, unioned in one sweep, so the CLI error text and the
// outbound privacy envelope share one credential vocabulary and one edit set.
func RedactDiagnostic(detail string) string {
	return ApplyCredentialSpans(detail, CredentialSpans(detail, false))
}

// SummarizeDiagnostic renders GitHub evidence as a redacted, bounded single line.
func SummarizeDiagnostic(detail string) string {
	line := strings.Join(strings.Fields(mapControlsToSpace(RedactDiagnostic(detail))), " ")
	runes := []rune(line)
	if len(runes) > stderrSummaryLimit {
		return string(runes[:stderrSummaryLimit]) + "..."
	}
	return line
}

// SummarizeCause renders a composed local failure as a redacted, bounded
// single line that keeps its cause. The head of such a failure carries the
// phase and the absolute managed path it happened on — long enough, at
// production path lengths, to fill any head-only budget — while recovery
// holds and notices match on the trailing cause ("not a directory",
// "permission denied"). Over the budget it therefore elides the middle of
// the folded, redacted line instead of dropping its tail.
func SummarizeCause(detail string) string {
	line := strings.Join(strings.Fields(mapControlsToSpace(RedactDiagnostic(detail))), " ")
	runes := []rune(line)
	if len(runes) <= stderrSummaryLimit {
		return line
	}
	const marker = "…"
	keep := stderrSummaryLimit - len([]rune(marker))
	head := keep * 2 / 3
	tail := keep - head
	return string(runes[:head]) + marker + string(runes[len(runes)-tail:])
}

// mapControlsToSpace renders every control rune as a space — the separator
// the folded summary shows for the source's line and control structure.
func mapControlsToSpace(detail string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
}

// Command runs one executable invocation, single-shot. Cancellation (parent
// context or the command's own two-minute budget) and exit failures surface as
// typed Diagnostic values (see diagnostic.go) that keep the context/exit
// identity and the latest bounded redacted stderr; the raw source never rides
// the error text. Spawn failures stay untyped local errors without an egress
// diagnostic: no gh process ran, so there is no CLI evidence to hand off.
func (c *Client) Command(ctx context.Context, repo config.Repo, executable string, args ...string) ([]byte, error) {
	return c.commandWithResult(ctx, repo, ModeSingle, 1, nil, executable, args...)
}

// commandTimeout bounds one invocation. A slow but healthy route takes tens of
// seconds per request, and cutting off a write that was about to complete
// leaves its outcome unknown, so the budget keeps two minutes.
const commandTimeout = 2 * time.Minute

// commandWithResult lets an operation consume an expected nonzero result
// before it is reported as a diagnostic.
func (c *Client) commandWithResult(ctx context.Context, repo config.Repo, mode string, attempt int, acceptResponse func([]byte) bool, executable string, args ...string) ([]byte, error) {
	return c.command(ctx, repo, mode, attempt, acceptResponse, "", executable, args...)
}

// command runs one invocation. Prior detail is an already sanitized summary
// used only when cancellation leaves this invocation without a summary.
func (c *Client) command(ctx context.Context, repo config.Repo, mode string, attempt int, acceptResponse func([]byte) bool, priorDetail string, executable string, args ...string) ([]byte, error) {
	if !validRepo(repo.Repo) {
		return nil, fmt.Errorf("invalid GitHub repository identity")
	}
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()

	cmd := ghcli.Command(ctx, executable, c.Environment(repo), 2*time.Second, args...)
	var stdout bytes.Buffer
	var stderr StderrCapture
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Keep the context identity and any complete stderr records.
			failure := &cliFailure{
				mode: mode, attempt: attempt, cancel: ctxErr,
				summary: sanitizeCLIError(stderr.Output()),
				capture: stderr.Capture(true),
			}
			if failure.summary == "" {
				failure.priorDetail = priorDetail
			}
			c.report(ctx, failure)
			return nil, failure
		}
		if exit, ok := err.(*exec.ExitError); ok {
			code := exit.ExitCode()
			if code == 1 && acceptResponse != nil && acceptResponse(stdout.Bytes()) {
				return stdout.Bytes(), nil
			}
			message := strings.TrimSpace(stderr.Output())
			capture := stderr.Capture(code < 0)
			// Only a COMPLETE capture classifies: a truncated or force-closed
			// record proves nothing about the network, so it authorizes no
			// retry and no write reconciliation (it may still go through the
			// readback path, which confirms remotely before anything replays).
			source, complete := capture.Source()
			failure := &commandError{
				mode: mode, attempt: attempt,
				code: code,
				noChecks: strings.HasSuffix(message, "' branch") &&
					(strings.HasPrefix(message, "no checks reported on the '") ||
						strings.HasPrefix(message, "no required checks reported on the '")),
				notFound:              strings.Contains(message, "(HTTP 404)"),
				detail:                sanitizeCLIError(message),
				transient:             complete && isTransientCLIError(source),
				transientPRBodyUpdate: complete && isTransientPRBodyStderr(strings.Join(strings.Fields(source), " ")),
				capture:               capture,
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
	return c.Command(ctx, repo, "gh", args...)
}

func (c *Client) api(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	return c.run(ctx, repo, append([]string{"api", "--hostname", "github.com"}, args...)...)
}

// defaultReadRetryDelays bounds read-only commands at three total attempts
// (the initial run plus two retries) with short production backoffs.
var defaultReadRetryDelays = [2]time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}

// readRetryDelays returns the read-only backoffs shared by runReadOnly and
// the CI evidence reads; tests point retryDelays at fast delays.
func (c *Client) readRetryDelays() [2]time.Duration {
	if c.retryDelays != nil {
		return *c.retryDelays
	}
	return defaultReadRetryDelays
}

// runReadOnly executes a gh command that is safe to repeat (pure reads) and
// retries transient CLI failures within the retry budget. Cancellation in any
// window — at loop entry, in flight, around command completion, or during the
// backoff wait — surfaces exactly one typed abort carrying the context
// identity and the latest failed attempt's evidence (exit status, bounded
// redacted stderr, intact source when captured); the abort event is reported
// at most once per cancellation. Each attempt keeps the command budget, so on
// a slow route one read can hold for up to three of them; the caller's
// context still bounds the whole loop. Writes must never run through this
// wrapper: replaying them could duplicate irreversible side effects.
func (c *Client) runReadOnly(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	delays := c.readRetryDelays()
	var last *commandError // latest failed attempt's evidence across the loop
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			// Cancelled before this attempt ran: context already dead at entry,
			// or the backoff timer won its race against a dying context.
			abort := readAbortFailure(attempt+1, err, last, "")
			c.report(ctx, abort)
			return nil, abort
		}
		priorDetail := ""
		if last != nil {
			priorDetail = last.detail
		}
		out, err := c.command(ctx, repo, ModeRead, attempt+1, nil, priorDetail, "gh", args...)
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
				fallback = sanitizeCLIError(err.Error())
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
