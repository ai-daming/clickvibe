package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

type driverFrame struct {
	activeTurn *driverTurn
	ID         json.RawMessage `json:"id"`
	Method     string          `json:"method"`
	Type       string          `json:"type"`
	Params     json.RawMessage `json:"params"`
	Result     json.RawMessage `json:"result"`
	Error      json.RawMessage `json:"error"`
	Data       json.RawMessage `json:"data"`
	Success    bool            `json:"success"`
	RequestID  string          `json:"request_id"`
	Response   struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Error     string          `json:"error"`
		Result    json.RawMessage `json:"response"`
	} `json:"response"`
}

func (d *stdioDriver) write(ctx context.Context, frame any) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if err := d.ready(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := d.input.SetWriteDeadline(deadline); err != nil {
			return err
		}
		defer d.input.SetWriteDeadline(time.Time{})
	}
	_, err = d.input.Write(append(payload, '\n'))
	return err
}

func (d *stdioDriver) dispatch(ctx context.Context, key string, frame any) (<-chan driverFrame, func(), error) {
	response := make(chan driverFrame, 1)
	d.mu.Lock()
	d.waiting[key] = response
	d.mu.Unlock()
	tidy := func() {
		d.mu.Lock()
		delete(d.waiting, key)
		d.mu.Unlock()
	}
	if err := d.write(ctx, frame); err != nil {
		tidy()
		return nil, func() {}, err
	}
	return response, tidy, nil
}

func (d *stdioDriver) await(ctx context.Context, response <-chan driverFrame) (driverFrame, error) {
	select {
	case reply := <-response:
		return reply, nil
	case <-d.done:
		return driverFrame{}, errSessionClosed
	case <-d.stop:
		return driverFrame{}, errSessionClosed
	case <-ctx.Done():
		return driverFrame{}, ctx.Err()
	}
}

func (d *stdioDriver) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	response, tidy, err := d.dispatchRPC(ctx, method, params)
	defer tidy()
	if err != nil {
		return nil, err
	}
	reply, err := d.await(ctx, response)
	if err != nil {
		return nil, err
	}
	if len(reply.Error) != 0 && string(reply.Error) != "null" {
		return nil, d.protocolError(method, terminalErrorMessage(reply.Error))
	}
	return reply.Result, nil
}

func (d *stdioDriver) dispatchRPC(ctx context.Context, method string, params any) (<-chan driverFrame, func(), error) {
	id := d.nextID.Add(1)
	return d.dispatch(ctx, strconv.FormatUint(id, 10), rpcRequest(d.config.Role.Backend, id, method, params))
}

func rpcRequest(backend string, id uint64, method string, params any) map[string]any {
	frame := map[string]any{"method": method}
	if params != nil {
		frame["params"] = params
	}
	if id != 0 {
		frame["id"] = id
	}
	if backend == "acp" {
		frame["jsonrpc"] = "2.0"
	}
	return frame
}

type driverProtocolError struct {
	method string
	cause  error
}

func (e *driverProtocolError) Error() string { return fmt.Sprintf("%s: %s", e.method, e.cause) }
func (e *driverProtocolError) Unwrap() error { return e.cause }

func (d *stdioDriver) protocolError(method, detail string) error {
	state := parseState{backend: d.config.Role.Backend}
	return &driverProtocolError{method: method, cause: state.executionError(detail)}
}

func idleProtocolError(err error) error {
	if err != nil {
		var protocolErr *driverProtocolError
		if errors.As(err, &protocolErr) {
			text := strings.ToLower(protocolErr.cause.Error())
			for _, m := range []string{"no active turn", "not currently streaming", "not streaming", "not currently running", "not active", "not in progress", "no running turn", "not found", "turn id mismatch"} {
				if strings.Contains(text, m) {
					return ErrSessionIdle
				}
			}
		}
	}
	return err
}

func (d *stdioDriver) onLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	if d.cli.Proxy.Enabled() {
		line = []byte(d.cli.Proxy.RedactURLCredentials(string(line)))
	}
	var frame driverFrame
	if err := json.Unmarshal(line, &frame); err != nil {
		d.onStderr(line)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var key string
	switch {
	case frame.Type == "control_response":
		key = frame.Response.RequestID
	case frame.Method == "":
		key = strings.Trim(string(frame.ID), `"`)
	}
	if waiter := d.waiting[key]; key != "" && waiter != nil {
		delete(d.waiting, key)
		frame.activeTurn = d.turn
		waiter <- frame
		return
	}
	if len(frame.ID) != 0 && frame.Method != "" {
		d.rejectServerRequest(frame)
		return
	}
	if frame.Type == "control_request" {
		d.rejectClaudeRequest(frame)
		return
	}
	if turn := d.turn; turn != nil {
		d.proto.consume(d, turn, frame, json.RawMessage(bytes.Clone(line)))
	}
}

func (d *stdioDriver) rejectServerRequest(frame driverFrame) {
	id := frame.ID
	reply := map[string]any{"id": id}
	switch d.config.Role.Backend {
	case "acp":
		reply["jsonrpc"] = "2.0"
		if frame.Method == "session/request_permission" {
			reply["result"] = map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}
		}
	case "codex":
		switch frame.Method {
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
			reply["result"] = map[string]string{"decision": "decline"}
		}
	}
	if reply["result"] == nil {
		reply["error"] = map[string]any{"code": -32601, "message": "Client capability is unavailable"}
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), driverRequestTimeout)
		defer cancel()
		_ = d.write(ctx, reply)
	}()
}

func (d *stdioDriver) rejectClaudeRequest(frame driverFrame) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), driverRequestTimeout)
		defer cancel()
		_ = d.write(ctx, map[string]any{
			"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": frame.RequestID,
				"response": map[string]string{"behavior": "deny", "message": "Interactive approval is unavailable"},
			},
		})
	}()
}

func (d *stdioDriver) activity(turn *driverTurn, typ, action string, raw json.RawMessage, summary string) {
	d.markStarted(turn)
	d.emit(SessionEvent{Kind: SessionActivity, SessionID: d.session, Usage: turn.parse.usage, Trace: runlog.Entry{
		TS: time.Now(), Type: typ, Action: action, Detail: raw, AnalysisSummary: summary,
		TokensIn: turn.parse.usage.In, TokensOut: turn.parse.usage.Out,
	}})
}
