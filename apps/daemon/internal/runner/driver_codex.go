package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/review"
)

type codexProtocol struct {
	lastTotal Usage

	// initializeTimeout and threadTimeout bound the two independent
	// handshake phases; zero selects the defaults below. Tests shrink
	// them to keep timeout classification deterministic.
	initializeTimeout time.Duration
	threadTimeout     time.Duration
}

const (
	codexInitializeTimeout = 30 * time.Second
	codexThreadTimeout     = 45 * time.Second
)

// codexHandshakeError labels the exact handshake step that failed.
// The cause is retained verbatim through Unwrap so callers can classify
// with errors.Is/errors.As; timedOut marks a deadline that this phase's
// own context exceeded while the parent was still alive.
type codexHandshakeError struct {
	step     string
	cause    error
	timedOut bool
}

func (e *codexHandshakeError) Error() string {
	var protocolErr *driverProtocolError
	if errors.As(e.cause, &protocolErr) {
		// The protocol error already labels the RPC method and redacts;
		// print only its summarized cause to avoid a duplicated step.
		return fmt.Sprintf("Codex %s handshake failed: %s", e.step, protocolErr.cause)
	}
	return fmt.Sprintf("Codex %s handshake failed: %s", e.step, summarizeExecutionError(e.cause.Error()))
}

func (e *codexHandshakeError) Unwrap() error { return e.cause }

// A retry requires this step's own deadline and a live parent. Pipe write
// deadlines can fire before the step's context timer, so check the timestamp
// for that typed error. A closed shim socket counts only after the timer.
func handshakeStep(step string, stepCtx, parent context.Context, err error) *codexHandshakeError {
	if cause := context.Cause(parent); cause != nil {
		if errors.Is(err, cause) {
			return &codexHandshakeError{step: step, cause: err}
		}
		return &codexHandshakeError{step: step, cause: fmt.Errorf("%w: %w", cause, err)}
	}
	timedOut := false
	if phaseDeadline, ok := stepCtx.Deadline(); ok {
		if parentDeadline, parentOK := parent.Deadline(); !parentOK || parentDeadline.After(phaseDeadline) {
			if stepCtx.Err() == context.DeadlineExceeded {
				timedOut = errors.Is(err, context.DeadlineExceeded) || errors.Is(err, net.ErrClosed)
			}
			if !timedOut && errors.Is(err, os.ErrDeadlineExceeded) && !time.Now().Before(phaseDeadline) {
				timedOut = true
			}
		}
	}
	if timedOut && !errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("%w: %w", context.DeadlineExceeded, err)
	}
	return &codexHandshakeError{step: step, cause: err, timedOut: timedOut}
}

func codexSandbox(cfg SessionConfig) string {
	if cfg.ReadOnly {
		return config.SandboxReadOnly
	}
	if s := strings.TrimSpace(cfg.Role.Sandbox); s != "" {
		return s
	}
	return config.SandboxWorkspaceWrite
}

