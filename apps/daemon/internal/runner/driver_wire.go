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
	Subtype    json.RawMessage `json:"subtype"`
	Model      json.RawMessage `json:"model"`
	Params     json.RawMessage `json:"params"`
	Result     json.RawMessage `json:"result"`
	Error      json.RawMessage `json:"error"`
	Data       json.RawMessage `json:"data"`
	Success    bool            `json:"success"`
	RequestID  string          `json:"request_id"`
	UUID       string          `json:"uuid"`
	SessionRef string          `json:"session_id"`
	Request    struct {
		Subtype string `json:"subtype"`
	} `json:"request"`
	Response struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Error     string          `json:"error"`
		Result    json.RawMessage `json:"response"`
	} `json:"response"`
}

func (d *stdioDriver) write(ctx context.Context, frame any) error {
	return d.writeFrame(ctx, frame, true)
}

// writeFrame serialises one protocol line to the child's stdin. On the
// shim transport allowAnchor lets the pending turn anchor ride this
// write; async replies and internal control writes must pass false so
// the anchor is only ever recorded on the first prompt write.
func (d *stdioDriver) writeFrame(ctx context.Context, frame any, allowAnchor bool) error {
	payload, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if err := d.ready(ctx); err != nil {
		return err
	}
	if t := d.transport; t != nil {
		if t.client == nil {
			return errSessionClosed
		}
		anchor := ""
		if allowAnchor {
			d.mu.Lock()
			if d.anchorArmed && d.anchorPending != "" {
				anchor = d.anchorPending
				d.anchorPending = ""
			}
			d.mu.Unlock()
		}
		// The shim journals raw stdin bytes verbatim; the NDJSON framing
		// newline that the direct pipe path appends must ride here too,
		// otherwise replayed frames concatenate adjacent protocol lines.
		return t.client.WriteStdin(ctx, append(payload, '\n'), false, anchor)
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
	if request, ok := frame.(map[string]any); ok && request["method"] == "turn/start" && d.config.Role.Backend == "codex" && d.turn != nil {
		d.turn.codexStartRequest = key
	}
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
	return &driverProtocolError{method: method, cause: state.executionError(d.redactSecrets(detail))}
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
		// A live native waiter owns this reply: never let it enter the
		// historical request mapping for a second processing.
		delete(d.sentRequests, key)
		delete(d.sentRequests, "ctrl:"+key)
		// Bind on the reader before waking prompt. The very next frame
		// can be submit_review for this turn, even on a busy daemon.
		if turn := d.turn; turn != nil && turn.codexStartRequest == key {
			turn.codexStartRequest = ""
			if len(frame.Error) == 0 || string(frame.Error) == "null" {
				if id, err := codexStartedTurnID(frame.Result); err == nil {
					turn.id = id
				}
			}
		}
		frame.activeTurn = d.turn
		waiter <- frame
		return
	}
	if len(frame.ID) != 0 && frame.Method != "" {
		if d.transport != nil && d.deferServerReply(frame) {
			return
		}
		d.answerServerRequest(frame)
		return
	}
	if frame.Type == "control_request" {
		if d.transport != nil && d.deferClaudeReply(frame) {
			return
		}
		d.rejectClaudeRequest(frame)
		return
	}
	if turn := d.turn; turn != nil {
		if d.transport != nil {
			if cmd, historic := d.takeHistoricCommandReply(frame); historic {
				d.applyHistoricReply(frame, cmd)
				return
			}
		}
		d.proto.consume(d, turn, frame, json.RawMessage(bytes.Clone(line)))
	} else {
		if d.transport != nil {
			if cmd, historic := d.takeHistoricCommandReply(frame); historic {
				// Session handshakes can complete while no turn is open.
				d.applyHistoricReply(frame, cmd)
			}
		}
		if p, ok := d.proto.(*claudeProtocol); ok {
			p.captureInitModel(d, frame)
		}
	}
	if d.transport != nil && d.session == "" {
		if p, ok := d.proto.(*claudeProtocol); ok && p.sessionID != "" {
			d.session = p.sessionID // recovered from replayed events
		}
	}
}

func (d *stdioDriver) answerServerRequest(frame driverFrame) {
	d.writeReply(d.serverRequestReply(frame))
}

// serverRequestReply builds the client reply for an inbound
// JSON-RPC server request; split out so replay can defer it verbatim.
func (d *stdioDriver) serverRequestReply(frame driverFrame) map[string]any {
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
		case "item/tool/call":
			if d.config.reviewDecisionFile != "" {
				reply["result"] = d.submitReviewTool(frame.Params)
			}
		case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
			reply["result"] = map[string]string{"decision": "decline"}
		}
	}
	if reply["result"] == nil {
		reply["error"] = map[string]any{"code": -32601, "message": "Client capability is unavailable"}
	}
	return reply
}

func (d *stdioDriver) claudeRejectReply(frame driverFrame) map[string]any {
	return map[string]any{
		"type": "control_response", "response": map[string]any{
			"subtype": "success", "request_id": frame.RequestID,
			"response": map[string]string{"behavior": "deny", "message": "Interactive approval is unavailable"},
		},
	}
}

func (d *stdioDriver) rejectClaudeRequest(frame driverFrame) {
	d.writeReply(d.claudeRejectReply(frame))
}

func (d *stdioDriver) writeReply(reply map[string]any) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), driverRequestTimeout)
		defer cancel()
		_ = d.writeFrame(ctx, reply, false)
	}()
}

// wireModel leniently extracts a usable model name from a wire field:
// anything but a JSON string decodes to "", and an empty name or the
// literal "default" is ignored, so unknown or wrong-typed payload
// shapes can never break text, usage, or identity decoding.
func wireModel(raw json.RawMessage) string {
	var model string
	if json.Unmarshal(raw, &model) != nil {
		return ""
	}
	if model = strings.TrimSpace(model); model == "" || model == "default" {
		return ""
	}
	return model
}

func (d *stdioDriver) activity(turn *driverTurn, typ, action string, raw json.RawMessage, summary string) {
	d.markStarted(turn)
	d.emit(SessionEvent{Kind: SessionActivity, SessionID: d.session, Model: d.turnModel(turn), PiModelRef: turn.modelRef, Usage: turn.parse.usage, Trace: runlog.Entry{
		TS: time.Now(), Type: typ, Action: action, Detail: raw, AnalysisSummary: summary,
		TokensIn: turn.parse.usage.In, TokensOut: turn.parse.usage.Out,
	}})
}
