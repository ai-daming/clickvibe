package node

// Runner-side cross-platform verification (#828). An idle Runner with a free
// slot polls the Server's platform-verify/claim route with its own real
// runtime.GOOS/GOARCH, receives a short-lived verification lease for one
// pending request that matches its platform and authorization, fetches the
// pinned candidate through the existing Git Smart HTTP channel at the exact
// Head SHA using the lease, runs only the requested acceptance commands in an
// isolated attempt workspace, and posts one receipt carrying the real
// execution facts. The raw claim key never appears on this wire: the
// original Team is authenticated by the Server out of band, and this Runner
// authenticates with the execution Bearer token plus the verification lease.
//
// Failure behaviour: a candidate-fetch or validation failure posts an
// all-untested receipt with a bounded, redacted cause instead of waiting out
// the lease; commands that do not start inside the lease window are marked
// untested with an explicit gap; a started command killed by its bound is
// failed with its bounded output as cause. An interrupted Runner leaves no
// receipt — the lease expires, the Server returns the request to pending and
// the next attempt re-runs it in a fresh attempt workspace. A late or
// duplicate receipt can only ever be answered stale or duplicate by the
// Server, so it never overwrites the current conclusion; this side posts at
// most once per attempt and keeps no retry beyond the lease window.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/gitexec"
	p "github.com/ai-daming/clickvibe/apps/internal/protocol"
)

const (
	// verifyDirName keeps every attempt workspace under one runtime-root
	// directory the ordinary claim sweep never touches (foreign names are
	// never swept); each attempt cleans up its own directory.
	verifyDirName = "platform-verify"

	// verifyPollInterval is the idle claim poll cadence. The Server answers
	// 204 when nothing matches, so an idle Runner pays one small POST.
	verifyPollInterval = 15 * time.Second

	// verifyLeaseMargin reserves time for the receipt POST itself inside
	// the lease window; commands are never started in the margin.
	verifyLeaseMargin = 15 * time.Second

	// verifyCommandTimeout is the hard per-command ceiling even when the
	// lease window is wider; a wedged acceptance command still ends.
	verifyCommandTimeout = 10 * time.Minute

	// verifyMaxOutput bounds the captured command output kept as a failure
	// cause; it never carries chat or model output, only the command's own
	// diagnostics, redacted on the way into the receipt.
	verifyMaxOutput = 4 << 10

	// verifyPostLimit bounds one platform-verify response body.
	verifyPostLimit = 1 << 20
)

// claimPlatformVerify polls for one matching verification request. A 204
// answers (nil, nil); a returned claim is validated before use.
func (c *Client) claimPlatformVerify(ctx context.Context) (*p.PlatformVerifyClaim, error) {
	poll := p.PlatformVerifyClaimPoll{HostOS: runtime.GOOS, HostArch: runtime.GOARCH}
	var claim p.PlatformVerifyClaim
	found, err := c.verifyPost(ctx, p.PlatformVerifyClaimPath, nil, poll, &claim)
	if err != nil || !found {
		return nil, err
	}
	if err := claim.Validate(); err != nil {
		return nil, fmt.Errorf("platform verify: invalid claim: %w", err)
	}
	return &claim, nil
}

