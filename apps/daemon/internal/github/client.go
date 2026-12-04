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

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

type Client struct {
	Proxy   config.Proxy
	resolve func(context.Context, string) (config.Repo, error)
	// retryDelays overrides the read-only backoffs; tests point it at fast
	// delays so the retry path is exercised without slowing the suite.
	// Nil (the zero value) keeps the production defaults.
	retryDelays *[2]time.Duration
}

func New(resolve func(context.Context, string) (config.Repo, error)) *Client {
	return &Client{resolve: resolve}
}

type commandError struct {
	code      int
	noChecks  bool
	notFound  bool
	detail    string
	transient bool
	// evidence privately retains the complete, unredacted, whitespace-folded
	// stderr for the audit boundary's composed sanitization (see diagnostic.go
	// for the producer/consumer contract). It is set only when the whole
	// stderr fits stderrSummaryLimit — a truncated remainder is never kept —
	// and never appears in Error(): it is never logged, persisted, or
	// embedded in any string that leaves the process. The bytes live behind
	// a closure on purpose: reflection-based formatting of the error value
	// (%#v, %+v dumpers, panics) can print only an opaque func reference,
	// never the unredacted diagnostic; read it solely through
	// retainedEvidence for the consumer callback.
	evidence func() string
}

// retainedEvidence hands the privately retained original stderr to the
// composition callback; empty when no complete evidence was kept.
func (e *commandError) retainedEvidence() string {
	if e.evidence == nil {
		return ""
	}
	return e.evidence()
}

// The commandError and cliInterruptedError shapes are public-infra text: the
// daemon persists cause strings into attention prompts and reconcile reasons,
// so internal/audit recognizes clipped GitHub CLI diagnostics by their
// stable shape ("GitHub CLI exited with status N: …" / "GitHub CLI
// interrupted: …" ending in the truncation ellipsis). Keep the two in sync.
const (
	cliExitShape        = "GitHub CLI exited with status "
	cliInterruptedShape = "GitHub CLI interrupted: "
)

func (e *commandError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf(cliExitShape+"%d: %s", e.code, e.detail)
	}
	return fmt.Sprintf(cliExitShape+"%d", e.code)
}

func (e *commandError) retryable() bool {
	return e.transient && !e.noChecks && !e.notFound
}

// cliInterruptedError reports a gh invocation that ended because the daemon's
// context expired or was cancelled rather than through a normal exit. When
// the child wrote anything to stderr before dying, that text is the only
// diagnostic of why the call stalled, so the error carries one redacted,
// bounded, single-line summary next to the underlying context error, which
// stays reachable via errors.Is. With no useful stderr the bare context error
// is returned unchanged.
//
// This is a read/write-neutral wrapper: the write path still attempts
// exactly once (an interrupted POST may have been accepted), and reads keep
// their retry classification — cancellation always short-circuits retries.
type cliInterruptedError struct {
	cause  error
	detail string
	// evidence mirrors commandError.evidence: the complete, unredacted stderr
	// the child wrote before the daemon's context ended it, retained only
	// when complete and only for the audit boundary's composition callback —
	// held behind a closure so value formatting can never print it.
	evidence func() string
}

// retainedEvidence hands the privately retained original stderr to the
// composition callback; empty when no complete evidence was kept.
func (e *cliInterruptedError) retainedEvidence() string {
	if e.evidence == nil {
		return ""
	}
	return e.evidence()
}

func (e *cliInterruptedError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf(cliInterruptedShape+"%s: %s", e.cause.Error(), e.detail)
	}
	return fmt.Sprintf(cliInterruptedShape+"%s", e.cause.Error())
}

func (e *cliInterruptedError) Unwrap() error { return e.cause }

// interruptedCLIError pairs a context expiry with the child's stderr. The
// stderr is pre-sanitized (single-line, redacted, rune-bounded): detail should
// come from sanitizeCLIError or an existing commandError.detail.
func interruptedCLIError(cause error, detail string) error {
	return newInterruptedCLIError(cause, detail, "")
}

// newInterruptedCLIError is interruptedCLIError with the original evidence
// the producer retains for the audit boundary's composed sanitization.
func newInterruptedCLIError(cause error, detail, evidence string) error {
	if detail == "" {
		return cause
	}
	return &cliInterruptedError{cause: cause, detail: detail, evidence: evidenceHolder(evidence)}
}

// evidenceHolder wraps the folded original stderr in the closure that hides
// it from value formatting; nil when nothing was retained.
func evidenceHolder(folded string) func() string {
	if folded == "" {
		return nil
	}
	return func() string { return folded }
}

// cliEvidence folds the raw child stderr into the single-line form every
// consumer renders and retains it as private evidence only when complete:
// the folded stderr must fit the same stderrSummaryLimit the sanitized view
// truncates at, so the retained copy always covers the entire diagnostic and
// a truncated (never provable) remainder is never stored unredacted.
func cliEvidence(rawStderr string) string {
	folded := strings.Join(strings.Fields(rawStderr), " ")
	if len([]rune(folded)) > stderrSummaryLimit {
		return ""
	}
	return folded
}

