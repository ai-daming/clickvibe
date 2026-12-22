package team

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

type claudeLine struct {
	Type                string          `json:"type"`
	Subtype             string          `json:"subtype"`
	Timestamp           string          `json:"timestamp"`
	SessionID           string          `json:"sessionId"`
	UUID                string          `json:"uuid"`
	Version             string          `json:"version"`
	RequestID           string          `json:"requestId"`
	Error               json.RawMessage `json:"error"`
	IsAPIErrorMessage   bool            `json:"isApiErrorMessage"`
	APIErrorIsTransient *bool           `json:"apiErrorIsTransient"`
	APIErrorStatus      *int            `json:"apiErrorStatus"`
	Model               string          `json:"model"`
	ToolDenialKind      string          `json:"toolDenialKind"`
	ToolUseResult       json.RawMessage `json:"toolUseResult"`
	Message             *claudeMessage  `json:"message"`
	Content             json.RawMessage `json:"content"`
}

type claudeMessage struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Model        string          `json:"model"`
	Content      json.RawMessage `json:"content"`
	StopReason   string          `json:"stop_reason"`
	StopSequence json.RawMessage `json:"stop_sequence"`
	Usage        json.RawMessage `json:"usage"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   *bool           `json:"is_error"`
}

type claudeParseState struct {
	byMessage map[string]int
	errors    map[int]bool
	lastIdx   int
	lastStop  string
	lastErr   bool
}

func newClaudeState(ev *nativeEvidence) *claudeParseState {
	st := &claudeParseState{byMessage: map[string]int{}, errors: map[int]bool{}}
	for i, r := range ev.Requests {
		if r.MessageID != "" {
			st.byMessage[r.MessageID] = i
		}
		if r.IsError != nil && *r.IsError {
			st.errors[i] = true
		}
	}
	return st
}

func claudeBlocks(raw json.RawMessage) (texts []string, blocks []claudeBlock) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil && s != "" {
			texts = append(texts, s)
		}
		return texts, nil
	}
	if trimmed[0] != '[' {
		return nil, nil
	}
	if err := json.Unmarshal(trimmed, &blocks); err != nil {
		return nil, nil
	}
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return texts, blocks
}

func claudeRawString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	return string(trimmed)
}

func parseClaudeTranscript(ev *nativeEvidence, file string, r io.Reader) error {
	st := newClaudeState(ev)
	err := forEachNativeLine(r, nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		if !terminated && len(bytes.TrimSpace(line)) == 0 && !oversized {
			return
		}
		var cl claudeLine
		if !nativeJSONLine(ev, file, lineNo, line, terminated, oversized, &cl) {
			return
		}
		if cl.Timestamp != "" {
			noteTimestamp(ev, cl.Timestamp)
		}
		if cl.SessionID != "" && ev.NativeSessionID == "" {
			ev.NativeSessionID = cl.SessionID
		}
		if cl.Version != "" && ev.CLIVersion == "" {
			ev.CLIVersion = cl.Version
		}
		switch cl.Type {
		case "user":
			claudeHandleUser(ev, file, cl.Timestamp, &cl, "transcript")
		case "assistant":
			claudeHandleAssistant(ev, file, cl.Timestamp, &cl, "transcript", st, false)
		case "system":
			if cl.Subtype != "" && strings.Contains(strings.ToLower(cl.Subtype), "error") {
				msg := claudeRawString(cl.Content)
				addNativeError(ev, nativeError{
					Message: msg, Kind: cl.Subtype, Timestamp: cl.Timestamp, Source: "transcript", File: file,
				})
			}
		case "result":
			claudeHandleResult(ev, cl.Content, "transcript", file, cl.Timestamp)
		}
	})
	if strings.Contains(file, "/subagents/") {
		return err
	}
	claudeFinish(ev, file, st)
	return err
}

func claudeHandleUser(ev *nativeEvidence, file, ts string, cl *claudeLine, source string) {
	if cl.Message == nil {
		return
	}
	texts, blocks := claudeBlocks(cl.Message.Content)
	if len(texts) > 0 {
		prompt := joinTextBlocks(texts)
		if prompt != "" {
			addNativePrompt(ev, prompt, ts, source, file)
		}
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		output := rawJSONValue(b.Content)
		if output == nil && len(cl.ToolUseResult) > 0 {
			output = rawJSONValue(cl.ToolUseResult)
		}
		name := claudeCallName(ev, b.ToolUseID)
		ev.ToolResults = append(ev.ToolResults, nativeToolResult{
			CallID: b.ToolUseID, Name: name, Output: output,
			IsError: b.IsError, Timestamp: ts, Source: source, File: file,
		})
	}
}

func claudeHandleAssistant(ev *nativeEvidence, file, ts string, cl *claudeLine, source string, st *claudeParseState, mergeOnly bool) {
	if cl.Message == nil {
		return
	}
	m := cl.Message
	key := m.ID
	if key == "" {
		key = cl.RequestID
	}
	idx := 0
	if key != "" {
		if i, ok := st.byMessage[key]; ok {
			idx = i + 1
		}
	}
	isErr := cl.IsAPIErrorMessage || claudeRawString(cl.Error) != ""
	errorKind := claudeRawString(cl.Error)
	if errorKind != "" {
		isErr = true
	}
	texts, blocks := claudeBlocks(m.Content)
	if idx == 0 {
		if mergeOnly {
			return
		}
		req := nativeRequest{
			Timestamp:   ts,
			Model:       m.Model,
			RequestID:   cl.RequestID,
			MessageID:   m.ID,
			Usage:       rawJSON(m.Usage),
			StopReason:  m.StopReason,
			IsError:     pointerIf(isErr, true),
			ErrorKind:   errorKind,
			ErrorStatus: cl.APIErrorStatus,
			Source:      source,
			File:        file,
		}
		if isErr {
			req.Error = claudeErrorText(texts, cl.Error)
		} else {
			req.Text = joinTextBlocks(texts)
		}
		idx = addNativeRequest(ev, req)
		if key != "" {
			st.byMessage[key] = idx - 1
		}
	} else {
		r := &ev.Requests[idx-1]
		if r.Timestamp == "" {
			r.Timestamp = ts
		}
		if r.Model == "" && m.Model != "" {
			r.Model = m.Model
		}
		if r.RequestID == "" && cl.RequestID != "" {
			r.RequestID = cl.RequestID
		}
		if len(r.Usage) == 0 && len(rawJSON(m.Usage)) > 0 {
			r.Usage = rawJSON(m.Usage)
		}
		if r.StopReason == "" && m.StopReason != "" {
			r.StopReason = m.StopReason
		}
		if isErr {
			r.IsError = boolPtr(true)
			if r.ErrorKind == "" {
				r.ErrorKind = errorKind
			}
			if r.ErrorStatus == nil && cl.APIErrorStatus != nil {
				r.ErrorStatus = cl.APIErrorStatus
			}
			if r.Error == "" {
				r.Error = claudeErrorText(texts, cl.Error)
			}
		} else if !mergeOnly {
			if txt := joinTextBlocks(texts); txt != "" {
				if r.Text == "" {
					r.Text = txt
				} else if !strings.Contains(r.Text, txt) {
					r.Text += "\n" + txt
				}
			}
		}
	}
	if isErr && !st.errors[idx-1] {
		st.errors[idx-1] = true
		msg := claudeErrorText(texts, cl.Error)
		kind := errorKind
		if kind == "" {
			kind = m.StopReason
		}
		addNativeError(ev, nativeError{
			Message: msg, Kind: kind, Status: cl.APIErrorStatus,
			Transient: cl.APIErrorIsTransient, RequestID: cl.RequestID,
			Timestamp: ts, Source: source, File: file,
		})
	}
	for _, b := range blocks {
		if b.Type != "tool_use" || b.ID == "" {
			continue
		}
		if claudeCallExists(ev, b.ID) {
			continue
		}
		ev.ToolCalls = append(ev.ToolCalls, nativeToolCall{
			ID: b.ID, Name: b.Name, Arguments: rawJSONValue(b.Input),
			Timestamp: ts, Request: idx, Source: source, File: file,
		})
	}
	st.lastIdx = idx
	st.lastStop = m.StopReason
	st.lastErr = isErr
}

func pointerIf(on bool, v bool) *bool {
	if !on {
		return nil
	}
	return &v
}

func claudeErrorText(texts []string, raw json.RawMessage) string {
	if s := joinTextBlocks(texts); s != "" {
		return s
	}
	return claudeRawString(raw)
}

func claudeCallName(ev *nativeEvidence, id string) string {
	if id == "" {
		return ""
	}
	for i := len(ev.ToolCalls) - 1; i >= 0; i-- {
		if ev.ToolCalls[i].ID == id {
			return ev.ToolCalls[i].Name
		}
	}
	return ""
}

func claudeCallExists(ev *nativeEvidence, id string) bool {
	for i := range ev.ToolCalls {
		if ev.ToolCalls[i].ID == id {
			return true
		}
	}
	return false
}

func claudeFinish(ev *nativeEvidence, file string, st *claudeParseState) {
	if st.lastIdx == 0 || st.lastIdx > len(ev.Requests) {
		return
	}
	req := ev.Requests[st.lastIdx-1]
	if req.StopReason != "" {
		ev.StopReason = req.StopReason
	}
	marker := "claude_stop_reason"
	if st.lastErr {
		marker = "claude_api_error"
	}
	term := &nativeTerminal{
		Marker: marker, StopReason: req.StopReason, Timestamp: ev.EndedAt,
		Source: "transcript", File: file,
	}
	if st.lastErr {
		term.IsError = boolPtr(true)
		term.Error = req.ErrorKind
	}
	if term.StopReason != "" || term.IsError != nil {
		ev.Terminal = term
	}
	if !st.lastErr && claudeNormalStop(req.StopReason) && req.Text != "" {
		ev.FinalText = req.Text
	}
}

func claudeNormalStop(stop string) bool {
	switch stop {
	case "end_turn", "stop_sequence", "max_tokens", "refusal", "pause_turn":
		return true
	}
	return false
}

// parseClaudeStdout parses Claude's NDJSON stream-json (or single JSON)
// output. It supplements terminal/error facts from the raw event stream
// and is the full fallback when no native transcript exists.
func parseClaudeStdout(ev *nativeEvidence, raw []byte) {
	hadRequests := len(ev.Requests) > 0
	st := newClaudeState(ev)
	seenEvents := 0
	parseEvent := func(line []byte) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			return
		}
		var env claudeLine
		if err := json.Unmarshal(line, &env); err != nil || env.Type == "" {
			return
		}
		seenEvents++
		if env.SessionID != "" && ev.NativeSessionID == "" {
			ev.NativeSessionID = env.SessionID
		}
		if env.Version != "" && ev.CLIVersion == "" {
			ev.CLIVersion = env.Version
		}
		if env.Timestamp != "" {
			noteTimestamp(ev, env.Timestamp)
		}
		switch env.Type {
		case "system":
			if env.Subtype == "init" && env.Model != "" && ev.Model == "" {
				ev.Model = env.Model
			}
			if strings.Contains(strings.ToLower(env.Subtype), "error") {
				addNativeError(ev, nativeError{Message: claudeRawString(env.Content), Kind: env.Subtype, Source: "stdout"})
			}
		case "assistant":
			claudeHandleAssistant(ev, "", "", &env, "stdout", st, hadRequests)
		case "user":
			if !hadRequests {
				claudeHandleUser(ev, "", "", &env, "stdout")
			}
		case "result":
			rawCopy := append(json.RawMessage(nil), line...)
			claudeHandleResult(ev, rawCopy, "stdout", "", env.Timestamp)
		case "error", "stream_error":
			addNativeError(ev, nativeError{
				Message: claudeRawString(env.Error), Kind: env.Type,
				Status: env.APIErrorStatus, Transient: env.APIErrorIsTransient,
				RequestID: env.RequestID, Timestamp: env.Timestamp, Source: "stdout",
			})
		}
	}
	_ = forEachNativeLine(bytes.NewReader(raw), nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		if !oversized {
			parseEvent(line)
		}
	})
	if seenEvents == 0 {
		// A single pretty-printed JSON result object still carries the
		// observable terminal facts.
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var env claudeLine
			if json.Unmarshal(trimmed, &env) == nil && env.Type != "" {
				parseEvent(trimmed)
			}
		}
	}
	if !envResultWasParsed(ev) && (!hadRequests || ev.Terminal == nil) {
		claudeFinish(ev, "", st)
	}
}

func envResultWasParsed(ev *nativeEvidence) bool {
	return ev.Terminal != nil && ev.Terminal.Marker == "claude_stream_result"
}

func claudeHandleResult(ev *nativeEvidence, raw json.RawMessage, source, file, ts string) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return
	}
	if typ := claudeRawString(m["type"]); typ != "" && typ != "result" {
		return
	}
	term := &nativeTerminal{Marker: "claude_stream_result", Source: source, File: file, Timestamp: ts}
	if v, ok := m["subtype"]; ok {
		term.Subtype = claudeRawString(v)
	}
	if v, ok := m["is_error"]; ok && len(bytes.TrimSpace(v)) > 0 && !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
		var b bool
		if json.Unmarshal(v, &b) == nil {
			term.IsError = boolPtr(b)
		}
	}
	if v, ok := m["duration_ms"]; ok {
		var n int64
		if json.Unmarshal(v, &n) == nil {
			term.DurationMS = int64Ptr(n)
		}
	}
	if v, ok := m["num_turns"]; ok {
		var n int
		if json.Unmarshal(v, &n) == nil {
			term.Turns = intPtr(n)
		}
	}
	term.Usage = rawJSON(m["usage"])
	term.TotalCostUSD = rawJSON(m["total_cost_usd"])
	term.ModelUsage = rawJSON(m["modelUsage"])
	if v, ok := m["session_id"]; ok {
		if id := claudeRawString(v); id != "" && ev.NativeSessionID == "" {
			ev.NativeSessionID = id
		}
	}
	result := ""
	if v, ok := m["result"]; ok {
		result = claudeRawString(v)
	}
	if term.IsError != nil && *term.IsError {
		term.Error = result
		addNativeError(ev, nativeError{
			Message: result, Kind: term.Subtype, Timestamp: ts, Source: source, File: file,
		})
	} else if result != "" {
		ev.FinalText = result
	}
	ev.Terminal = term
	if term.Subtype != "" {
		ev.StopReason = term.Subtype
	}
}