// postPlatformVerifyReceipt answers the lease with the execution receipt and
// returns the Server's acknowledgement. Transport failures retry inside the
// lease window; a stale or conflicting ack is reported, never acted on.
func (c *Client) postPlatformVerifyReceipt(ctx context.Context, claim *p.PlatformVerifyClaim, receipt p.PlatformVerifyReceipt) (string, error) {
	header := map[string]string{p.PlatformVerifyLeaseHeader: claim.Lease}
	until := claim.LeaseUntil
	if time.Until(until) <= 0 {
		until = time.Now().Add(time.Second)
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	var ack p.PlatformVerifyReceiptAck
	for {
		found, err := c.verifyPost(ctx, p.PlatformVerifyReceiptPath, header, receipt, &ack)
		if err == nil {
			if !found {
				return "", errors.New("platform verify: receipt answered without an acknowledgement")
			}
			if err := ack.Validate(); err != nil {
				return "", fmt.Errorf("platform verify: invalid receipt acknowledgement: %w", err)
			}
			return ack.Outcome, nil
		}
		// Only an ambiguous transport failure inside the lease window may
		// retry: the Server deduplicates an exact replay as duplicate.
		if ctx.Err() != nil || !canRetry("platform-verify/receipt", err) {
			return "", err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// verifyPost is the platform-verify transport: one POST on the existing
// authenticated execution channel with the Bearer token, optional extra
// headers (the verification lease), and the runner identity headers. The
// original Team's claim key is never attached. 204 reports false; 200 decodes
// out; anything else is a bounded, redacted server failure.
func (c *Client) verifyPost(ctx context.Context, op string, extra map[string]string, in, out any) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, e := json.Marshal(in)
	if e != nil {
		return false, e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, c.server+"/api/v1/exec/"+op, bytes.NewReader(data))
	if e != nil {
		return false, e
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	for k, v := range extra {
		req.Header.Set(k, v)
	}
	if c.runnerID != "" {
		req.Header.Set("X-ClickVibe-Runner-ID", c.runnerID)
		req.Header.Set("X-ClickVibe-Runner-Name", c.runnerName)
	}
	resp, e := c.http.Do(req)
	if e != nil {
		return false, e
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return false, nil
	case http.StatusConflict:
		return false, ErrRevoked
	case http.StatusOK:
		b, e := io.ReadAll(io.LimitReader(resp.Body, verifyPostLimit+1))
		if e != nil {
			return false, e
		}
		if len(b) > verifyPostLimit {
			return false, errors.New("platform verify: response exceeds 1 MiB")
		}
		if out != nil {
			return true, json.Unmarshal(b, out)
		}
		return true, nil
	default:
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return false, &serverFailure{
			msg:       fmt.Sprintf("HTTP %d: %s", resp.StatusCode, b),
			status:    resp.StatusCode,
			transient: false,
		}
	}
}

// platformVerifyLoop runs beside the ordinary claim loop while the Runner
// serves. It polls only when a team slot is free, so a loaded Runner stays
// an ordinary claimer; one verification runs at a time.
func platformVerifyLoop(ctx context.Context, cfg Config, client *Client, logger *slog.Logger, active *atomic.Int64) {
	ticker := time.NewTicker(verifyPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if int(active.Load()) >= cfg.Capacity {
			continue
		}
		claim, err := client.claimPlatformVerify(ctx)
		if err != nil {
			if ctx.Err() == nil {
				// An older Server answers 404 for the new operation; the
				// poll disables itself once instead of warning every cycle,
				// and ordinary claiming is never affected.
				var sf *serverFailure
				if errors.As(err, &sf) && sf.status == http.StatusNotFound {
					logger.Info("platform verify unavailable on this server; poll disabled")
					return
				}
				logger.Warn("platform verify claim failed", "err", client.localFailure(err))
			}
			continue
		}
		if claim == nil {
			continue
		}
		logger.Info("platform verify claimed",
			"request", claim.Request.RequestID,
			"attempt", claim.Attempt,
			"issue", claim.Request.Binding.Issue,
			"session", p.RunSession(claim.Request.Binding.OriginSession))
		outcome, err := client.runPlatformVerify(ctx, cfg, claim)
		if err != nil {
			logger.Warn("platform verify failed", "request", claim.Request.RequestID, "err", client.localFailure(err))
			continue
		}
		logger.Info("platform verify receipted", "request", claim.Request.RequestID, "ack", outcome)
	}
}

// runPlatformVerify executes one claimed verification inside its own
// attempt workspace and posts the receipt. The workspace is removed on
// return; an interrupted Runner's leftovers are reclaimed by the next
// attempt for the same request, and the expired lease makes any interrupted
// state inert on the Server.
func (c *Client) runPlatformVerify(ctx context.Context, cfg Config, claim *p.PlatformVerifyClaim) (string, error) {
	req := claim.Request
	dir := filepath.Join(cfg.Runtime, verifyDirName, req.RequestID+"-"+strconv.Itoa(claim.Attempt))
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("platform verify: clear attempt workspace: %s", redact(cfg.Runtime, err))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("platform verify: create attempt workspace: %s", redact(cfg.Runtime, err))
	}
	// Every attempt cleans up after itself; an interrupted attempt's
	// leftovers are cleared by the next attempt for the same request, and
	// the expired lease keeps them inert on the Server meanwhile.
	defer os.RemoveAll(dir)
	receipt := c.executePlatformVerify(ctx, dir, claim)
	if err := receipt.ValidateFor(req, claim.Attempt); err != nil {
		return "", fmt.Errorf("platform verify: built receipt does not answer the request: %w", err)
	}
	return c.postPlatformVerifyReceipt(ctx, claim, *receipt)
}

// executePlatformVerify fetches the pinned candidate and runs the requested
// commands. It always returns a structurally valid receipt: every execution
// outcome is explicit, never a silent pass.
func (c *Client) executePlatformVerify(ctx context.Context, dir string, claim *p.PlatformVerifyClaim) *p.PlatformVerifyReceipt {
	req := claim.Request
	work, err := c.fetchVerifyCandidate(ctx, dir, claim)
	if err != nil {
		return untestedVerifyReceipt(req, claim,
			"candidate fetch failed: "+p.DiagnosticTail(err.Error()), nil)
	}
	results := make([]p.PlatformVerifyCommandResult, 0, len(req.Commands))
	var gaps []string
	ranAny := false
	var startedAt, endedAt time.Time
	for _, cmd := range req.Commands {
		left := time.Until(claim.LeaseUntil) - verifyLeaseMargin
		if ctx.Err() != nil {
			left = 0
		}
		if left <= 0 {
			cause := "verification lease window closed before the command started"
			if ctx.Err() != nil {
				cause = "runner is shutting down before the command started"
			}
			results = append(results, untestedVerifyCommand(cmd, cause))
			gaps = append(gaps, "not started on this platform: "+cmd.Name)
			continue
		}
		res := runVerifyCommand(ctx, work, cmd, min(left, verifyCommandTimeout))
		if res.Outcome != p.PlatformVerifyUntested {
			if !ranAny {
				startedAt = res.StartedAt
				ranAny = true
			}
			endedAt = res.EndedAt
		}
		results = append(results, res)
	}
	outcome := p.PlatformVerifyOutcome(results)
	receipt := &p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   claim.Attempt,
		Actual:    p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   outcome,
		Commands:  results,
		Gaps:      gaps,
	}
	if ranAny {
		receipt.StartedAt, receipt.EndedAt = startedAt.UTC(), endedAt.UTC()
	}
	switch outcome {
	case p.PlatformVerifyFailed:
		receipt.Cause = failedVerifyCause(results)
	case p.PlatformVerifyUntested:
		receipt.Cause = "not every requested command completed on this platform"
	}
	return receipt
}

// fetchVerifyCandidate materializes the candidate checkout at the exact
// Head SHA through the existing Git Smart HTTP channel under the
// verification lease. The lease credential lives only in the fetch
// subprocess environment, never in argv, config or the checkout.
func (c *Client) fetchVerifyCandidate(ctx context.Context, dir string, claim *p.PlatformVerifyClaim) (string, error) {
	binding := claim.Request.Binding
	if err := binding.Validate(); err != nil {
		return "", fmt.Errorf("platform verify: invalid binding: %w", err)
	}
	format := "sha1"
	if len(binding.Head) == 64 {
		format = "sha256"
	}
	repo := filepath.Join(dir, "repo.git")
	for _, step := range [][]string{
		{"init", "-q", "--bare", "--template=", "--object-format=" + format, repo},
		{"-C", repo, "fetch", "--no-tags", "--no-write-fetch-head", "--no-recurse-submodules", "--",
			c.verifyRemoteURL(), binding.Base + ":refs/clickvibe/verify/" + binding.Base,
			binding.Head + ":refs/clickvibe/verify/" + binding.Head},
	} {
		ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		cmd := gitexec.Command(ctx, step...)
		cmd.Env = append(cmd.Env, c.verifyGitEnv(claim.Lease)...)
		var diag gitDiagnostic
		cmd.Stderr = &diag
		err := cmd.Run()
		cancel()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", step[0], err, p.Diagnostic(diag.String()))
		}
	}
	work := filepath.Join(dir, "work")
	for _, step := range [][]string{
		{"clone", "-q", "--local", "--no-tags", "--no-hardlinks", "--template=", repo, work},
		{"-C", work, "checkout", "-q", "--detach", binding.Head},
	} {
		ctx, cancel := context.WithTimeout(ctx, p.GitTransferTimeout)
		cmd := gitexec.Command(ctx, step...)
		var diag gitDiagnostic
		cmd.Stderr = &diag
		err := cmd.Run()
		cancel()
		if err != nil {
			return "", fmt.Errorf("git %s: %w: %s", step[0], err, p.Diagnostic(diag.String()))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	cmd := gitexec.Command(ctx, "-C", work, "rev-parse", "HEAD")
	var out bytes.Buffer
	cmd.Stdout = &out
	var diag gitDiagnostic
	cmd.Stderr = &diag
	err := cmd.Run()
	cancel()
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w: %s", err, p.Diagnostic(diag.String()))
	}
	if got := strings.TrimSpace(out.String()); got != binding.Head {
		return "", fmt.Errorf("platform verify: fetched head %s is not the pinned candidate", got)
	}
	return work, nil
}

// verifyRemoteURL is the Server's read-only Git Smart HTTP endpoint.
func (c *Client) verifyRemoteURL() string {
	return c.server + "/api/v1/exec/" + strings.TrimSuffix(p.ExecGitPath, "/")
}

// verifyGitEnv scopes the transport credentials (Bearer token plus the
// verification lease) to one fetch subprocess. They never enter argv, the
// repository config, clone remotes or any acceptance command's environment.
func (c *Client) verifyGitEnv(lease string) []string {
	return []string{"GIT_CONFIG_COUNT=8",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer " + c.token,
		"GIT_CONFIG_KEY_1=http.extraHeader", "GIT_CONFIG_VALUE_1=" + p.PlatformVerifyLeaseHeader + ": " + lease,
		"GIT_CONFIG_KEY_2=http.followRedirects", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=protocol.allow", "GIT_CONFIG_VALUE_3=never",
		"GIT_CONFIG_KEY_4=protocol.http.allow", "GIT_CONFIG_VALUE_4=always",
		"GIT_CONFIG_KEY_5=protocol.https.allow", "GIT_CONFIG_VALUE_5=always",
		"GIT_CONFIG_KEY_6=uploadpack.allowAnySHA1InWant", "GIT_CONFIG_VALUE_6=true",
		"GIT_CONFIG_KEY_7=fetch.negotiationAlgorithm", "GIT_CONFIG_VALUE_7=noop"}
}

// verifyCommandEnv is the acceptance command's whole environment: the
// ambient environment minus credential-shaped names, so no ClickVibe
// credential or server secret can leak into a project command.
func verifyCommandEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(name)
		if strings.HasPrefix(upper, "CLICKVIBE") || strings.HasPrefix(upper, "CV_") ||
			strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") || strings.Contains(upper, "PASSWORD") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "LC_ALL=C")
}

// runVerifyCommand executes one requested command in the candidate checkout
// under one bound. A command that starts records its real window and exit
// code; a kill by the bound is failed with the bounded output as cause — an
// executed command is never downgraded to untested.
func runVerifyCommand(ctx context.Context, work string, cmd p.PlatformVerifyCommand, bound time.Duration) p.PlatformVerifyCommandResult {
	cctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	exe := verifyCommandContext(cctx, cmd.Argv...)
	exe.Dir = work
	exe.Env = verifyCommandEnv()
	var out boundedBuffer
	exe.Stdout, exe.Stderr = &out, &out
	started := time.Now()
	err := exe.Run()
	ended := time.Now()
	res := p.PlatformVerifyCommandResult{
		Name:      cmd.Name,
		Argv:      cmd.Argv,
		StartedAt: started.UTC(),
		EndedAt:   ended.UTC(),
	}
	switch {
	case ctx.Err() != nil:
		// The runner is shutting down; the whole lease window is gone and
		// this attempt cannot post a meaningful result either way.
		return untestedVerifyCommand(cmd, "runner is shutting down during the command")
	case err != nil:
		res.Outcome = p.PlatformVerifyFailed
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code := exit.ExitCode()
			res.ExitCode = &code
		}
		cause := fmt.Sprintf("exited abnormally: %v: %s", err, p.DiagnosticTail(out.String()))
		if cctx.Err() != nil {
			cause = fmt.Sprintf("killed after the %s bound: %s", bound, p.DiagnosticTail(out.String()))
		}
		res.Cause = cause
	default:
		res.Outcome = p.PlatformVerifyPassed
		code := 0
		res.ExitCode = &code
	}
	return res
}

