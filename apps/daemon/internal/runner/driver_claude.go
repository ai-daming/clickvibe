package runner

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type claudeProtocol struct {
	sessionID        string
	state            string
	pending          []string
	assistantFailure string
	resultSeen       bool
	resultErr        error
}

func claudeArgs(cfg SessionConfig) ([]string, *claudeProtocol) {
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages", "--replay-user-messages"}
	session := cfg.SessionID
	if session == "" {
		session = uuid.NewString()
		args = append(args, "--session-id", session)
	} else {
		args = append(args, "--resume", session)
	}
	if cfg.ReadOnly {
		args = append(args, "--permission-mode", "plan", "--tools", "Read,Grep,Glob")
	} else if home := cfg.Env["CLICKVIBE_WORKER_HOME"]; home != "" {
		args = append(args, "--add-dir", home)
	}
	if cfg.claudeSettings != "" {
		args = append(args, "--settings", cfg.claudeSettings)
	}
	if cfg.claudeOutputSchema != "" {
		args = append(args, "--json-schema", cfg.claudeOutputSchema)
	}
	if model := sessionModel(cfg); model != "" {
		args = append(args, "--model", model)
	}
	return args, &claudeProtocol{sessionID: session}
}

func (p *claudeProtocol) init(ctx context.Context, d *stdioDriver) error {
	if _, err := claudeRequest(ctx, d, "initialize"); err != nil {
		return err
	}
	return d.setSession(p.sessionID)
}

func (p *claudeProtocol) prompt(ctx context.Context, d *stdioDriver, turn *driverTurn, text string) error {
	id := uuid.NewString()
	d.mu.Lock()
	p.state, p.pending, p.assistantFailure, p.resultSeen, p.resultErr = "", []string{id}, "", false, nil
	d.mu.Unlock()
	return p.writeUser(ctx, d, text, id)
}

func (p *claudeProtocol) steer(ctx context.Context, d *stdioDriver, turn *driverTurn, text string, _ SendMode) error {
	id := uuid.NewString()
	d.mu.Lock()
	if d.turn != turn {
		d.mu.Unlock()
		return ErrSessionIdle
	}
	// Reserve the input before writing so a concurrent result cannot finish
	// the previous input's turn while this message is in flight.
	p.pending = append(p.pending, id)
	d.mu.Unlock()

	err := p.writeUser(ctx, d, text, id)
	if err != nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.turn == turn {
			p.pending = slices.DeleteFunc(p.pending, func(pending string) bool { return pending == id })
			p.finishIfIdle(d, turn)
		}
	}
	return err
}

func (p *claudeProtocol) writeUser(ctx context.Context, d *stdioDriver, text, id string) error {
	return d.write(ctx, map[string]any{
		"type": "user", "session_id": p.sessionID, "uuid": id, "parent_tool_use_id": nil,
		"message": map[string]string{"role": "user", "content": text},
	})
}

func (*claudeProtocol) abort(ctx context.Context, d *stdioDriver, _ *driverTurn) error {
	reply, err := claudeRequest(ctx, d, "interrupt")
	if err != nil {
		return err
	}
	var receipt struct {
		StillQueued []string `json:"still_queued"`
	}
	_ = json.Unmarshal(reply, &receipt)
	if len(receipt.StillQueued) != 0 {
		return errors.New("Claude retained queued inputs after interrupt")
	}
	return nil
}

