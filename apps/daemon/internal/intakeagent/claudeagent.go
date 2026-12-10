package intakeagent

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
)

// Claude backend reuses the Codex stream bounds.
const (
	claudeEventLimit  = codexEventLimit
	claudeStreamLimit = 16 << 20
)

// ClaudeAgent runs the Claude Code CLI in restricted read-only mode
// over the same prepared snapshots and cache as Pi and Codex. Every
// invocation is one stream-json turn: one user message on stdin, one
// terminal result on stdout. The CLI runs with an isolated private
// HOME/CLAUDE_CONFIG_DIR/TMPDIR, no project settings or plugins, a strict
// empty MCP config, and only explicitly permitted read tools.
type ClaudeAgent struct {
	snapshots     *PiAgent
	attachmentDir string
	model         string
	bin           string
	conn          *ModelConnection
	env           map[string]string
}

// NewClaudeAgent returns a Claude-backed Agent. env is the explicit
// environment map used to resolve provider credentials; nil falls back to
// the daemon's native environment.
func NewClaudeAgent(opts PiOptions, attachmentDir string, env map[string]string) *ClaudeAgent {
	return &ClaudeAgent{
		snapshots:     NewPiAgent(opts),
		attachmentDir: attachmentDir,
		model:         opts.Model,
		bin:           "claude",
		conn:          opts.Connection,
		env:           env,
	}
}

func claudeFailure(phase, cause string) error {
	return fmt.Errorf("claude %s: %s", phase, cause)
}

// Intake mirrors the Codex intake: same snapshot preparation and branch
// error semantics, same prompt, and the same phase/evidence/candidate
// validation over the parsed result.
func (a *ClaudeAgent) Intake(ctx context.Context, req Request) (Result, error) {
	phase := "clarification"
	if req.phase == phaseSummary {
		phase = "summary"
		if req.authority.messageID == "" {
			return Result{}, claudeFailure(phase, "confirmed authority required")
		}
	}
	protocols, err := protocol.LoadIntake(a.snapshots.skillsDir)
	if err != nil {
		return Result{}, claudeFailure(phase, "intake protocol unavailable")
	}
	var snap string
	var cleanup func()
	if req.checkRepo {
		snap, cleanup, err = a.snapshots.prepareBranch(ctx, req.Repo, req.BaseBranch, req.GHConfigDir, req.explicitBranch)
	} else {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		snap, cleanup, err = emptyIntakeScope()
	}
	if err != nil {
		var branchErr *branchPreparationError
		if errors.As(err, &branchErr) {
			if errors.Is(err, errInvalidBranch) || errors.Is(err, errMissingRemoteBranch) {
				return Result{}, &branchPreparationError{backend: "claude", branch: branchErr.branch, cause: codexSnapshotError(phase, branchErr.cause)}
			}
			err = branchErr.cause
		}
		return Result{}, codexSnapshotError(phase, err)
	}
	defer cleanup()

	out, err := a.invoke(ctx, phase, snap, req.checkRepo, req.reportProgress, req.Observe, func(scope *codexScope) []codexInput {
		scoped, skipped, images := scope.attachments(req, a.attachmentDir)
		prompt := buildIntakePrompt(scoped, skipped, protocols)
		prompt += "\n只能使用 Read、Grep、Glob 只读工具。仓库路径相对于快照根目录；文本附件内容直接附在下文，截图作为图像直接提供。"
		aliases := make([]string, 0, len(scope.files))
		for alias := range scope.files {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			prompt += "\n\n[" + alias + " 原文]\n" + scope.files[alias]
		}
		return append([]codexInput{{Type: "text", Text: prompt}}, images...)
	})
	if err != nil {
		return Result{}, err
	}
	res, err := parseIntakePhaseResult(out, req.phase)
	if err != nil {
		return Result{}, claudeFailure(phase, "invalid result JSON")
	}
	if err := validatePhaseResult(res, req); err != nil {
		return Result{}, claudeFailure(phase, "result violates the intake contract")
	}
	if res.Intent == IntentAlreadySatisfied {
		if err := verifyPreflightEvidence(snap, res.PreflightEvidence); err != nil {
			return Result{}, claudeFailure(phase, "already_satisfied evidence is absent from the snapshot")
		}
	}
	return res, nil
}

