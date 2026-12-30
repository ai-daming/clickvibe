// Package roleprobe provides the minimal read-only tool channel probe used by
// standalone initialization (Issue #1026). It is the shared contract between
// the Team and Intake launch paths: one structured tool definition, one
// bounded handler that reads a fixed file inside a controlled directory, and
// one failure classifier that keeps login, quota, connection, CLI and tool
// failures distinct without carrying credentials.
package roleprobe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// FileName is the single fixed file the probe tool can read inside the
// controlled probe directory. The model never supplies a path.
const FileName = "probe.txt"

// ToolName is the structured read-only probe tool advertised to the model
// CLI; receiving and successfully executing this tool request is the proof
// that the role's tool channel works.
const ToolName = "cv_probe_read"

// FailureKind classifies one probe failure for the initialization report.
// The values are stable, secret-free stage names.
type FailureKind string

// Failure kinds.
const (
	FailureLogin      FailureKind = "login"
	FailureQuota      FailureKind = "quota"
	FailureConnection FailureKind = "connection"
	FailureCLI        FailureKind = "cli"
	FailureTool       FailureKind = "tool"
	FailureCancelled  FailureKind = "cancelled"
)

// Result is the verified outcome of one role tool probe. OK is true only
// when the CLI completed and the structured probe tool request was received
// and executed successfully; model text alone never produces OK.
type Result struct {
	OK            bool        `json:"ok"`
	ToolCalled    bool        `json:"tool_called"`
	ToolSucceeded bool        `json:"tool_succeeded"`
	Failure       FailureKind `json:"failure,omitempty"`
	Cause         string      `json:"cause,omitempty"`
}

