// Package gitexec provides the shared Git execution layer for ClickVibe:
// bounded process control, bounded retries for pure reads, transient-failure
// classification, and proxy environment/redaction helpers.
package gitexec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Command builds a git command bound to ctx. The child runs in its own
// process group (Linux/Darwin) so cancellation kills the whole tree with
// SIGKILL; WaitDelay bounds the wait for I/O pipes after cancellation.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		return nil
	}
	return cmd
}

// RetryRead runs a bounded retry loop for pure read operations. A nil delays
// slice defaults to 500ms/1500ms; an empty slice means a single attempt with
// no retry. Attempts are 1-based. ctx is checked before each attempt and
// while waiting; an error already wrapping ctx.Err() is returned as-is.
// Non-retryable (permanent) errors and bounded exhaustion return the
// original last error.
func RetryRead(ctx context.Context, delays []time.Duration, attempt func(attempt int) (retry bool, err error)) error {
	if delays == nil {
		delays = []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	}
	attempts := len(delays) + 1
	var lastErr error
	for i := 1; i <= attempts; i++ {
		if err := ctx.Err(); err != nil {
			return WaitableDeadline(err)
		}
		retry, err := attempt(i)
		// The parent context takes priority, even over a successful callback
		// racing with cancellation. An error that already wraps ctx.Err() is
		// returned unchanged apart from the class of a deadline, so its
		// identity is preserved.
		if cerr := ctx.Err(); cerr != nil {
			if err != nil && errors.Is(err, cerr) {
				return WaitableDeadline(err)
			}
			return WaitableDeadline(cerr)
		}
		if err == nil {
			return nil
		}
		lastErr = err
		if !retry || i == attempts {
			return err
		}
		timer := time.NewTimer(delays[i-1])
		select {
		case <-ctx.Done():
			timer.Stop()
			return WaitableDeadline(ctx.Err())
		case <-timer.C:
		}
	}
	return lastErr
}

// RetryReadWithAttemptTimeout gives each read its own deadline inside ctx's
// total budget. Only expiration of that attempt's deadline is retryable by
// itself. The callback still classifies ordinary failures and must bind its
// subprocess to the attempt context. A nonpositive timeout uses ctx directly.
func RetryReadWithAttemptTimeout(ctx context.Context, timeout time.Duration, delays []time.Duration, attempt func(context.Context, int) (bool, error)) error {
	return RetryRead(ctx, delays, func(number int) (bool, error) {
		if timeout <= 0 {
			return attempt(ctx, number)
		}
		attemptCtx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		retry, err := attempt(attemptCtx, number)
		// A deadline that ends an attempt is a network timeout: it keeps the
		// waitable class whatever else the callback reported.
		if ctx.Err() == nil && attemptCtx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			return true, fmt.Errorf("%w (attempt %d timed out after %s)", WaitableDeadline(err), number, timeout)
		}
		return retry, err
	})
}

// TransferAttemptTimeout allocates half of the remaining transfer budget to
// one attempt so a stalled fetch leaves room for a retry. With very short
// parent budgets, the one-second floor avoids cutting an otherwise healthy
// transfer into fragments too small for the default backoff. The parent
// deadline still wins. The caller supplies the transfer's total deadline.
//
// Adapters that transfer Git data over HTTP should prefer the transport
// stall mechanism below: a fixed attempt cutoff truncates a transfer that
// is still making progress, while the stall abort ends only a transfer
// that has stopped moving.
func TransferAttemptTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return max(time.Second, time.Until(deadline)/2)
}

// DefaultTransportStall is the sustained lack of progress Git's HTTP
// transport tolerates before aborting a transfer on its own. Ninety
// seconds without a single received byte is a stalled route; a transfer
// that moves at all keeps running for its whole phase budget.
const DefaultTransportStall = 90 * time.Second

// TransportStallEnv returns the environment that configures Git's shared
// HTTP transport to abort a transfer which receives no data for stall:
// curl's own low-speed check (CURLOPT_LOW_SPEED_LIMIT/TIME via
// http.lowSpeedLimit/http.lowSpeedTime). A stalled attempt ends with the
// concrete waitable record ("Operation too slow ...") instead of a fixed
// cutoff cutting a progressing transfer at the same point of every retry.
//
// The settings ride on GIT_CONFIG_* environment entries, not -c arguments,
// so the command line of every Git child stays unchanged for callers that
// match on argv shape. Applied to remote verbs only; local verbs and
// non-HTTP transports ignore the configuration. A nonpositive stall
// disables the mechanism and returns nil.
func TransportStallEnv(stall time.Duration) []string {
	if stall <= 0 {
		return nil
	}
	seconds := int64((stall + time.Second - 1) / time.Second)
	return []string{
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http.lowSpeedLimit",
		"GIT_CONFIG_VALUE_0=1",
		"GIT_CONFIG_KEY_1=http.lowSpeedTime",
		"GIT_CONFIG_VALUE_1=" + strconv.FormatInt(seconds, 10),
	}
}