// Dedupe runs the narrow prompt over an empty scope with every tool
// disabled, and only accepts a duplicate inside the candidate list.
func (a *ClaudeAgent) Dedupe(ctx context.Context, req DedupeRequest) (DedupeResult, error) {
	const phase = "dedupe"
	snap, cleanup, err := emptyIntakeScope()
	if err != nil {
		return DedupeResult{}, claudeFailure(phase, "temporary scope unavailable")
	}
	defer cleanup()
	out, err := a.invoke(ctx, phase, snap, false, nil, req.Observe, func(*codexScope) []codexInput {
		return []codexInput{{Type: "text", Text: buildDedupePrompt(req)}}
	})
	if err != nil {
		return DedupeResult{}, err
	}
	var res struct {
		DuplicateIssue *int `json:"duplicate_issue"`
	}
	if err := parseBoundedJSON(out, &res); err != nil || res.DuplicateIssue == nil {
		return DedupeResult{}, claudeFailure(phase, "invalid result JSON or dedupe contract")
	}
	if *res.DuplicateIssue == 0 {
		return DedupeResult{}, nil
	}
	for _, c := range req.Candidates {
		if c.Number == *res.DuplicateIssue {
			return DedupeResult{DuplicateIssue: *res.DuplicateIssue}, nil
		}
	}
	return DedupeResult{}, claudeFailure(phase, "result references an issue outside the candidate list")
}

// resolveCredentials selects the provider endpoint and credential. With a
// Connection, the protocol must be exactly anthropic-messages, BaseURL and
// a concrete (nonblank, non-"default") model are mandatory, and
// CredentialEnv names the only authorized credential: it is resolved from
// the explicit env map (or the ambient environment when the map is nil) and
// placed in ANTHROPIC_AUTH_TOKEN; a blank or forbidden CredentialEnv or a
// missing value fails closed, and the ambient ANTHROPIC_BASE_URL is never
// forwarded. Without a Connection, the native key keeps its own variable:
// ANTHROPIC_API_KEY resolves into ANTHROPIC_API_KEY, otherwise
// ANTHROPIC_AUTH_TOKEN into ANTHROPIC_AUTH_TOKEN.
func (a *ClaudeAgent) resolveCredentials() (baseURL, keyVar, key string, ok bool) {
	get := func(name string) string {
		if a.env != nil {
			return a.env[name]
		}
		return os.Getenv(name)
	}
	if a.conn != nil {
		if a.conn.Protocol != "anthropic-messages" {
			return "", "", "", false
		}
		if a.conn.BaseURL == "" || a.model == "" || a.model == "default" {
			return "", "", "", false
		}
		if credentialEnvForbidden(a.conn.CredentialEnv) {
			return "", "", "", false
		}
		if a.conn.CredentialEnv == "" {
			return "", "", "", false
		}
		key = get(a.conn.CredentialEnv)
		if key == "" {
			return "", "", "", false
		}
		return a.conn.BaseURL, "ANTHROPIC_AUTH_TOKEN", key, true
	}
	if key = get("ANTHROPIC_API_KEY"); key != "" {
		return "", "ANTHROPIC_API_KEY", key, true
	}
	if key = get("ANTHROPIC_AUTH_TOKEN"); key != "" {
		return "", "ANTHROPIC_AUTH_TOKEN", key, true
	}
	return "", "", "", false
}