// Prepare creates the controlled probe directory's fixed read-only file and
// returns its absolute path. It refuses an existing path so a stale or
// pre-planted file cannot silently satisfy the probe.
func Prepare(workDir string) (string, error) {
	if !filepath.IsAbs(workDir) {
		return "", fmt.Errorf("probe work directory must be absolute")
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(workDir, FileName)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString("clickvibe-init-role-tool-probe\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// Probe receives the real tool calls from the CLI's MCP transport and keeps
// the bounded outcome. Its handler only ever reads the single fixed file it
// was constructed with.
type Probe struct {
	path string

	mu        sync.Mutex
	called    int
	succeeded int
	lastErr   string
}

// New creates a probe bound to the fixed probe file.
func New(path string) *Probe { return &Probe{path: path} }

// Definitions returns the single minimal read-only tool offered to the CLI.
func (p *Probe) Definitions() []modeltools.Definition {
	return []modeltools.Definition{{
		Name:        ToolName,
		Description: "Read the fixed read-only initialization probe file. Call it once with name probe.txt; it performs no writes and accesses no project or service data.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","enum":["` + FileName + `"],"description":"The fixed read-only probe file name."}},"required":["name"],"additionalProperties":false}`),
	}}
}

// Call is the modeltools.Handler tool callback. It records only bounded
// secret-free facts; the file contents are never returned to the model or
// logged. Unknown tools and malformed arguments are refused.
func (p *Probe) Call(_ string, name string, args json.RawMessage) modeltools.Result {
	if name != ToolName {
		return modeltools.Reply("", fmt.Errorf("probe only permits %s", ToolName))
	}
	var req struct {
		Name string `json:"name"`
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(new(any)) != io.EOF || req.Name != FileName {
		p.record(false, "invalid probe arguments")
		return modeltools.Reply("", errors.New("call the probe with exactly {\"name\":\"probe.txt\"}"))
	}
	data, err := os.ReadFile(p.path)
	if err != nil || len(data) == 0 {
		p.record(false, "probe file unavailable")
		return modeltools.Reply("", errors.New("probe file unavailable"))
	}
	p.record(true, "")
	return modeltools.Reply(fmt.Sprintf("read %d bytes from %s", len(data), FileName), nil)
}

func (p *Probe) record(success bool, cause string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.called++
	if success {
		p.succeeded++
	} else {
		p.lastErr = cause
	}
}

// Outcome reports the structured tool receipt.
func (p *Probe) Outcome() Result {
	p.mu.Lock()
	defer p.mu.Unlock()
	res := Result{
		OK:            p.called > 0 && p.succeeded > 0,
		ToolCalled:    p.called > 0,
		ToolSucceeded: p.succeeded > 0,
	}
	if res.OK {
		return res
	}
	res.Failure = FailureTool
	switch {
	case p.called == 0:
		res.Cause = "CLI completed without calling the read-only probe tool"
	case p.lastErr != "":
		res.Cause = "probe tool call failed: " + p.lastErr
	default:
		res.Cause = "probe tool call did not succeed"
	}
	return res
}

// Prompt is the fixed, side-effect-free probe instruction. It never carries
// project material, task content or service credentials.
func Prompt(role string) string {
	return fmt.Sprintf("This is the ClickVibe initialization check for the %s role tool entry. Call the tool %s exactly once with the arguments {\"name\":\"%s\"} to verify the read-only tool channel in this isolated probe directory. Do not use any other tool, do not run commands, and do not modify files. After the tool returns, reply with one short sentence; do not claim a result the tool did not return.", role, ToolName, FileName)
}

// ResultFromRun turns one completed launch and its tool receipt into the
// probe result. A non-nil launch error is classified; otherwise only a
// received and successfully executed tool request counts as success.
func (p *Probe) ResultFromRun(argv []string, err error) Result {
	if err != nil {
		kind, cause := ClassifyError(argv, err)
		return Result{Failure: kind, Cause: cause}
	}
	return p.Outcome()
}

type modelFailureProvider interface {
	ModelFailure() protocol.ModelFailure
}

func modelFailureOf(err error) (protocol.ModelFailure, bool) {
	for err != nil {
		if p, ok := err.(modelFailureProvider); ok {
			return p.ModelFailure(), true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return protocol.ModelFailure{}, false
		}
		err = u.Unwrap()
	}
	return protocol.ModelFailure{}, false
}

func containsAny(s string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

func loginText(low string) bool {
	return containsAny(low,
		"not logged in", "logged out", "login required", "please log in", "please login",
		"re-run `codex login`", "codex login", "sign in", "authentication failed",
		"invalid api key", "invalid credentials", "bad credentials", "invalid token",
		"unauthorized", "http 401", "http 403", "error: 401", "error: 403",
		"401 unauthorized", "403 forbidden", "credentials", "未登录", "请登录", "登录失败")
}

// ClassifyError classifies one failed role probe into the five user-facing
// failure stages. The cause is bounded, single-line and has configured
// credential values removed; it never invents a cause for an unknown error.
func ClassifyError(argv []string, err error) (FailureKind, string) {
	cause := Sanitize(err.Error())
	low := strings.ToLower(cause)
	switch {
	case errors.Is(err, context.Canceled) || containsAny(low, "context canceled", "interrupted"):
		return FailureCancelled, cause
	case containsAny(low, "filesystem isolation", "sandbox unavailable", "sandbox_apply", "sandbox:", "sandbox writable:", "sandbox dir:", "sandbox readable:", "sandbox argv"):
		// Isolation construction/application is a CLI launch capability
		// failure, not a model quota or login refusal.
		return FailureCLI, cause
	case containsAny(low, "tool endpoint", "mcp endpoint", "model tools:"):
		return FailureTool, cause
	}

	mf, has := modelFailureOf(err)
	if !has {
		mf = protocol.ClassifyModelFailure(argv, cause, time.Now())
	}
	switch mf.Kind {
	case protocol.ModelFailureBilling, protocol.ModelFailureQuotaWindow, protocol.ModelFailureRateLimit:
		return FailureQuota, cause
	case protocol.ModelFailureTransient:
		return FailureConnection, cause
	}
	if containsAny(low, "quota exceeded", "insufficient quota", "out of quota", "exceeded your quota",
		"usage limit", "credit balance", "配额", "额度不足", "余额不足", "使用上限") {
		return FailureQuota, cause
	}
	if loginText(low) {
		return FailureLogin, cause
	}
	if containsAny(low, "connection refused", "no such host", "i/o timeout", "deadline exceeded",
		"timed out", "timeout", "network is unreachable", "connection reset", "tls",
		"certificate", "proxyconnect", "unexpected eof", "broken pipe", "超时", "连接失败", "无法连接") {
		return FailureConnection, cause
	}
	// Any remaining launch, CLI state, configuration or output-shape failure
	// belongs to the configured CLI entry; the bounded cause stays present.
	return FailureCLI, cause
}

// Sanitize removes configured credential values from a diagnostic, collapses
// it to one bounded line and masks recognized credential patterns. It is the
// only path a cause takes into a report.
func Sanitize(s string) string {
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || len(v) < 4 || !procenv.CredentialEntry(k) {
			continue
		}
		s = strings.ReplaceAll(s, v, "[redacted]")
	}
	return protocol.DiagnosticTail(strings.TrimSpace(s))
}