const stderrSummaryLimit = 240

// cliClipIndicator is the explicit truncation signal appended to a clipped
// stderr summary. Unlike a trailing ellipsis, it stays recognizable when the
// error string is joined with other errors (errors.Join), wrapped with a
// suffix, or persisted and re-folded, so public renderers can withhold the
// clipped — potentially private — remainder wherever the diagnostic ends up.
// The ellipsis is kept ahead of it for the local diagnostic contract and
// legacy-shape compatibility. Keep in sync with internal/audit detection.
const cliClipIndicator = "[clipped]"

var (
	// gh OAuth tokens (ghp_/gho_/ghu_/ghs_/ghr_ prefixes) and fine-grained
	// PATs, including suffixes that contain underscores.
	ghTokenPattern = regexp.MustCompile(`(?:gh[pousr]|github_pat)_[A-Za-z0-9_]+`)
	// "Bearer <token>" / "token <token>" authorization material, short values included.
	authHeaderPattern = regexp.MustCompile(`(?i)\b(bearer|token)\s+[A-Za-z0-9._~+/=-]+`)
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
// in errors and notifications: whitespace is collapsed (Unicode-aware via
// strings.Fields, so NBSP-style separators normalize before credential
// matching), credential-looking strings are redacted in full before any
// truncation, and long output is rune-truncated with an ellipsis plus the
// explicit cliClipIndicator — the position-independent clip signal the audit
// boundary fails closed on.
func sanitizeCLIError(stderr string) string {
	line := strings.Join(strings.Fields(stderr), " ")
	line = authHeaderPattern.ReplaceAllString(line, "$1 [REDACTED]")
	line = ghTokenPattern.ReplaceAllString(line, "[REDACTED]")
	runes := []rune(line)
	if len(runes) > stderrSummaryLimit {
		return string(runes[:stderrSummaryLimit]) + "... " + cliClipIndicator
	}
	return line
}

func (c *Client) Command(ctx context.Context, repo config.Repo, executable string, args ...string) ([]byte, error) {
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
		message := strings.TrimSpace(stderr.String())
		if ctx.Err() != nil {
			// The context ended the call. Keep the stderr the child managed to
			// write (redacted, single-line, bounded) next to the context cause
			// instead of discarding the only diagnostic of the stall; a bare
			// context error survives when the child said nothing useful. The
			// unredacted original is retained privately on the typed error for
			// the audit boundary's composition callback (diagnostic.go).
			return nil, newInterruptedCLIError(ctx.Err(),
				sanitizeCLIError(c.Proxy.RedactURLCredentials(message)), cliEvidence(message))
		}
		if exit, ok := err.(*exec.ExitError); ok {
			return stdout.Bytes(), &commandError{
				code: exit.ExitCode(),
				noChecks: strings.HasSuffix(message, "' branch") &&
					(strings.HasPrefix(message, "no checks reported on the '") ||
						strings.HasPrefix(message, "no required checks reported on the '")),
				notFound:  strings.Contains(message, "(HTTP 404)"),
				detail:    sanitizeCLIError(c.Proxy.RedactURLCredentials(message)),
				transient: isTransientCLIError(message),
				evidence:  evidenceHolder(cliEvidence(message)),
			}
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

// runReadOnly executes a gh command that is safe to repeat (pure reads) and
// retries transient CLI failures within the retry budget. Cancellation while
// waiting propagates ctx.Err() immediately. Writes must never run through
// this wrapper: replaying them could duplicate irreversible side effects.
func (c *Client) runReadOnly(ctx context.Context, repo config.Repo, args ...string) ([]byte, error) {
	delays := defaultReadRetryDelays
	if c.retryDelays != nil {
		delays = *c.retryDelays
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out, err := c.run(ctx, repo, args...)
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Cancellation always ends the read here — before any retry
			// consideration. A run error that already wraps the context cause
			// keeps its stderr diagnostic; otherwise reuse the sanitized
			// detail of a child that exited right at the deadline, and stay
			// bare when there is nothing useful to add.
			var interrupted *cliInterruptedError
			switch {
			case errors.As(err, &interrupted):
				return out, err
			case err == nil:
				return out, ctxErr
			default:
				var exit *commandError
				if errors.As(err, &exit) && exit.detail != "" {
					// The child exited right at the deadline: keep its sanitized
					// diagnostic and its private original evidence.
					return out, newInterruptedCLIError(ctxErr, exit.detail, exit.retainedEvidence())
				}
				return out, ctxErr
			}
		}
		var exit *commandError
		if attempt >= len(delays) || !errors.As(err, &exit) || !exit.retryable() {
			return out, err
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return out, ctx.Err()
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