func (a *ClaudeAgent) invoke(ctx context.Context, phase, snap string, withTools bool, report func(agentProgress), observe func(Observation), input func(*codexScope) []codexInput) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, a.snapshots.timeout)
	defer cancel()
	contextFailure := func() error {
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("claude %s: invocation timed out: %w", phase, context.DeadlineExceeded)
		}
		if ctx.Err() == context.Canceled {
			return fmt.Errorf("claude %s: %w", phase, context.Canceled)
		}
		return nil
	}
	if err := contextFailure(); err != nil {
		return nil, err
	}
	bin, err := exec.LookPath(a.bin)
	if err != nil {
		return nil, claudeFailure(phase, "CLI unavailable on PATH")
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return nil, claudeFailure(phase, "CLI path unavailable")
	}
	baseURL, keyVar, key, ok := a.resolveCredentials()
	if !ok {
		return nil, claudeFailure(phase, "Claude service API key unavailable")
	}
	private, err := os.MkdirTemp("", "clickvibe-claude-")
	if err != nil {
		return nil, claudeFailure(phase, "private runtime directory unavailable")
	}
	defer os.RemoveAll(private)
	private, err = filepath.EvalSymlinks(private)
	if err != nil {
		return nil, claudeFailure(phase, "private runtime path unavailable")
	}
	snap, err = filepath.EvalSymlinks(snap)
	if err != nil {
		return nil, claudeFailure(phase, "snapshot path unavailable")
	}
	root, err := os.OpenRoot(snap)
	if err != nil {
		return nil, claudeFailure(phase, "snapshot unavailable")
	}
	defer root.Close()
	scope := &codexScope{ctx: ctx, repo: root, private: private, files: make(map[string]string)}
	home := filepath.Join(private, "home")
	if err := os.Mkdir(home, 0700); err != nil {
		return nil, claudeFailure(phase, "private CLI home unavailable")
	}
	// No settings files are materialized: --setting-sources '' plus
	// --safe-mode keep the CLI free of project, plugin, hook, and personal
	// customization sources; --strict-mcp-config keeps MCP servers empty.
	env := []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + home,
		"TMPDIR=" + private,
		"PATH=" + os.Getenv("PATH"),
		keyVar + "=" + key,
	}
	if baseURL != "" {
		env = append(env, "ANTHROPIC_BASE_URL="+baseURL)
	}
	for _, name := range []string{"SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value := os.Getenv(name); value != "" {
			env = append(env, name+"="+value)
		}
	}
	env = a.snapshots.proxy.ApplyEnv(env)

	inputs := input(scope)
	if err := contextFailure(); err != nil {
		return nil, err
	}
	if len(inputs) == 0 || len(inputs[0].Text) > maxPromptBytes {
		return nil, claudeFailure(phase, "prompt unavailable or over limit")
	}
	message, err := renderClaudeUserMessage(inputs)
	if err != nil {
		return nil, claudeFailure(phase, "attachment image unavailable")
	}

	args := claudeArgs(withTools, a.model)
	cmd := codexCommand(ctx, bin, snap, env, args...)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, claudeFailure(phase, "CLI input pipe unavailable")
	}
	defer inR.Close()
	defer inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, claudeFailure(phase, "CLI output pipe unavailable")
	}
	defer outR.Close()
	defer outW.Close()
	cmd.Stdin, cmd.Stdout = inR, outW
	if err := cmd.Start(); err != nil {
		if err := contextFailure(); err != nil {
			return nil, err
		}
		return nil, claudeFailure(phase, "CLI failed to start")
	}
	_ = inR.Close()
	_ = outW.Close()
	// One JSON line, then EOF: the CLI must answer without further input.
	go func() {
		_, _ = inW.WriteString(message + "\n")
		_ = inW.Close()
	}()
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		exited <- err
	}()
	stopped := context.AfterFunc(ctx, func() {
		_ = outR.Close()
	})
	defer stopped()
	defer func() {
		if exited == nil {
			return
		}
		select {
		case <-exited:
		default:
			_ = cmd.Cancel()
			<-exited
		}
	}()

	out, parseErr := readClaudeStream(outR, phase, withTools, report, observe)
	if err := contextFailure(); err != nil {
		return nil, err
	}
	if parseErr == nil {
		return out, nil
	}
	// Static causes only: CLI stderr and provider-controlled text are
	// never surfaced.
	select {
	case err := <-exited:
		exited = nil
		if err != nil {
			parseErr = errors.New(claudeExitCause(parseErr.Error(), err))
		}
	case <-ctx.Done():
		return nil, contextFailure()
	case <-time.After(time.Second):
	}
	return nil, claudeFailure(phase, parseErr.Error())
}

func claudeExitCause(cause string, err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		return fmt.Sprintf("%s (exit status %d)", cause, exit.ExitCode())
	}
	return cause
}

// claudeArgs builds the pinned restricted invocation. With tools, exactly
// Read/Grep/Glob are permitted; without tools (dedupe and empty-scope
// intake) every tool is disabled. Unsupported flags fail closed at CLI
// startup; the init event is checked against this exact restricted set.
func claudeArgs(withTools bool, model string) []string {
	toolValue := ""
	if withTools {
		toolValue = "Read,Grep,Glob"
	}
	args := []string{
		"--restricted",
		"--tools", toolValue,
		"--allowed-tools", toolValue,
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--setting-sources", "",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--safe-mode",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	}
	if model != "" && model != "default" {
		args = append(args, "--model", model)
	}
	return append(args, "-p")
}

type claudeContentBlock struct {
	Type   string             `json:"type"`
	Text   string             `json:"text,omitempty"`
	Source *claudeImageSource `json:"source,omitempty"`
}

type claudeImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type claudeUserMessage struct {
	Type    string `json:"type"`
	Message struct {
		Role    string               `json:"role"`
		Content []claudeContentBlock `json:"content"`
	} `json:"message"`
}

