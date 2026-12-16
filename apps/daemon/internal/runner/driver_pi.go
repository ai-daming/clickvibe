package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

type piProtocol struct{}

// observePiModel keeps the first valid model ID for display. A later frame
// can supply its provider if it reports the same model ID.
func (t *driverTurn) observePiModel(message eventMessage) {
	id := wireModel(message.Model)
	if !validPiModelPart(id) {
		return
	}
	if t.model == "" {
		t.model = id
	}
	if t.modelRef != "" || t.model != id {
		return
	}
	var provider string
	if json.Unmarshal(message.Provider, &provider) != nil {
		return
	}
	if provider = strings.TrimSpace(provider); validPiModelPart(provider) {
		// Pi reports raw IDs, including namespaces that start with the provider name.
		t.modelRef = provider + "/" + id
	}
}

func validPiModelPart(value string) bool {
	return strings.Trim(value, "/") != "" && !strings.ContainsFunc(value, unicode.IsControl)
}

func piArgs(cfg SessionConfig) ([]string, error) {
	args := []string{"--mode", "rpc", "--no-extensions", "--no-mcp", "--no-skills"}
	if cfg.ReadOnly {
		args = append(args, "--tools", "read,grep,find,ls")
	}
	if model := sessionModel(cfg); model != "" {
		if cfg.Role.Provider != "" {
			// The model resolves inside the isolated agent configuration,
			// namespaced by profile so it cannot collide with a built-in
			// provider catalog entry.
			model = profileKey(cfg.Role.Provider) + "/" + model
		}
		args = append(args, "--model", model)
	}
	if cfg.SessionID != "" {
		path, err := piSession(cfg.SessionDir, cfg.SessionID, cfg.WorkDir)
		if err != nil {
			return nil, err
		}
		// Pi restores the read-only discussion tool selection on resume.
		// Use its normal coding tools once the task is admitted for execution.
		if !cfg.ReadOnly && filepath.Base(path) == discussionPiFile(cfg.SessionID) {
			args = append(args, "--tools", "read,bash,edit,write")
		}
		return append(args, "--session", path), nil
	}
	if cfg.ReadOnly && cfg.SessionDir == "" {
		return append(args, "--no-session"), nil
	}
	if cfg.SessionDir == "" {
		return nil, errors.New("pi requires a session directory")
	}
	if err := os.MkdirAll(cfg.SessionDir, 0700); err != nil {
		return nil, err
	}
	return append(args, "--session-id", uuid.NewString(), "--session-dir", cfg.SessionDir), nil
}

func (piProtocol) init(ctx context.Context, d *stdioDriver) error {
	reply, err := piRequest(ctx, d, "get_state", "")
	if err != nil {
		return err
	}
	var state struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(reply.Data, &state); err != nil {
		return err
	}
	return d.setSession(state.SessionID)
}

func (piProtocol) prompt(ctx context.Context, d *stdioDriver, turn *driverTurn, text string) error {
	reply, err := piRequest(ctx, d, "prompt", text)
	if err != nil {
		return err
	}
	var data struct {
		Disposition string `json:"disposition"`
	}
	if json.Unmarshal(reply.Data, &data) == nil && data.Disposition == "handled" {
		d.mu.Lock()
		d.finish(turn, false, nil)
		d.mu.Unlock()
	}
	return nil
}

func (piProtocol) steer(ctx context.Context, d *stdioDriver, turn *driverTurn, text string, mode SendMode) error {
	method := "steer"
	if mode == SendQueue {
		method = "follow_up"
	}
	reply, err := piRequest(ctx, d, method, text)
	if err != nil {
		return idleProtocolError(err)
	}
	// Pi accepts steer even while idle and leaves it in the session queue.
	// Discard that copy so the controller can attach it to the next turn.
	if reply.activeTurn != turn {
		if _, err := piRequest(ctx, d, "clear_queue", ""); err != nil {
			return err
		}
		return ErrSessionIdle
	}
	return nil
}

func (piProtocol) abort(ctx context.Context, d *stdioDriver, _ *driverTurn) error {
	// Pi would otherwise continue already queued work after abort.
	if _, err := piRequest(ctx, d, "clear_queue", ""); err != nil {
		return err
	}
	_, err := piRequest(ctx, d, "abort", "")
	return err
}