// boundedBuffer keeps only the first verifyMaxOutput bytes of command output.
type boundedBuffer struct{ buf bytes.Buffer }

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if remaining := verifyMaxOutput - b.buf.Len(); remaining > 0 {
		_, _ = b.buf.Write(data[:min(remaining, len(data))])
	}
	return len(data), nil
}

func (b *boundedBuffer) String() string { return b.buf.String() }

// untestedVerifyCommand marks one requested command explicitly unexecuted.
func untestedVerifyCommand(cmd p.PlatformVerifyCommand, cause string) p.PlatformVerifyCommandResult {
	return p.PlatformVerifyCommandResult{
		Name:    cmd.Name,
		Argv:    cmd.Argv,
		Outcome: p.PlatformVerifyUntested,
		Cause:   p.DiagnosticTail(cause),
	}
}

// untestedVerifyReceipt is the failure receipt: nothing ran, every command
// names why, and the bounded cause explains the attempt's fate.
func untestedVerifyReceipt(req p.PlatformVerifyRequest, claim *p.PlatformVerifyClaim, cause string, gaps []string) *p.PlatformVerifyReceipt {
	results := make([]p.PlatformVerifyCommandResult, 0, len(req.Commands))
	for _, cmd := range req.Commands {
		results = append(results, untestedVerifyCommand(cmd, cause))
	}
	if len(gaps) == 0 {
		gaps = []string{"no command started on this platform"}
	}
	return &p.PlatformVerifyReceipt{
		RequestID: req.RequestID,
		Binding:   req.Binding,
		Attempt:   claim.Attempt,
		Actual:    p.PlatformTarget{HostOS: runtime.GOOS, HostArch: runtime.GOARCH},
		Entry:     p.PlatformVerifyEntry,
		Scope:     req.Scope,
		Outcome:   p.PlatformVerifyUntested,
		Commands:  results,
		Cause:     cause,
		Gaps:      gaps,
	}
}

// failedVerifyCause folds the failed commands' bounded causes into one
// receipt cause line, ordered as the commands ran.
func failedVerifyCause(results []p.PlatformVerifyCommandResult) string {
	var parts []string
	for _, r := range results {
		if r.Outcome == p.PlatformVerifyFailed {
			parts = append(parts, r.Name+": "+r.Cause)
		}
	}
	return p.DiagnosticTail(strings.Join(parts, "; "))
}
