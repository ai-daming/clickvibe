package intakeagent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/cliauth"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent/protocol"
	"github.com/google/uuid"
)

// Claude backend reuses the Codex stream bounds.
const (
	claudeEventLimit  = codexEventLimit
	claudeStreamLimit = 16 << 20
)

// ClaudeAgent runs the Claude Code CLI in restricted read-only mode
// over the same prepared snapshots and cache as Pi and Codex. Every
// invocation is one stream-json turn: one user message on stdin, one
// terminal result on stdout. The private session and temporary directories
// are separate from Claude's login store. Only explicitly permitted read and
// intake tools are enabled.
type ClaudeAgent struct {
	snapshots     *PiAgent
	attachmentDir string
	model         string
	bin           string
	conn          *ModelConnection
}

// NewClaudeAgent returns a Claude-backed Agent. env is the explicit
// environment map used to resolve provider credentials; nil falls back to
// the daemon's native environment.
func NewClaudeAgent(opts PiOptions, attachmentDir string, env map[string]string) *ClaudeAgent {
	if env != nil {
		opts.Env = env
	}
	return &ClaudeAgent{
		snapshots:     NewPiAgent(opts),
		attachmentDir: attachmentDir,
		model:         opts.Model,
		bin:           "claude",
		conn:          opts.Connection,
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
	protocols, err := protocol.LoadIntake(a.snapshots.skillsDir)
	if err != nil {
		return Result{}, claudeFailure(phase, "intake protocol unavailable")
	}
	var snap string
	var cleanup func()
	if req.ConversationID != "" && req.phase == phaseDiscussion {
		ctx, snap, cleanup, err = a.snapshots.prepareLead(ctx, req)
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

	run := func(ctx context.Context) ([]byte, error) {
		return a.invoke(ctx, phase, snap, leadDiscussion(req), req.reportProgress, req.Observe, func(scope *codexScope) []codexInput {
			scoped, skipped, images := scope.attachments(req, a.attachmentDir)
			prompt := buildIntakePrompt(scoped, skipped, protocols)
			prompt += "\n仓库只读工具仅限 Read、Grep、Glob（仓库路径相对于快照根目录）。文本附件内容直接附在下文，截图作为图像直接提供。"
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
	}
	res, err := runIntakeResult(ctx, run, req)
	if err != nil {
		return Result{}, err
	}
	if res.Intent == IntentAlreadySatisfied {
		if err := verifyPreflightEvidence(snap, res.PreflightEvidence); err != nil {
			return Result{}, claudeFailure(phase, "already_satisfied evidence is absent from the snapshot")
		}
	}
	res.NativeLead = nativeLeadRef(ctx, "claude")
	return res, nil
}

// resolveCredentials selects the provider endpoint and credential. With a
// Connection, the protocol must be exactly anthropic-messages, BaseURL and
// a concrete (nonblank, non-"default") model are mandatory, and
// CredentialEnv names the only authorized credential: it is resolved from
// the explicit env map (or the ambient environment when the map is nil) and
// placed in ANTHROPIC_AUTH_TOKEN; a blank or forbidden CredentialEnv or a
// missing value fails closed, and the ambient ANTHROPIC_BASE_URL is never
// forwarded. Without a Connection, leave authentication to Claude when
// there is no native key or token. A missing login is diagnosed by the CLI.
func (a *ClaudeAgent) resolveCredentials() (baseURL, keyVar, key string, ok bool) {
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
		key = a.snapshots.getenv(a.conn.CredentialEnv)
		if strings.TrimSpace(key) == "" {
			return "", "", "", false
		}
		return a.conn.BaseURL, "ANTHROPIC_AUTH_TOKEN", key, true
	}
	keyVar, key = claudeKey(a.snapshots.getenv)
	return a.snapshots.getenv("ANTHROPIC_BASE_URL"), keyVar, key, true
}

func claudeKey(getenv func(string) string) (string, string) {
	for _, name := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"} {
		if key := getenv(name); strings.TrimSpace(key) != "" {
			return name, key
		}
	}
	return "", ""
}

// --restricted excludes user settings. Read just the native connection
// values when no named connection was selected. Never enable personal hooks,
// MCP servers or project settings in a read-only discussion.
type claudeSettings struct {
	Model string            `json:"model"`
	Env   map[string]string `json:"env"`
}

func readClaudeSettings(dir string) (claudeSettings, error) {
	var settings claudeSettings
	if dir == "" {
		return settings, nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return settings, nil
	}
	if err != nil || json.Unmarshal(data, &settings) != nil {
		return claudeSettings{}, errors.New("cannot read Claude connection settings from settings.json")
	}
	return settings, nil
}

var errClaudeAuth = errors.New("model provider authentication failed")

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
		return nil, claudeFailure(phase, "explicit connection misconfigured or provider API key unavailable")
	}
	var nativeModel string
	if a.conn == nil {
		settings, err := readClaudeSettings(cliauth.ClaudeConfigDir(a.snapshots.getenv))
		if err != nil {
			return nil, claudeFailure(phase, err.Error())
		}
		if keyVar == "" {
			keyVar, key = claudeKey(func(name string) string { return settings.Env[name] })
		}
		baseURL = cmp.Or(baseURL, settings.Env["ANTHROPIC_BASE_URL"])
		nativeModel = cmp.Or(a.snapshots.getenv("ANTHROPIC_MODEL"), settings.Env["ANTHROPIC_MODEL"], settings.Model)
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
	defs := toolsFor(ctx)
	allowed := claudeAllowedTools(withTools, defs)
	mcpConfig := ""
	if len(defs) > 0 {
		mcp, url, err := startClaudeMCP(ctx, defs)
		if err != nil {
			return nil, claudeFailure(phase, err.Error())
		}
		defer mcp.close()
		config, err := json.Marshal(map[string]any{
			"mcpServers": map[string]any{
				"intake": map[string]any{"type": "http", "url": url},
			},
		})
		if err != nil {
			return nil, claudeFailure(phase, "MCP config unavailable")
		}
		mcpConfig = filepath.Join(private, "mcp.json")
		if err := os.WriteFile(mcpConfig, config, 0600); err != nil {
			return nil, claudeFailure(phase, "MCP config unavailable")
		}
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
	// The private config retains its own projects/ journal. Let Claude read
	// and refresh its login in place, without importing the user's sessions,
	// settings, hooks or plugins into the discussion.
	env := []string{
		"HOME=" + home,
		"CLAUDE_CONFIG_DIR=" + home,
		"TMPDIR=" + private,
		"PATH=" + os.Getenv("PATH"),
	}
	if keyVar != "" {
		env = append(env, keyVar+"="+key)
	} else {
		env = append(env, "CLAUDE_SECURESTORAGE_CONFIG_DIR="+cliauth.ClaudeStorageDir(a.snapshots.getenv))
	}
	if baseURL != "" {
		env = append(env, "ANTHROPIC_BASE_URL="+baseURL)
	}
	if nativeModel != "" {
		env = append(env, "ANTHROPIC_MODEL="+nativeModel)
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

	journal, err := leadFrom(ctx).journal(home, "claude", leadThreadTools(ctx))
	if err != nil {
		return nil, claudeFailure(phase, "session journal unavailable")
	}
	args := claudeArgs(withTools, a.model, mcpConfig, defs, keyVar == "" || keyVar == "CLAUDE_CODE_OAUTH_TOKEN")
	sessionID := ""
	if journal != nil {
		sessionID = journal.id
		if sessionID == "" {
			sessionID = uuid.NewString()
			args = replaceClaudeArg(args, "--no-session-persistence", "--session-id", sessionID)
		} else {
			args = replaceClaudeArg(args, "--no-session-persistence", "--resume", sessionID)
		}
	}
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

	out, parseErr := readClaudeStream(outR, phase, allowed, report, observe)
	if err := contextFailure(); err != nil {
		return nil, err
	}
	if parseErr == nil {
		if journal != nil {
			// A terminal result can precede the final transcript writes.
			// Wait for the one-shot CLI (bounded by ctx) before publishing
			// the session ID to the next discussion or execution turn.
			exitErr := <-exited
			exited = nil
			if err := contextFailure(); err != nil {
				return nil, err
			}
			if exitErr != nil {
				return nil, claudeFailure(phase, claudeExitCause("CLI failed to finish the session", exitErr))
			}
			if err := journal.save(sessionID); err != nil {
				return nil, claudeFailure(phase, "session journal unavailable")
			}
		}
		return out, nil
	}
	// Static causes only: CLI stderr and provider-controlled text are
	// never surfaced.
	if errors.Is(parseErr, errClaudeAuth) && keyVar == "" {
		parseErr = errors.New("Claude authentication failed. Run claude auth login as the daemon user or configure a provider")
	}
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

// claudeArgs builds the restricted invocation. With repository
// tools, exactly Read/Grep/Glob are permitted via --tools; --allowed-tools
// adds only the current turn's explicit mcp__intake__ tool names. Without
// repository tools every built-in tool stays disabled. When this turn
// exposes intake tools, --safe-mode would disable MCP and --bare would
// bypass OAuth and keychain reads. The restricted tool set, setting sources
// and strict MCP config apply in either mode. The init and tool_use events
// are checked against this exact per-turn set.
func claudeArgs(withTools bool, model, mcpConfig string, defs []toolDefinition, oauth bool) []string {
	toolValue := ""
	allowedTools := ""
	if withTools {
		toolValue = "Read,Grep,Glob"
		allowedTools = toolValue
	}
	if len(defs) > 0 {
		names := make([]string, 0, len(defs))
		for _, d := range defs {
			names = append(names, "mcp__intake__"+d.Name)
		}
		sort.Strings(names)
		mcpAllowed := strings.Join(names, ",")
		if allowedTools == "" {
			allowedTools = mcpAllowed
		} else {
			allowedTools += "," + mcpAllowed
		}
	}
	args := []string{
		"--restricted",
		"--tools", toolValue,
		"--allowed-tools", allowedTools,
		"--permission-mode", "dontAsk",
		"--permission-prompts", "none",
		"--setting-sources", "",
		"--strict-mcp-config",
	}
	if len(defs) > 0 && mcpConfig != "" {
		args = append(args, "--mcp-config", mcpConfig)
	}
	if len(defs) == 0 {
		args = append(args, "--safe-mode")
	} else if !oauth {
		args = append(args, "--bare")
	}
	args = append(args,
		"--disable-slash-commands",
		"--no-session-persistence",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--verbose",
	)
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
func readClaudeStream(r *os.File, phase string, allowed map[string]bool, report func(agentProgress), observe func(Observation)) ([]byte, error) {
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
			if !claudeToolsAllowed(event.Tools, allowed) {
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
				return nil, errClaudeAuth
			}
			if event.Message.Model != "" {
				model = event.Message.Model
			}
			for _, block := range event.Message.Content {
				if block.Type == "tool_use" {
					if len(allowed) == 0 {
						return nil, errors.New("unexpected CLI tool use")
					}
					if !claudeToolsAllowed([]string{block.Name}, allowed) {
						return nil, errors.New("CLI tool use outside the permitted set")
					}
					if report != nil && !strings.HasPrefix(block.Name, "mcp__intake__") {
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

func claudeAllowedTools(withTools bool, defs []toolDefinition) map[string]bool {
	allowed := map[string]bool{}
	if withTools {
		allowed["Read"] = true
		allowed["Grep"] = true
		allowed["Glob"] = true
	}
	for _, d := range defs {
		allowed["mcp__intake__"+d.Name] = true
	}
	return allowed
}

func claudeToolsAllowed(tools []string, allowed map[string]bool) bool {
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

const (
	claudeMCPBodyLimit      = claudeEventLimit
	claudeMCPHeaderLimit    = 16 << 10
	claudeMCPRequestTimeout = 2 * time.Minute
)

func replaceClaudeArg(args []string, oldFlag, newFlag, sessionID string) []string {
	out := make([]string, 0, len(args)+1)
	replaced := false
	for _, arg := range args {
		if !replaced && arg == oldFlag {
			out = append(out, newFlag, sessionID)
			replaced = true
			continue
		}
		out = append(out, arg)
	}
	if !replaced {
		out = append(out, newFlag, sessionID)
	}
	return out
}

func claudeMCPTimeout(tool string) time.Duration {
	timeout := claudeMCPRequestTimeout
	if tool == "inspect_repo" && gitFetchTimeout+30*time.Second > timeout {
		timeout = gitFetchTimeout + 30*time.Second
	}
	return timeout
}

type claudeMCPServer struct {
	ctx  context.Context
	defs []toolDefinition
	path string

	server *http.Server
	done   chan struct{}
}

// startClaudeMCP serves the current turn's intake tools on a temporary
// loopback-only HTTP endpoint with a random path and bounded requests.
func startClaudeMCP(ctx context.Context, defs []toolDefinition) (*claudeMCPServer, string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, "", errors.New("MCP random path unavailable")
	}
	path := "/" + hex.EncodeToString(raw[:])
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", errors.New("MCP listener unavailable")
	}
	m := &claudeMCPServer{
		ctx:  ctx,
		defs: append([]toolDefinition(nil), defs...),
		path: path,

		done: make(chan struct{}),
	}
	m.server = &http.Server{
		Handler:           http.HandlerFunc(m.handle),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      gitFetchTimeout + time.Minute,
		IdleTimeout:       10 * time.Second,
		MaxHeaderBytes:    claudeMCPHeaderLimit,
	}
	go func() {
		defer close(m.done)
		_ = m.server.Serve(ln)
	}()
	return m, "http://" + ln.Addr().String() + path, nil
}

func (m *claudeMCPServer) close() {
	_ = m.server.Close()
	<-m.done
}

type claudeRPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeClaudeRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *claudeRPCError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result,omitempty"`
		Error   *claudeRPCError `json:"error,omitempty"`
	}{JSONRPC: "2.0", ID: id, Result: result, Error: rpcErr}
	data, err := json.Marshal(resp)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (m *claudeMCPServer) handle(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != m.path || r.URL.RawQuery != "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, claudeMCPBodyLimit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "request unreadable", http.StatusBadRequest)
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeClaudeRPC(w, json.RawMessage("null"), nil, &claudeRPCError{Code: -32700, Message: "invalid JSON"})
		return
	}
	id := req.ID
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeClaudeRPC(w, id, nil, &claudeRPCError{Code: -32600, Message: "invalid request"})
		return
	}
	switch req.Method {
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "initialize":
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		version := "2025-06-18"
		if len(params.ProtocolVersion) > 0 && len(params.ProtocolVersion) <= 64 &&
			!strings.ContainsAny(params.ProtocolVersion, "\r\n") {
			version = params.ProtocolVersion
		}
		writeClaudeRPC(w, id, map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "intake", "version": "1.0.0"},
		}, nil)
	case "tools/list":
		writeClaudeRPC(w, id, map[string]any{"tools": m.defs}, nil)
	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &params) != nil || params.Name == "" {
			writeClaudeRPC(w, id, nil, &claudeRPCError{Code: -32602, Message: "invalid tool call"})
			return
		}
		args := bytes.TrimSpace(params.Arguments)
		if len(args) == 0 {
			args = []byte("{}")
		}
		hctx, cancel := context.WithTimeout(m.ctx, claudeMCPTimeout(params.Name))
		defer cancel()
		stop := context.AfterFunc(r.Context(), cancel)
		defer stop()
		result, err := executeTool(hctx, params.Name, args)
		if err != nil {
			if !isImmediateReadTool(params.Name) {
				writeClaudeRPC(w, id, nil, &claudeRPCError{Code: -32602, Message: "intake tool rejected"})
				return
			}
			writeClaudeRPC(w, id, map[string]any{
				"content": []map[string]any{{"type": "text", "text": leadReadToolFailureText}},
				"isError": true,
			}, nil)
			return
		}
		writeClaudeRPC(w, id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": result}},
			"isError": false,
		}, nil)
	default:
		writeClaudeRPC(w, id, nil, &claudeRPCError{Code: -32601, Message: "method not found"})
	}
}

func observeStage(observe func(Observation), phase, model string) {
	if observe == nil {
		return
	}
	observe(Observation{Stage: phase, Model: model})
}
