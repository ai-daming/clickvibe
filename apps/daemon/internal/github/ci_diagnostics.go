package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/internal/ghcli"
)

const (
	maxCIMetadata = 256 << 10
	maxCILog      = 8 << 10
	maxCIRuns     = 3

	ciCredentialKey = `[\w.-]*(?:password|passwd|token|secret|api[_-]?key)`
)

var (
	candidateSHA           = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	ciCredentialAssignment = regexp.MustCompile(`(?i)\b(` + ciCredentialKey + `["']?[ \t]*[:=][ \t]*)(?:"[^"\r\n]*"|'[^'\r\n]*'|[^\s&;,]+)`)
	ciOpenCredentialQuote  = regexp.MustCompile(`(?i)\b((?:` + ciCredentialKey + `|authorization)["'\x60]?[ \t]*[:=][ \t]*)(?:"[^"\r\n]*|'[^'\r\n]*|\x60[^\x60\r\n]*)\z`)
	ciPartialURLAuthority  = regexp.MustCompile(`(?i)\b((?:https?|socks5h?)://)[^/\s?#"<>@]+\z`)
)

func ValidCandidateSHA(head string) bool { return candidateSHA.MatchString(head) }

type diagnosticRun struct {
	ID         int64  `json:"databaseId"`
	Head       string `json:"headSha"`
	Branch     string `json:"headBranch"`
	Conclusion string `json:"conclusion"`
	Name       string `json:"workflowName"`
}

// CIDiagnostics reads evidence for a candidate targeting the configured base.
func (c *Client) CIDiagnostics(ctx context.Context, repository string, number int, branch, head string) (string, error) {
	return c.CIDiagnosticsForBase(ctx, repository, number, branch, head, "")
}