func (piProtocol) consume(d *stdioDriver, turn *driverTurn, frame driverFrame, raw json.RawMessage) {
	var ev cliEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	if ev.Type == "message_end" && ev.Message.Role == "assistant" {
		turn.parse.lastError = ""
		turn.observePiModel(ev.Message)
	}
	if ev.Message.ErrorMessage != "" {
		ev.Message.ErrorMessage = piDiagnostic(ev.Message.ErrorMessage)
	}
	if err := turn.parse.consume(ev, Hooks{}); err != nil {
		turn.parse.lastError = piDiagnostic(err.Error())
	}
	kind, action := classify("pi", ev), ev.Type
	if path := turn.parse.activityPath(ev.Args.Path); path != "" {
		action = kind + " " + path
	}
	if kind == "bash" && ev.Args.Command != "" {
		action = "bash " + ev.Args.Command
	}
	summary := ""
	if ev.Type == "message_end" && ev.Message.Role == "assistant" && ev.Message.StopReason == "toolUse" {
		var parts []string
		for _, part := range ev.Message.Content {
			if part.Type == "text" {
				parts = append(parts, part.Text)
			}
		}
		if summary = strings.TrimSpace(strings.Join(parts, " ")); summary != "" {
			kind = "thinking"
		}
	}
	switch frame.Type {
	case "auto_retry_start":
		// A reattached pre-upgrade process can still emit native retry events.
		kind, action, raw = "waiting", "Pi is waiting to retry inference", nil
	case "auto_retry_end", "error", "agent_end":
		raw = nil
	default:
		if strings.Contains(string(raw), `"errorMessage"`) {
			raw = nil
		}
	}
	d.activity(turn, kind, action, raw, summary)
	// agent_end is only one underlying model execution. Automatic retry,
	// compaction and queued inputs can continue until agent_settled.
	if frame.Type == "agent_settled" {
		var turnErr error
		if turn.parse.lastError != "" && !turn.abortPending {
			turnErr = errors.New(turn.parse.lastError)
		}
		d.finish(turn, turn.abortPending, turnErr)
	}
}

func piRequest(ctx context.Context, d *stdioDriver, command, text string) (driverFrame, error) {
	id := strconv.FormatUint(d.nextID.Add(1), 10)
	frame := map[string]string{"id": id, "type": command}
	if command == "prompt" || command == "steer" || command == "follow_up" {
		frame["message"] = text
	}
	response, tidy, err := d.dispatch(ctx, id, frame)
	defer tidy()
	if err != nil {
		return driverFrame{}, err
	}
	reply, err := d.await(ctx, response)
	if err != nil {
		return reply, err
	}
	if !reply.Success {
		return reply, d.protocolError(command, piDiagnostic(terminalErrorMessage(reply.Error)))
	}
	return reply, nil
}

func (cli CLI) sessionProtocol(ctx context.Context, cfg SessionConfig) ([]string, driverProtocol, error) {
	switch cfg.Role.Backend {
	case "pi":
		args, err := piArgs(cfg)
		return args, piProtocol{}, err
	case "codex":
		args, err := cli.codexArgs(ctx, cfg)
		return args, &codexProtocol{}, err
	case "claude":
		args, protocol := claudeArgs(cfg)
		return args, protocol, nil
	case "acp":
		return nil, &acpProtocol{}, nil
	default:
		return nil, nil, fmt.Errorf("unsupported agent backend %q", cfg.Role.Backend)
	}
}

func sessionModel(cfg SessionConfig) string {
	model := strings.TrimSpace(cfg.Role.Model)
	if model == "default" {
		return ""
	}
	return model
}

func piDiagnostic(detail string) string {
	return failureSummary(summarizeExecutionError(redactFailureDiagnostic(detail)))
}

// piCooldownReport parses one shim rate-limit report into the affected
// provider-qualified model and its bounded, secret-redacted single-line
// cause. Reports carry only locally generated classifier text; arbitrary
// provider response bytes never reach this channel.
func piCooldownReport(line string) (ref, cause string, ok bool) {
	ref, cause, found := strings.Cut(strings.TrimSpace(line), " ")
	if !found {
		return "", "", false
	}
	provider, model, qualified := strings.Cut(ref, "/")
	if !qualified || strings.TrimSpace(provider) == "" || strings.TrimSpace(model) == "" ||
		strings.ContainsFunc(ref, unicode.IsControl) {
		return "", "", false
	}
	cause = piDiagnostic(cause)
	if cause == "" {
		cause = "provider rate limit"
	}
	return ref, cause, true
}

// Caller holds d.mu. An output overflow terminates the reader, so retain its
// cause ahead of earlier diagnostics. Otherwise prefer RPC errors and stderr
// over a bare exit status.
func (d *stdioDriver) piExitCause(reason error) error {
	if d.config.Role.Backend != "pi" {
		return reason
	}
	var overflow *outputLineOverflow
	if errors.As(reason, &overflow) {
		return reason
	}
	if d.turn != nil && d.turn.parse.lastError != "" {
		return errors.New(d.turn.parse.lastError)
	}
	if d.lastStderr != "" {
		return fmt.Errorf("pi session exited: %s", d.lastStderr)
	}
	if reason != nil {
		return fmt.Errorf("pi session: %s", piDiagnostic(reason.Error()))
	}
	return nil
}