// claudeUserMessage renders the single stream-json user turn: the prompt
// text plus base64 copies of validated local images.
func renderClaudeUserMessage(inputs []codexInput) (string, error) {
	var msg claudeUserMessage
	msg.Type = "user"
	msg.Message.Role = "user"
	for _, in := range inputs {
		if in.Type == "text" {
			msg.Message.Content = append(msg.Message.Content, claudeContentBlock{Type: "text", Text: in.Text})
			continue
		}
		if in.Type != "localImage" {
			return "", errors.New("unsupported input")
		}
		data, err := os.ReadFile(in.Path)
		if err != nil {
			return "", err
		}
		media := ""
		switch strings.ToLower(strings.TrimPrefix(filepath.Ext(in.Path), ".")) {
		case "png":
			media = "image/png"
		case "jpg", "jpeg":
			media = "image/jpeg"
		case "gif":
			media = "image/gif"
		default:
			return "", errors.New("unsupported image format")
		}
		msg.Message.Content = append(msg.Message.Content, claudeContentBlock{
			Type: "image",
			Source: &claudeImageSource{
				Type:      "base64",
				MediaType: media,
				Data:      base64.StdEncoding.EncodeToString(data),
			},
		})
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return "", err
	}
	return string(line), nil
}

// readClaudeStream parses the bounded stdout event stream. Unrelated
// system events (such as ui_invalidate) are skipped; exactly one init
// event is required, whose tools are exactly the permitted set, and named
// tool_use blocks must stay inside it. Exactly one terminal success result
// is accepted. Provider-controlled or prompt text is never included in any
// error.
func readClaudeStream(r *os.File, phase string, withTools bool, report func(agentProgress), observe func(Observation)) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), claudeEventLimit+1)
	var model string
	total := 0
	sawInit := false
	for scanner.Scan() {
		total += len(scanner.Bytes()) + 1
		if total > claudeStreamLimit {
			return nil, errors.New("CLI event stream exceeded limit")
		}
		var event struct {
			Type    string   `json:"type"`
			Subtype string   `json:"subtype"`
			Tools   []string `json:"tools"`
			Model   string   `json:"model"`
			Result  string   `json:"result"`
			Error   string   `json:"error"`
			IsError *bool    `json:"is_error"`
			Message struct {
				Model   string `json:"model"`
				Content []struct {
					Type string `json:"type"`
					Name string `json:"name"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
			Usage struct {
				InputTokens  *int `json:"input_tokens"`
				OutputTokens *int `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			return nil, errors.New("invalid CLI event")
		}
		switch event.Type {
		case "system":
			if event.Subtype != "init" {
				continue
			}
			if sawInit {
				return nil, errors.New("unexpected CLI init event")
			}
			sawInit = true
			if !claudeToolsAllowed(event.Tools, withTools) {
				return nil, errors.New("CLI init lists tools outside the permitted set")
			}
			if report != nil {
				report(progressAnalyzing)
			}
			model = event.Model
			if model != "" {
				observeStage(observe, phase, model)
			}
		case "assistant":
			if !sawInit {
				return nil, errors.New("CLI event before init")
			}
			if event.Error == "authentication_failed" {
				// The raw CLI/provider text is never surfaced; only the static
				// authentication failure cause is reported.
				return nil, errors.New("model provider authentication failed")
			}
			if event.Message.Model != "" {
				model = event.Message.Model
			}
			for _, block := range event.Message.Content {
				if block.Type == "tool_use" {
					if !withTools {
						return nil, errors.New("unexpected CLI tool use")
					}
					if !claudeToolsAllowed([]string{block.Name}, true) {
						return nil, errors.New("CLI tool use outside the permitted set")
					}
					if report != nil {
						report(progressReadingRepo)
					}
				}
			}
		case "result":
			if !sawInit {
				return nil, errors.New("CLI event before init")
			}
			if event.Subtype != "success" || (event.IsError != nil && *event.IsError) {
				return nil, errors.New("CLI result was not a success")
			}
			if len(event.Result) > codexOutputLimit {
				return nil, errors.New("model result exceeded limit")
			}
			if event.Message.Model != "" {
				model = event.Message.Model
			}
			if observe != nil {
				observe(Observation{Stage: phase, Model: model, TokensIn: event.Usage.InputTokens, TokensOut: event.Usage.OutputTokens})
			}
			if report != nil {
				report(progressWritingReply)
			}
			return []byte(event.Result), nil
		case "":
			return nil, errors.New("invalid CLI event")
		}
	}
	if scanner.Err() != nil {
		return nil, errors.New("CLI event stream unreadable or over limit")
	}
	return nil, errors.New("CLI event stream ended without a success result")
}

func claudeToolsAllowed(tools []string, withTools bool) bool {
	allowed := map[string]bool{}
	if withTools {
		allowed = map[string]bool{"Read": true, "Grep": true, "Glob": true}
	}
	if len(tools) > len(allowed) {
		return false
	}
	for _, t := range tools {
		if !allowed[t] {
			return false
		}
	}
	return true
}

func observeStage(observe func(Observation), phase, model string) {
	if observe == nil {
		return
	}
	observe(Observation{Stage: phase, Model: model})
}