// CIDiagnosticsForBase binds the PR to the task's candidate and target before
// requesting checks. An empty target uses the configured base for legacy tasks.
func (c *Client) CIDiagnosticsForBase(ctx context.Context, repository string, number int, branch, head, baseBranch string) (string, error) {
	if !validRepo(repository) || number <= 0 || branch == "" || !ValidCandidateSHA(head) {
		return "", errors.New("invalid CI candidate identity")
	}
	if c.resolve == nil {
		return "", errors.New("CI repository resolver is unavailable")
	}
	repo, err := c.resolve(ctx, repository)
	if err != nil {
		return "", fmt.Errorf("resolve CI repository: %s", SummarizeDiagnostic(err.Error()))
	}
	if baseBranch == "" {
		baseBranch = repo.BaseBranch
	}
	if !strings.EqualFold(repo.Repo, repository) || baseBranch == "" {
		return "", errors.New("CI repository configuration does not match the task")
	}
	repoArg := "github.com/" + repo.Repo
	env := c.Environment(repo)
	expectedURL := "https://" + repoArg + "/pull/" + strconv.Itoa(number)
	readPR := func(fields, phase string) (prPayload, error) {
		out, _, err := c.readCIEvidenceRetried(ctx, env, maxCIMetadata, "pr", "view", strconv.Itoa(number), "--repo", repoArg, "--json", fields)
		if err != nil {
			return prPayload{}, fmt.Errorf("read PR #%d %s: %w", number, phase, err)
		}
		var pr prPayload
		if err := json.Unmarshal(out, &pr); err != nil {
			return prPayload{}, fmt.Errorf("decode PR %s: %s", phase, SummarizeDiagnostic(err.Error()))
		}
		if pr.Number != number || !strings.EqualFold(pr.URL, expectedURL) || pr.State != "OPEN" ||
			pr.IsCrossRepository == nil || *pr.IsCrossRepository || pr.HeadRefName != branch ||
			!strings.EqualFold(pr.HeadRefOid, head) {
			return prPayload{}, fmt.Errorf("verify PR #%d %s: repository, state or head does not match the CI candidate", number, phase)
		}
		if pr.BaseRefName != baseBranch {
			return prPayload{}, fmt.Errorf("verify PR #%d %s: base branch does not match the task target", number, phase)
		}
		return pr, nil
	}
	const identityFields = "number,url,state,headRefName,headRefOid,baseRefName,isCrossRepository"
	if _, err := readPR(identityFields, "identity"); err != nil {
		return "", err
	}
	// Recheck identity in the rollup snapshot in case the PR changed after
	// the first read. Only use checks from a matching snapshot.
	pr, err := readPR(identityFields+",statusCheckRollup", "checks")
	if err != nil {
		return "", err
	}

	var result strings.Builder
	fmt.Fprintf(&result, "PR #%d, candidate %s\nPR check rollup:\n", number, head)
	for i, check := range pr.Checks {
		if i == 20 {
			result.WriteString("Additional PR checks omitted.\n")
			break
		}
		name, state := check.Name, check.Conclusion
		if name == "" {
			name, state = check.Context, check.State
		}
		if state == "" {
			state = check.Status
		}
		fmt.Fprintf(&result, "- %s (%s)\n", SummarizeDiagnostic(redactCIEvidence(name, env)), SummarizeDiagnostic(redactCIEvidence(state, env)))
	}
	if len(pr.Checks) == 0 {
		result.WriteString("GitHub returned no PR checks.\n")
	}
	out, _, err := c.readCIEvidenceRetried(ctx, env, maxCIMetadata, "run", "list", "--repo", repoArg,
		"--commit", head, "--branch="+branch, "--limit", "20", "--json", "databaseId,headSha,headBranch,conclusion,workflowName")
	if err != nil {
		fmt.Fprintf(&result, "GitHub Actions runs unavailable: %s\n", err)
		return result.String(), nil
	}
	var runs []diagnosticRun
	if err := json.Unmarshal(out, &runs); err != nil {
		return "", fmt.Errorf("decode candidate Actions runs: %s", SummarizeDiagnostic(err.Error()))
	}
	seen := make(map[int64]bool)
	var failures []diagnosticRun
	for _, run := range runs {
		if run.ID <= 0 || seen[run.ID] || !strings.EqualFold(run.Head, head) || run.Branch != branch {
			return "", errors.New("GitHub Actions returned a run outside the candidate or an invalid run ID")
		}
		seen[run.ID] = true
		switch run.Conclusion {
		case "failure", "cancelled", "timed_out", "action_required", "startup_failure", "stale":
			failures = append(failures, run)
		}
	}
	if len(failures) == 0 {
		result.WriteString("GitHub returned no failed Actions runs for this candidate.\n")
		return result.String(), nil
	}
	if len(failures) > maxCIRuns {
		result.WriteString("Failed-step logs limited to the first three failed runs.\n")
		failures = failures[:maxCIRuns]
	}

	// Read the independent logs concurrently within the same request deadline.
	logs := make([]string, len(failures))
	var wg sync.WaitGroup
	for i, run := range failures {
		wg.Go(func() {
			out, truncated, err := c.readCIEvidenceRetried(ctx, env, maxCILog, "run", "view",
				strconv.FormatInt(run.ID, 10), "--repo", repoArg, "--log-failed")
			switch {
			case err != nil:
				logs[i] = "Failed-step log unavailable: " + err.Error()
			case len(bytes.TrimSpace(out)) == 0:
				logs[i] = "GitHub returned no failed-step log content."
			default:
				if truncated {
					// Drop the last partial line before redaction.
					out = out[:bytes.LastIndexByte(out, '\n')+1]
				}
				logs[i] = strings.TrimSpace(redactCIEvidence(string(out), env))
				if truncated {
					logs[i] += "\nFailed-step log truncated."
				}
			}
		})
	}
	wg.Wait()
	for i, run := range failures {
		fmt.Fprintf(&result, "\nActions run %d %s (%s)\n%s\n", run.ID, SummarizeDiagnostic(redactCIEvidence(run.Name, env)), run.Conclusion, logs[i])
	}
	return result.String(), nil
}

// readCIEvidence uses the daemon identity, caps captured output while gh is
// running, and shares the caller's deadline. Interactive commands and direct
// worker-selected arguments never enter this path.
func readCIEvidence(ctx context.Context, env []string, limit int, args ...string) ([]byte, bool, error) {
	cmd := ghcli.Command(ctx, "gh", env, 100*time.Millisecond, args...)
	stdout := drainedCIOutput{ciOutput: ciOutput{limit: limit}}
	stderr := drainedCIOutput{ciOutput: ciOutput{limit: maxCILog}}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		cause := err
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		detail := stderr.buf.String()
		// WaitDelay can force-close inherited pipes after a nonzero exit, so
		// an undrained stderr is as untrustworthy as an overflowing one.
		if stderr.truncated || !stderr.drained {
			detail = redactTruncatedCIStderr(detail, env)
		}
		full := redactCIEvidence(detail, env)
		var exit *exec.ExitError
		folded := strings.Join(strings.Fields(full), " ")
		return nil, false, &ciReadError{
			cause: cause,
			// Classify the full redacted detail once, at the capture boundary,
			// before the 240-rune presentation cap can hide a permanent status.
			retryable: ctx.Err() == nil && stdout.drained && stderr.drained &&
				!stdout.truncated && !stderr.truncated &&
				errors.As(err, &exit) && exit.ExitCode() > 0 &&
				!httpClientErrorPattern.MatchString(folded) && isTransientCLIError(folded),
			summary: SummarizeDiagnostic(full),
		}
	}
	if stdout.truncated && limit == maxCIMetadata {
		return nil, false, errors.New("GitHub CI metadata exceeded the output limit")
	}
	return stdout.buf.Bytes(), stdout.truncated, nil
}