var (
	quotedOperandRe = regexp.MustCompile(`'[^'\r\n]*'`)
	// Unquoted URL tokens are masked whole, not only their userinfo, so a
	// payload URL cannot carry transient-failure hint words.
	urlTokenRe = regexp.MustCompile(`(?i)(?:[a-z][a-z0-9+.-]*://)[^\s'"]+`)
)

// maskEvidence strips URL credentials, quoted Git operands and unquoted URL
// tokens so that user-controlled content (repos, paths, tokens, payload
// URLs) cannot forge or veto transient-failure evidence.
func maskEvidence(stderr string) string {
	s := quotedOperandRe.ReplaceAllString(stderr, `'*'`)
	return urlTokenRe.ReplaceAllString(s, "URL")
}

var (
	remoteRepoNotFoundRe = regexp.MustCompile(`(?i)^remote:\s*repository not found`)
	// Diagnostic framing prefixes are stripped from non-remote lines so the
	// pattern lists below stay grouped around short failure reasons.
	diagPrefixRes = []*regexp.Regexp{
		regexp.MustCompile(`(?i)^(?:fatal|error|git error|fetch-pack):\s*`),
		regexp.MustCompile(`(?i)^unable to access '\*':\s*`),
	}
)

// stripDiagnosticPrefixes removes Git's diagnostic framing prefixes,
// repeating because Git nests them ("fatal: unable to access '*': error: ...").
func stripDiagnosticPrefixes(line string) string {
	for {
		before := line
		for _, re := range diagPrefixRes {
			line = re.ReplaceAllString(line, "")
		}
		if line == before {
			return line
		}
	}
}

// normalizeDiagnostics drops arbitrary remote output except the definitive
// Repository-not-found record and strips Git framing prefixes from the
// remaining lines, anchoring classification to real evidence lines.
func normalizeDiagnostics(s string) string {
	var b strings.Builder
	for _, raw := range strings.Split(s, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(strings.ToLower(line), "remote:") {
			if remoteRepoNotFoundRe.MatchString(line) {
				b.WriteString(line)
				b.WriteString("\n")
			}
			continue
		}
		line = stripDiagnosticPrefixes(line)
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// IsTransientReadFailure classifies Git stderr as a transient read failure:
// the one class a bounded read retry can resolve. It reads the same masked,
// normalized evidence as ClassifyEvidence, under the same vetoes.
func IsTransientReadFailure(stderr string) bool {
	return ClassifyEvidence(stderr) == FailureWaitable
}

// ProxyEnv returns the environment for a Git child process using proxyURL.
// The base slice is never mutated; unrelated variables are preserved, the
// configured proxy overrides all proxy variables, and NO_PROXY/no_proxy
// merge loopback bypasses, existing env rules (uppercase then lowercase)
// and configuredBypass rules in input order, trimmed and de-duplicated.
func ProxyEnv(base []string, proxyURL string, configuredBypass []string) []string {
	if proxyURL == "" {
		return base
	}
	bypass := []string{"127.0.0.1", "localhost", "::1"}
	seen := map[string]bool{"127.0.0.1": true, "localhost": true, "::1": true}
	addBypass := func(value string) {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item != "" && !seen[item] {
				bypass = append(bypass, item)
				seen[item] = true
			}
		}
	}
	env := make([]string, 0, len(base)+8)
	for _, entry := range base {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "NO_PROXY", "no_proxy":
			addBypass(value)
		case "HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy":
			// The configured proxy takes precedence.
		default:
			env = append(env, entry)
		}
	}
	for _, item := range configuredBypass {
		addBypass(item)
	}
	noProxy := strings.Join(bypass, ",")
	return append(env,
		"HTTP_PROXY="+proxyURL, "http_proxy="+proxyURL,
		"HTTPS_PROXY="+proxyURL, "https_proxy="+proxyURL,
		"ALL_PROXY="+proxyURL, "all_proxy="+proxyURL,
		"NO_PROXY="+noProxy, "no_proxy="+noProxy,
	)
}

var proxyUserinfo = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>]+@`)

// RedactProxyCredentials masks user:password userinfo in proxy URLs,
// matching scheme://userinfo at the beginning of any line.
func RedactProxyCredentials(output string) string {
	return proxyUserinfo.ReplaceAllString(output, "${1}[REDACTED]@")
}
