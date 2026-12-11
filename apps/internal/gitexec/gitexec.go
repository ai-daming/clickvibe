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
			return err
		}
		retry, err := attempt(i)
		// The parent context takes priority, even over a successful callback
		// racing with cancellation. An error that already wraps ctx.Err() is
		// returned as-is so its identity is preserved.
		if cerr := ctx.Err(); cerr != nil {
			if err != nil && errors.Is(err, cerr) {
				return err
			}
			return cerr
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
			return ctx.Err()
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
		if ctx.Err() == nil && attemptCtx.Err() == context.DeadlineExceeded && errors.Is(err, context.DeadlineExceeded) {
			return true, fmt.Errorf("%w (attempt %d timed out after %s)", err, number, timeout)
		}
		return retry, err
	})
}

// TransferAttemptTimeout allocates half of the remaining transfer budget to
// one attempt so a stalled fetch leaves room for a retry. With very short
// parent budgets, the one-second floor avoids cutting an otherwise healthy
// transfer into fragments too small for the default backoff. The parent
// deadline still wins. The caller supplies the transfer's total deadline.
func TransferAttemptTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	return max(time.Second, time.Until(deadline)/2)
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
		for _, re := range diagPrefixRes {
			line = re.ReplaceAllString(line, "")
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

// Transient read failures: network-level hiccups that a bounded retry can
// resolve. Evidence is anchored to Git/curl record forms after masking and
// normalization; naked prose in arbitrary output is never evidence.
var transientRes = []*regexp.Regexp{
	// Truncated responses and early disconnects, Git-framed only.
	regexp.MustCompile(`(?i)\bearly eof\b`),
	regexp.MustCompile(`(?i)\bunexpected disconnect\b`),
	regexp.MustCompile(`(?i)\d+ bytes of body are still expected`),
	// HTTP 5xx gateway forms: bare, curl's requested-URL record and CONNECT
	// tunnel failure.
	regexp.MustCompile(`(?i)the requested url returned error: 5\d\d`),
	regexp.MustCompile(`(?i)\bhttp 5\d\d\b`),
	regexp.MustCompile(`(?i)connect tunnel failed, response 5\d\d`),
	// TLS handshake failures, current GnuTLS spellings and legacy
	// TLS/OpenSSL records.
	regexp.MustCompile(`(?i)gnutls,?\s+handshake`),
	regexp.MustCompile(`(?i)gnutls recv error \(-(?:9|110)\)`),
	regexp.MustCompile(`(?i)\btls handshake\b`),
	regexp.MustCompile(`(?i)openssl ssl_connect`),
	// Connection resets, timeouts and temporary name resolution failures.
	regexp.MustCompile(`(?i)connection (?:was )?reset`),
	regexp.MustCompile(`(?i)(?:operation|connection) timed out`),
	regexp.MustCompile(`(?i)failed to connect\b.*timed out`),
	regexp.MustCompile(`(?i)proxy connect.*timed out`),
	regexp.MustCompile(`(?i)could not resolve host`),
	regexp.MustCompile(`(?i)temporary failure in (?:dns )?name resolution`),
	// RPC failure only with concrete curl 18/28/56 or HTTP 5xx evidence;
	// a bare "RPC failed" record is never transient evidence on its own.
	regexp.MustCompile(`(?i)rpc failed.*(?:\bcurl (?:18|28|56)\b|http 5\d\d|url returned error: 5\d\d)`),
}

// Permanent failures: waiting cannot fix these; the caller must repair
// credentials, refs or configuration.
var permanentRes = []*regexp.Regexp{
	// Authentication and permission.
	regexp.MustCompile(`(?i)\bauthentication\b`),
	regexp.MustCompile(`(?i)\bauthorization\b`),
	regexp.MustCompile(`(?i)permission denied`),
	regexp.MustCompile(`(?i)could not read username`),
	// Proxy authentication is signaled by a CONNECT 407 tunnel response;
	// an arbitrary "port 407" in payload text is not evidence.
	regexp.MustCompile(`(?i)connect tunnel failed, response 407`),
	regexp.MustCompile(`(?i)received http code 407 from proxy after connect`),
	// TLS certificate problems.
	regexp.MustCompile(`(?i)ssl certificate`),
	regexp.MustCompile(`(?i)certificate (?:problem|verify)`),
	// Missing refs, repos and refspec/configuration mistakes.
	regexp.MustCompile(`(?i)couldn't find remote ref`),
	regexp.MustCompile(`(?i)repository .*not found`),
	regexp.MustCompile(`(?i)invalid refspec`),
	regexp.MustCompile(`(?i)malformed proxy`),
	// HTTP 4xx responses.
	regexp.MustCompile(`(?i)the requested url returned error: 4\d\d`),
	regexp.MustCompile(`(?i)\bhttp 4\d\d\b`),
	regexp.MustCompile(`(?i)connect tunnel failed, response 4\d\d`),
}

// IsTransientReadFailure classifies Git stderr as a transient read failure.
// Evidence is masked, normalized to evidence lines, matched
// case-insensitively, and vetoed by any permanent failure pattern.
func IsTransientReadFailure(stderr string) bool {
	normalized := normalizeDiagnostics(maskEvidence(stderr))
	for _, re := range permanentRes {
		if re.MatchString(normalized) {
			return false
		}
	}
	for _, re := range transientRes {
		if re.MatchString(normalized) {
			return true
		}
	}
	return false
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