// ciReadError carries one failed CI evidence attempt. The retry decision is
// made once, here at the capture boundary, from the full redacted detail; the
// wrapper only exposes the same redacted, bounded, single-line cause as
// before, and Unwrap preserves the *exec.ExitError or context error.
type ciReadError struct {
	cause     error
	summary   string
	retryable bool
}

func (e *ciReadError) Error() string {
	if e.summary != "" {
		return "GitHub CLI: " + e.summary + " (" + e.cause.Error() + ")"
	}
	return "GitHub CLI returned no error detail: " + e.cause.Error()
}

func (e *ciReadError) Unwrap() error { return e.cause }

// readCIEvidenceRetried wraps only the fixed production CI evidence reads
// (`pr view`, `run list`, `run view --log-failed`) in the bounded read-only
// retry: the same readRetryDelays budget as other pure reads, classified at
// the capture boundary (see ciReadError). Cancellation at loop entry, in
// flight or during the backoff returns immediately while preserving the
// context identity and the latest safe attempt diagnostic; a dead caller
// context never retries. Every command argument is fixed by this file, never
// caller or user supplied.
func (c *Client) readCIEvidenceRetried(ctx context.Context, env []string, limit int, args ...string) ([]byte, bool, error) {
	delays := c.readRetryDelays()
	var last *ciReadError // latest failed attempt with a safe diagnostic
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, false, ciReadCancelled(err, last)
		}
		out, truncated, err := readCIEvidence(ctx, env, limit, args...)
		var read *ciReadError
		if errors.As(err, &read) && read.summary != "" {
			last = read
		}
		if err == nil || truncated {
			return out, truncated, err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			// Cancelled in flight: keep the typed error only when it already
			// carries the context identity and a safe diagnostic; any other
			// failure must not hide the previous attempt's safe explanation.
			if read != nil && read.summary != "" && errors.Is(err, ctxErr) {
				return out, truncated, err
			}
			return out, truncated, ciReadCancelled(ctxErr, last)
		}
		if attempt >= len(delays) || read == nil || !read.retryable {
			return out, truncated, err
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ciReadCancelled(ctx.Err(), last)
		case <-timer.C:
		}
	}
}

// ciReadCancelled binds the cancellation identity to the latest failed
// attempt's redacted single-line diagnostic; both stay unwrappable.
func ciReadCancelled(ctxErr error, last *ciReadError) error {
	if last == nil {
		return ctxErr
	}
	return fmt.Errorf("%w (last failed attempt: %w)", ctxErr, last)
}

type ciOutput struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (w *ciOutput) Write(p []byte) (int, error) {
	size := min(len(p), w.limit-w.buf.Len())
	w.truncated = w.truncated || size < len(p)
	w.buf.Write(p[:size])
	return len(p), nil
}

// drainedCIOutput combines the bounded capture with a positive EOF check:
// exec can report an ExitError even after WaitDelay force-closes inherited
// pipes, so a nonzero exit alone never proves an output stream completed.
type drainedCIOutput struct {
	ciOutput
	drained bool
}

func (c *drainedCIOutput) ReadFrom(r io.Reader) (int64, error) {
	n, err := io.Copy(&c.ciOutput, r)
	c.drained = err == nil
	return n, err
}

// The capture cap may cut off bytes needed by the regular redactors, such as
// the rest of a configured token, a closing quote, or the @ after URL userinfo.
func redactTruncatedCIStderr(detail string, env []string) string {
	tokenSuffixLen := 0
	for _, kv := range env {
		token := ciAuthToken(kv)
		for n := min(len(detail), len(token)); n > tokenSuffixLen; n-- {
			if strings.HasSuffix(detail, token[:n]) {
				tokenSuffixLen = n
				break
			}
		}
	}
	if tokenSuffixLen > 0 {
		detail = detail[:len(detail)-tokenSuffixLen] + redacted
	}
	detail = ciOpenCredentialQuote.ReplaceAllString(detail, "${1}"+redacted)
	return ciPartialURLAuthority.ReplaceAllString(detail, "${1}"+redacted)
}

func ciAuthToken(kv string) string {
	name, value, _ := strings.Cut(kv, "=")
	switch name {
	case "GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
		return value
	default:
		return ""
	}
}

func redactCIEvidence(detail string, env []string) string {
	for _, kv := range env {
		if token := ciAuthToken(kv); token != "" {
			detail = strings.ReplaceAll(detail, token, redacted)
		}
	}
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, detail)
	detail = RedactDiagnostic(detail)
	return ciCredentialAssignment.ReplaceAllString(detail, "${1}[REDACTED]")
}