func (cli CLI) codexArgs(ctx context.Context, cfg SessionConfig) ([]string, error) {
	args := []string{"app-server", "--listen", "stdio://"}
	if name := strings.TrimSpace(cfg.Role.Provider); name != "" {
		conn, ok := cli.ModelConnections[name]
		if !ok {
			return nil, fmt.Errorf("worker provider %q does not match any configured model connection", name)
		}
		// Codex's native per-process configuration: the endpoint and
		// credential variable name travel as config overrides, the key
		// itself only through the environment.
		key := profileKey(name)
		args = append(args,
			"-c", fmt.Sprintf("model_provider=%q", key),
			"-c", fmt.Sprintf("model_providers.%s={name=%q,base_url=%q,env_key=%q,wire_api=%q}",
				key, "ClickVibe "+name, conn.BaseURL, conn.CredentialEnv, "responses"),
		)
		if model := sessionModel(cfg); model != "" {
			args = append(args, "-c", "model="+strconv.Quote(model))
		}
	}
	if codexSandbox(cfg) != config.SandboxWorkspaceWrite {
		return args, nil
	}
	roots, err := (Worktrees{Proxy: cli.Proxy}).codexWorktreeWritableRoots(ctx, cfg.WorkDir)
	if err != nil {
		return nil, err
	}
	if endpoint := cfg.Env["CLICKVIBE_WORKER_ENDPOINT"]; endpoint != "" {
		root := cfg.Env["CLICKVIBE_WORKER_ROOT"]
		expected := (Workspace{Dir: cfg.WorkDir}).WorkerRoot()
		writable := expected
		// A detached Worker gets write access to the task recording mailbox
		// directory alone.
		if actor, _, signed := strings.Cut(cfg.Env["CLICKVIBE_WORKER_CONTEXT"], "."); signed && strings.HasPrefix(actor, "w-") {
			name, ok := strings.CutSuffix(filepath.Base(cfg.WorkDir), "-sub-"+actor)
			if !ok || name == "" {
				return nil, errors.New("Worker verification IPC: checkout does not match the registered actor")
			}
			expected = (Workspace{Dir: filepath.Join(filepath.Dir(cfg.WorkDir), name)}).WorkerRoot()
			writable = endpoint
		}
		if !filepath.IsAbs(root) || root != expected || filepath.Dir(endpoint) != root {
			return nil, errors.New("cv-worker endpoint must be inside the task worker root")
		}
		if cli.StateDir != "" || writable == endpoint {
			if err := checkCodexGitDirectory(writable); err != nil {
				return nil, managedPathError(cli.Proxy, "validate task worker IPC", writable, err)
			}
		}
		roots = append(roots, writable)
	}
	if home := cfg.Env["CLICKVIBE_WORKER_HOME"]; home != "" {
		roots = append(roots, home)
	}
	if cfg.managed.goCache != "" {
		roots = append(roots, cfg.managed.goCache, cfg.managed.tempDir)
	}
	if len(roots) != 0 {
		// JSON's string-array syntax is directly accepted as a TOML value.
		paths, err := json.Marshal(roots)
		if err != nil {
			return nil, err
		}
		args = append(args, "-c", "sandbox_workspace_write.writable_roots="+string(paths))
	}
	return args, nil
}