func (p *claudeProtocol) consume(d *stdioDriver, turn *driverTurn, frame driverFrame, raw json.RawMessage) {
	var ev cliEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	if p.sessionID == "" && ev.SessionID != "" {
		p.sessionID = ev.SessionID // recovered during reattach replay
	}
	if ev.SessionID != "" && ev.SessionID != p.sessionID {
		d.finish(turn, false, errors.New("Claude switched the session identity"))
		return
	}
	p.captureInitModel(d, frame)
	traceType, action := classify("claude", ev), ev.Type
	if frame.Type == "stream_event" {
		var stream struct {
			Event json.RawMessage
		}
		if json.Unmarshal(raw, &stream) == nil {
			var inner cliEvent
			if json.Unmarshal(stream.Event, &inner) == nil {
				traceType, action = classify("claude", inner), inner.Type
				if extracted := claudeToolAction(&turn.parse, traceType, inner.ContentBlock.Input); extracted != "" {
					action = extracted
				}
			}
		}
	} else if ev.Type == "assistant" {
		for _, part := range ev.Message.Content {
			if part.Type != "tool_use" {
				continue
			}
			if extracted := claudeToolAction(&turn.parse, traceType, part.Input); extracted != "" {
				action = extracted
			}
			break
		}
	}
	if frame.Type == "result" {
		var result struct {
			Errors           []string
			QueuedTurnCount  *int            `json:"queued_turn_count"`
			UserMessageID    string          `json:"user_message_uuid"`
			UserMessageIDs   []string        `json:"user_message_uuids"`
			StructuredOutput json.RawMessage `json:"structured_output"`
		}
		_ = json.Unmarshal(raw, &result)
		p.resultSeen = true
		switch {
		case len(result.UserMessageIDs) != 0:
			p.pending = slices.DeleteFunc(p.pending, func(id string) bool {
				return slices.Contains(result.UserMessageIDs, id)
			})
		case result.UserMessageID != "":
			p.pending = slices.DeleteFunc(p.pending, func(id string) bool { return id == result.UserMessageID })
		case len(p.pending) != 0:
			p.pending = p.pending[1:]
		}
		turn.parse.usage.In += ev.Usage.InputTokens
		turn.parse.usage.Out += ev.Usage.OutTokens
		if ev.Result != "" {
			turn.parse.text = ev.Result
		}
		p.resultErr = nil
		if ev.IsError {
			detail := ev.Result
			if detail == "" {
				detail = strings.Join(result.Errors, " ")
			}
			p.resultErr = turn.parse.executionError(detail)
			if limit := claudeResultModelLimitErrorWithFailure(raw, p.assistantFailure, time.Now()); limit != nil {
				p.resultErr = limit
			}
			p.assistantFailure = ""
		}
		if !ev.IsError && d.config.claudeOutputSchema != "" {
			turn.parse.text = ""
			if trimmed := strings.TrimSpace(string(result.StructuredOutput)); strings.HasPrefix(trimmed, "{") {
				turn.parse.text = trimmed
			} else {
				p.resultErr = errors.New("Claude result is missing a structured output object")
			}
		}
		if turn.abortPending && (result.QueuedTurnCount == nil || *result.QueuedTurnCount == 0) {
			d.activity(turn, traceType, action, raw, "")
			d.finish(turn, true, nil)
			return
		}
	} else if ev.Type == "assistant" {
		if p.assistantFailure == "" {
			if failure, ok := claudeScalar(ev.Error); ok {
				p.assistantFailure = strings.ToLower(failure)
			}
		}
		_ = turn.parse.consume(ev, Hooks{})
	}
	if ev.Type == "system" && ev.Subtype == "session_state_changed" {
		var status struct{ State string }
		_ = json.Unmarshal(raw, &status)
		p.state = status.State
	}
	d.activity(turn, traceType, action, raw, "")
	p.finishIfIdle(d, turn)
}

// captureInitModel also handles init frames that arrive before a prompt.
// The caller holds the driver lock.
func (p *claudeProtocol) captureInitModel(d *stdioDriver, frame driverFrame) {
	if frame.Type != "system" {
		return
	}
	var subtype string
	if json.Unmarshal(frame.Subtype, &subtype) != nil || subtype != "init" {
		return
	}
	if frame.SessionRef != "" && (p.sessionID != "" && p.sessionID != frame.SessionRef ||
		d.config.SessionID != "" && d.config.SessionID != frame.SessionRef) {
		return
	}
	if model := wireModel(frame.Model); model != "" {
		d.model = model
	}
}

// claudeToolAction extracts the published action from one tool_use input:
// only the command and file path fields are read, and the raw provider
// input is decoded leniently so malformed or unrelated tools keep the
// plain event name. The first local file path wins.
func claudeToolAction(s *parseState, class string, input json.RawMessage) string {
	var fields struct {
		Command      string `json:"command"`
		FilePath     string `json:"file_path"`
		Path         string `json:"path"`
		NotebookPath string `json:"notebook_path"`
	}
	if json.Unmarshal(input, &fields) != nil {
		return ""
	}
	switch class {
	case "bash":
		if fields.Command != "" {
			return "bash " + fields.Command
		}
	case "file_read", "file_edit":
		for _, path := range []string{fields.FilePath, fields.Path, fields.NotebookPath} {
			if local := s.activityPath(path); local != "" {
				return class + " " + local
			}
		}
	}
	return ""
}

func (p *claudeProtocol) finishIfIdle(d *stdioDriver, turn *driverTurn) {
	if p.resultSeen && len(p.pending) == 0 && (p.state == "idle" || p.state == "") {
		d.finish(turn, false, p.resultErr)
	}
}

func claudeRequest(ctx context.Context, d *stdioDriver, method string) (json.RawMessage, error) {
	id := strconv.FormatUint(d.nextID.Add(1), 10)
	request := map[string]any{"subtype": method}
	switch method {
	case "initialize":
		request["hooks"] = nil
	case "interrupt":
		request["cancel_queued"] = true
	}
	response, tidy, err := d.dispatch(ctx, id, map[string]any{
		"type": "control_request", "request_id": id, "request": request,
	})
	defer tidy()
	if err != nil {
		return nil, err
	}
	reply, err := d.await(ctx, response)
	if err != nil {
		return nil, err
	}
	if reply.Response.Subtype != "success" {
		return nil, d.protocolError(method, reply.Response.Error)
	}
	return reply.Response.Result, nil
}
