package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type acpProtocol struct {
	canLoad bool
}

func (p *acpProtocol) init(ctx context.Context, d *stdioDriver) error {
	raw, err := d.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": 1, "clientCapabilities": map[string]any{},
		"clientInfo": map[string]string{"name": "clickvibe-daemon", "version": "1"},
	})
	if err != nil {
		return err
	}
	var init struct {
		ProtocolVersion   int
		AgentCapabilities struct{ LoadSession bool }
	}
	if err := json.Unmarshal(raw, &init); err != nil {
		return err
	}
	if init.ProtocolVersion != 1 {
		return fmt.Errorf("unsupported ACP protocol version %d", init.ProtocolVersion)
	}
	p.canLoad = init.AgentCapabilities.LoadSession
	params := map[string]any{"cwd": d.config.WorkDir, "mcpServers": []any{}}
	method := "session/new"
	if d.config.SessionID != "" {
		if !p.canLoad {
			return errors.New("ACP agent does not support resuming sessions")
		}
		method, params["sessionId"] = "session/load", d.config.SessionID
	}
	raw, err = d.rpc(ctx, method, params)
	if err != nil {
		return err
	}
	var session acpSessionConfig
	if err := json.Unmarshal(raw, &session); err != nil {
		return err
	}
	if session.SessionID == "" && method == "session/load" {
		session.SessionID = d.config.SessionID
	}
	if err := d.setSession(session.SessionID); err != nil {
		return err
	}
	return session.configure(ctx, d)
}

type acpSessionConfig struct {
	SessionID     string
	ConfigOptions []struct {
		ID, Category string
	}
	Modes struct {
		CurrentModeID  string
		AvailableModes []struct{ ID string }
	}
	Models *struct {
		CurrentModelID string
	}
}

func (s acpSessionConfig) configure(ctx context.Context, d *stdioDriver) error {
	modelID, modeID := "", ""
	for _, option := range s.ConfigOptions {
		switch option.Category {
		case "model":
			modelID = option.ID
		case "mode":
			modeID = option.ID
		}
	}
	if model := sessionModel(d.config); model != "" {
		switch {
		case modelID != "":
			if err := s.setOption(ctx, d, modelID, model); err != nil {
				return err
			}
		case s.Models != nil && s.Models.CurrentModelID == model:
		case s.Models != nil:
			if _, err := d.rpc(ctx, "session/set_model", map[string]string{"sessionId": s.SessionID, "modelId": model}); err != nil {
				return err
			}
		default:
			return errors.New("ACP agent does not expose model selection")
		}
	}
	if !d.config.ReadOnly {
		return nil
	}
	if modeID != "" {
		return s.setOption(ctx, d, modeID, "plan")
	}
	if s.Modes.CurrentModeID == "plan" {
		return nil
	}
	for _, mode := range s.Modes.AvailableModes {
		if mode.ID == "plan" {
			_, err := d.rpc(ctx, "session/set_mode", map[string]string{"sessionId": s.SessionID, "modeId": "plan"})
			return err
		}
	}
	return errors.New("ACP agent does not expose a read-only plan mode")
}

func (s acpSessionConfig) setOption(ctx context.Context, d *stdioDriver, id, value string) error {
	_, err := d.rpc(ctx, "session/set_config_option", map[string]string{
		"sessionId": s.SessionID, "configId": id, "value": value,
	})
	return err
}

func (*acpProtocol) prompt(ctx context.Context, d *stdioDriver, turn *driverTurn, text string) error {
	response, tidy, err := d.dispatchRPC(ctx, "session/prompt", map[string]any{
		"sessionId": d.SessionID(), "prompt": []map[string]string{{"type": "text", "text": text}},
	})
	if err != nil {
		return err
	}
	go func() {
		defer tidy()
		reply, err := d.await(context.Background(), response)
		if err != nil {
			return // process close/exit already terminates the active turn
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.turn != turn {
			return
		}
		turn.parse.text = turn.chunks.String()
		if len(reply.Error) != 0 && string(reply.Error) != "null" {
			d.finish(turn, false, d.protocolError("session/prompt", terminalErrorMessage(reply.Error)))
			return
		}
		var result struct {
			StopReason string
			Usage      struct{ InputTokens, OutputTokens int }
		}
		if err := json.Unmarshal(reply.Result, &result); err != nil {
			d.finish(turn, false, err)
			return
		}
		turn.parse.usage = Usage{In: result.Usage.InputTokens, Out: result.Usage.OutputTokens}
		switch result.StopReason {
		case "end_turn":
			d.finish(turn, false, nil)
		case "cancelled":
			d.finish(turn, true, nil)
		default:
			d.finish(turn, false, turn.parse.executionError(result.StopReason))
		}
	}()
	return nil
}

func (*acpProtocol) steer(context.Context, *stdioDriver, *driverTurn, string, SendMode) error {
	// ACP v1 allows only one session/prompt request per session. The
	// controller retains ordinary steering until the current turn ends.
	return ErrSteerUnsupported
}

func (*acpProtocol) abort(ctx context.Context, d *stdioDriver, _ *driverTurn) error {
	return d.write(ctx, rpcRequest("acp", 0, "session/cancel", map[string]string{"sessionId": d.SessionID()}))
}

func (*acpProtocol) consume(d *stdioDriver, turn *driverTurn, frame driverFrame, raw json.RawMessage) {
	if frame.Method != "session/update" {
		return
	}
	var ev struct {
		SessionID string
		Update    struct {
			SessionUpdate, Kind, Title string
			Content                    content
		}
	}
	if json.Unmarshal(frame.Params, &ev) != nil || ev.SessionID != d.session {
		return
	}
	typ, action := "turn", ev.Update.SessionUpdate
	switch ev.Update.SessionUpdate {
	case "agent_message_chunk":
		if ev.Update.Content.Type == "text" && turn.chunks.Len()+len(ev.Update.Content.Text) <= maxACPTextBytes {
			turn.chunks.WriteString(ev.Update.Content.Text)
		}
		typ = "message"
	case "agent_thought_chunk":
		typ = "thinking"
	case "tool_call", "tool_call_update":
		switch ev.Update.Kind {
		case "read":
			typ = "file_read"
		case "edit":
			typ = "file_edit"
		case "execute":
			typ = "bash"
		}
		action = strings.TrimSpace(typ + " " + ev.Update.Title)
	}
	d.activity(turn, typ, action, raw, "")
}

// CanReclaim reports whether the selected backend can reopen a parked session.
func (d *stdioDriver) CanReclaim() bool {
	if p, ok := d.proto.(*acpProtocol); ok {
		return p.canLoad
	}
	return true
}