func (w Worktrees) codexWorktreeWritableRoots(ctx context.Context, workDir string) ([]string, error) {
	marker, err := os.Lstat(filepath.Join(workDir, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !marker.Mode().IsRegular() {
		return nil, nil
	}
	ws, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		return nil, err
	}
	out, err := w.git(ctx, nil, ws, "rev-parse", "--path-format=absolute", "--absolute-git-dir", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("resolve linked worktree paths: %w", err)
	}
	gitDir, common, ok := strings.Cut(out, "\n")
	if !ok {
		return nil, errors.New("Git did not resolve the linked worktree and common directories")
	}
	gitDir, err = filepath.EvalSymlinks(gitDir)
	if err != nil {
		return nil, err
	}
	common, err = filepath.EvalSymlinks(common)
	if err != nil {
		return nil, err
	}
	// Only extend workspace-write for the daemon's sibling worktree/cache
	// layout. A checkout's .git file cannot grant access to an arbitrary path.
	if filepath.Base(common) != "repo.git" || filepath.Dir(ws) != worktreesDir(common) ||
		filepath.Dir(gitDir) != filepath.Join(common, "worktrees") {
		return nil, nil
	}
	objects := filepath.Join(common, "objects")
	if err := checkCodexGitDirectory(objects); err != nil {
		return nil, err
	}
	roots := []string{gitDir, objects}
	ref, err := w.git(ctx, nil, ws, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return nil, err
	}
	if ref == "HEAD" {
		return roots, nil // detached worker
	}
	const issueRefs = "refs/heads/clickvibe"
	if ref != issueRefs+"/"+filepath.Base(ws) {
		return nil, errors.New("linked worktree branch does not match its ClickVibe task")
	}
	issueDir := filepath.Join(common, issueRefs)
	if _, err := os.Lstat(issueDir); errors.Is(err, os.ErrNotExist) {
		// Git prunes the loose namespace when the task branch is packed.
		if err := checkCodexGitDirectory(filepath.Dir(issueDir)); err != nil {
			return nil, err
		}
		if err := os.Mkdir(issueDir, 0755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	if err := checkCodexGitDirectory(issueDir); err != nil {
		return nil, err
	}
	roots = append(roots, issueDir)
	reflogs := filepath.Join(common, "logs", issueRefs)
	if err := checkCodexGitDirectory(reflogs); err == nil {
		roots = append(roots, reflogs)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return roots, nil
}

func checkCodexGitDirectory(path string) error {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if canonical != path {
		return fmt.Errorf("managed Git path points outside its expected location: %s", path)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("managed Git path is not a directory: %s", path)
	}
	return nil
}

type codexThreadReply struct {
	Thread struct {
		ID string `json:"id"`
	} `json:"thread"`
	Model json.RawMessage `json:"model"`
}

func (p *codexProtocol) init(ctx context.Context, d *stdioDriver) error {
	initializeTimeout := p.initializeTimeout
	if initializeTimeout == 0 {
		initializeTimeout = codexInitializeTimeout
	}
	// Initialize and the initialized notification share one deadline;
	// the thread call gets a fresh, independent budget from ctx.
	initCtx, cancelInit := context.WithTimeout(ctx, initializeTimeout)
	initParams := map[string]any{"clientInfo": map[string]string{
		"name": "clickvibe-daemon", "title": "ClickVibe Daemon", "version": "1",
	}}
	if d.config.reviewDecisionFile != "" {
		initParams["capabilities"] = map[string]bool{"experimentalApi": true}
	}
	_, err := d.rpc(initCtx, "initialize", initParams)
	if err == nil {
		err = d.write(initCtx, rpcRequest("codex", 0, "initialized", nil))
	}
	if err != nil {
		// Classify before canceling so an elapsed pipe deadline stays visible.
		step := handshakeStep("initialize", initCtx, ctx, err)
		cancelInit()
		return step
	}
	cancelInit()
	threadTimeout := p.threadTimeout
	if threadTimeout == 0 {
		threadTimeout = codexThreadTimeout
	}
	threadCtx, cancelThread := context.WithTimeout(ctx, threadTimeout)
	defer cancelThread()
	params := map[string]any{
		"cwd":            d.config.WorkDir,
		"approvalPolicy": "never",
		"sandbox":        codexSandbox(d.config),
	}
	method := "thread/start"
	if d.config.reviewDecisionFile != "" && d.config.SessionID == "" {
		params["dynamicTools"] = []map[string]any{{"name": "submit_review", "description": "Submit the independent review of the frozen candidate, with findings and evidence.", "inputSchema": json.RawMessage(review.VerdictJSONSchema)}}
	}
	if model := sessionModel(d.config); model != "" {
		params["model"] = model
	}
	if d.config.SessionID != "" {
		method = "thread/resume"
		params["threadId"] = d.config.SessionID
		params["excludeTurns"] = true
	}
	raw, err := d.rpc(threadCtx, method, params)
	if err != nil {
		return handshakeStep(method, threadCtx, ctx, err)
	}
	var result codexThreadReply
	if err := json.Unmarshal(raw, &result); err != nil {
		return handshakeStep(method, threadCtx, ctx, err)
	}
	if err := d.setSession(result.Thread.ID); err != nil {
		return handshakeStep(method, threadCtx, ctx, err)
	}
	// Only a successful handshake carries the thread's effective model;
	// it initializes every future turn until a newer capture replaces it.
	if model := wireModel(result.Model); model != "" {
		d.setSessionModel(model)
	}
	return nil
}

func (*codexProtocol) prompt(ctx context.Context, d *stdioDriver, turn *driverTurn, text string) error {
	raw, err := d.rpc(ctx, "turn/start", map[string]any{
		"threadId": d.SessionID(), "input": codexInput(text),
	})
	if err != nil {
		return err
	}
	_, err = codexStartedTurnID(raw)
	return err
}

func codexStartedTurnID(raw json.RawMessage) (string, error) {
	var result struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	if result.Turn.ID == "" {
		return "", fmt.Errorf("Codex omitted the active turn identity")
	}
	return result.Turn.ID, nil
}

func (*codexProtocol) steer(ctx context.Context, d *stdioDriver, turn *driverTurn, text string, mode SendMode) error {
	if mode == SendQueue {
		return ErrSteerUnsupported
	}
	threadID, turnID, err := codexActiveTurn(d, turn)
	if err != nil {
		return err
	}
	_, err = d.rpc(ctx, "turn/steer", map[string]any{
		"threadId": threadID, "expectedTurnId": turnID, "input": codexInput(text),
	})
	return idleProtocolError(err)
}

func (*codexProtocol) abort(ctx context.Context, d *stdioDriver, turn *driverTurn) error {
	threadID, turnID, err := codexActiveTurn(d, turn)
	if err != nil {
		return err
	}
	_, err = d.rpc(ctx, "turn/interrupt", map[string]string{"threadId": threadID, "turnId": turnID})
	return idleProtocolError(err)
}

func codexActiveTurn(d *stdioDriver, turn *driverTurn) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.turn != turn || turn.id == "" {
		return "", "", ErrSessionIdle
	}
	return d.session, turn.id, nil
}

func codexInput(text string) []map[string]any {
	return []map[string]any{{"type": "text", "text": text, "text_elements": []any{}}}
}

var codexReconnectCounter = regexp.MustCompile(`^Reconnecting\.\.\. ([1-9][0-9]{0,2})/([1-9][0-9]{0,2})$`)

func codexReconnectAction(raw json.RawMessage) string {
	var failure struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &failure) == nil {
		if counter := codexReconnectCounter.FindStringSubmatch(failure.Message); counter != nil {
			attempt, _ := strconv.Atoi(counter[1])
			total, _ := strconv.Atoi(counter[2])
			if attempt <= total {
				return "reconnect " + counter[1] + "/" + counter[2]
			}
		}
	}
	return "reconnect"
}

func codexFallbackAction(raw json.RawMessage) string {
	var message string
	if json.Unmarshal(raw, &message) != nil || strings.TrimSpace(message) == "" {
		return "fallback"
	}
	// Codex can append the transport error after the warning's first sentence.
	heading, _, _ := strings.Cut(message, ".")
	switch strings.ToLower(strings.TrimSpace(heading)) {
	case "falling back from websockets to https transport", "falling back to https transport":
		return "fallback https"
	case "falling back from websockets", "falling back from websockets to http transport", "falling back to http transport":
		return "fallback"
	default:
		return ""
	}
}

func (p *codexProtocol) consume(d *stdioDriver, turn *driverTurn, frame driverFrame, raw json.RawMessage) {
	if frame.Method == "" {
		return
	}
	var ev struct {
		ThreadID  string `json:"threadId"`
		TurnID    string `json:"turnId"`
		WillRetry bool   `json:"willRetry"`
		Error     json.RawMessage
		Message   json.RawMessage
		Turn      struct {
			ID, Status string
			Error      json.RawMessage
		}
		Item struct {
			Type, Text, Command, Phase string
			Summary                    []string
			Changes                    []struct{ Path string }
		}
		TokenUsage struct {
			Total struct {
				InputTokens, OutputTokens int
			}
			Last struct {
				InputTokens, OutputTokens int
			}
		}
	}
	if json.Unmarshal(frame.Params, &ev) != nil || ev.ThreadID != "" && ev.ThreadID != d.session {
		return
	}
	turnID := ev.TurnID
	if turnID == "" {
		turnID = ev.Turn.ID
	}
	if turn.id != "" && turnID != "" && turn.id != turnID {
		return
	}
	if turnID != "" {
		turn.id = turnID
	}
	traceType, action := "turn", frame.Method
	var summary string
	var turnFailure error
	switch frame.Method {
	case "item/started", "item/completed":
		switch ev.Item.Type {
		case "agentMessage":
			traceType = "message"
			if frame.Method == "item/completed" {
				if ev.Item.Phase == "commentary" {
					// Commentary is public mid-turn narration. It enriches
					// progress as an analysis summary but never becomes the
					// turn's final result.
					if strings.TrimSpace(ev.Item.Text) != "" {
						traceType, summary = "thinking", ev.Item.Text
					}
				} else {
					// Unphased messages keep legacy final-answer
					// compatibility; final_answer is the declared terminal
					// answer.
					turn.parse.text = ev.Item.Text
				}
			}
		case "commandExecution":
			traceType, action = "bash", strings.TrimSpace("bash "+ev.Item.Command)
		case "fileChange":
			traceType = "file_edit"
			if len(ev.Item.Changes) > 0 {
				action = strings.TrimSpace("file_edit " + turn.parse.activityPath(ev.Item.Changes[0].Path))
			}
		case "reasoning":
			if frame.Method == "item/started" {
				traceType = "thinking"
			} else if summary = strings.TrimSpace(strings.Join(ev.Item.Summary, " ")); summary != "" {
				traceType = "thinking"
			}
		}
	case "item/agentMessage/delta":
		// The delta carries no phase, so it can never influence final
		// result parsing; it only keeps the message timeline alive.
		traceType = "message"
	case "thread/tokenUsage/updated":
		total := Usage{In: ev.TokenUsage.Total.InputTokens, Out: ev.TokenUsage.Total.OutputTokens}
		if d.config.SessionID != "" && p.lastTotal == (Usage{}) && turn.parse.usage == (Usage{}) {
			// A fresh process resuming a thread can report historical totals.
			// Its first delta is available separately as the last model call.
			last := Usage{In: ev.TokenUsage.Last.InputTokens, Out: ev.TokenUsage.Last.OutputTokens}
			p.lastTotal = Usage{In: max(0, total.In-last.In), Out: max(0, total.Out-last.Out)}
		}
		turn.parse.usage = Usage{In: max(0, total.In-p.lastTotal.In), Out: max(0, total.Out-p.lastTotal.Out)}
	case "error":
		if ev.WillRetry {
			traceType, action = "transport_notice", codexReconnectAction(ev.Error)
		} else {
			turn.parse.lastError = terminalErrorMessage(ev.Error)
			cause := turn.parse.executionError(github.RedactDiagnostic(turn.parse.lastError))
			raw = codexFailureTrace(raw, turn.parse.lastError, cause)
		}
	case "warning":
		if fallback := codexFallbackAction(ev.Message); fallback != "" {
			traceType, action = "transport_notice", fallback
		}
	case "turn/completed":
		traceType = "result"
		if ev.Turn.Status != "completed" && ev.Turn.Status != "interrupted" {
			detail := terminalErrorMessage(ev.Turn.Error)
			if detail == "" {
				detail = turn.parse.lastError
			}
			turnFailure = turn.parse.executionError(github.RedactDiagnostic(detail))
			raw = codexFailureTrace(raw, detail, turnFailure)
		}
	}
	d.activity(turn, traceType, action, raw, summary)
	if frame.Method == "turn/completed" {
		p.lastTotal.In += turn.parse.usage.In
		p.lastTotal.Out += turn.parse.usage.Out
		switch ev.Turn.Status {
		case "completed":
			d.finish(turn, false, nil)
		case "interrupted":
			d.finish(turn, true, nil)
		default:
			d.finish(turn, false, turnFailure)
		}
	}
}

func codexFailureTrace(raw json.RawMessage, detail string, cause error) json.RawMessage {
	if !agentErrorSecret.MatchString(detail) && github.RedactDiagnostic(detail) == detail &&
		github.RedactDiagnostic(string(raw)) == string(raw) {
		return raw
	}
	// The native error can contain credentials in nested provider details.
	safe, _ := json.Marshal(map[string]string{"error": github.SummarizeDiagnostic(cause.Error())})
	return safe
}
