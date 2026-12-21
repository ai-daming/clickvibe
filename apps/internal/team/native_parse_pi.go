package team

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

type piSessionLine struct {
	Type      string     `json:"type"`
	Version   int        `json:"version"`
	ID        string     `json:"id"`
	Timestamp string     `json:"timestamp"`
	Provider  string     `json:"provider"`
	ModelID   string     `json:"modelId"`
	Message   *piMessage `json:"message"`
}

type piMessage struct {
	Role          string          `json:"role"`
	Content       json.RawMessage `json:"content"`
	Provider      string          `json:"provider"`
	Model         string          `json:"model"`
	API           string          `json:"api"`
	ResponseID    string          `json:"responseId"`
	StopReason    string          `json:"stopReason"`
	RawStopReason string          `json:"rawStopReason"`
	ErrorMessage  string          `json:"errorMessage"`
	Usage         json.RawMessage `json:"usage"`
	DurationMS    *int64          `json:"durationMs"`
	Timestamp     json.RawMessage `json:"timestamp"`
	ToolCallID    string          `json:"toolCallId"`
	ToolName      string          `json:"toolName"`
	IsError       *bool           `json:"isError"`
}

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

func parsePiContent(raw json.RawMessage) (texts []string, blocks []piBlock) {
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
		var generic []map[string]json.RawMessage
		if json.Unmarshal(trimmed, &generic) != nil {
			return nil, nil
		}
		for _, g := range generic {
			var b piBlock
			_ = json.Unmarshal(nativeMustJSON(g), &b)
			blocks = append(blocks, b)
		}
	}
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return texts, blocks
}

func nativeMustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

type piFileState struct {
	lastStopReason string
	lastText       string
	lastIsError    bool
	hasAssistant   bool
}

func parsePiSession(ev *nativeEvidence, file string, r io.Reader) error {
	var state piFileState
	currentProvider, currentModel := "", ""
	err := forEachNativeLine(r, nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		if !terminated && len(bytes.TrimSpace(line)) == 0 && !oversized {
			return
		}
		var pl piSessionLine
		if !nativeJSONLine(ev, file, lineNo, line, terminated, oversized, &pl) {
			return
		}
		ts := pl.Timestamp
		if ts != "" {
			noteTimestamp(ev, ts)
		}
		switch pl.Type {
		case "session":
			if ev.NativeSessionID == "" {
				ev.NativeSessionID = pl.ID
			}
		case "model_change":
			if pl.Provider != "" {
				currentProvider = pl.Provider
			}
			if pl.ModelID != "" {
				currentModel = pl.ModelID
			}
		case "message":
			if pl.Message == nil {
				return
			}
			piHandleMessage(ev, file, ts, pl.Message, currentProvider, currentModel, "message", &state)
		}
	})
	piFinishState(ev, file, &state)
	return err
}

func piHandleMessage(ev *nativeEvidence, file, ts string, m *piMessage, currentProvider, currentModel, source string, state *piFileState) {
	if m == nil {
		return
	}
	texts, blocks := parsePiContent(m.Content)
	switch m.Role {
	case "user":
		if text := joinTextBlocks(texts); text != "" {
			addNativePrompt(ev, text, ts, "message", file)
		}
	case "assistant":
		provider := m.Provider
		if provider == "" {
			provider = currentProvider
		}
		model := m.Model
		if model == "" {
			model = currentModel
		}
		req := nativeRequest{
			Timestamp:  ts,
			Model:      model,
			Provider:   provider,
			API:        m.API,
			RequestID:  m.ResponseID,
			Usage:      rawJSON(m.Usage),
			StopReason: m.StopReason,
			Text:       joinTextBlocks(texts),
			DurationMS: m.DurationMS,
			Source:     source,
			File:       file,
		}
		isErr := false
		if m.ErrorMessage != "" || m.StopReason == "error" {
			isErr = true
			req.IsError = boolPtr(true)
			req.ErrorKind = m.StopReason
			req.Error = m.ErrorMessage
			addNativeError(ev, nativeError{
				Message: m.ErrorMessage, Kind: m.StopReason, Timestamp: ts, Source: source, File: file,
			})
		}
		idx := addNativeRequest(ev, req)
		for _, b := range blocks {
			if b.Type != "toolCall" {
				continue
			}
			ev.ToolCalls = append(ev.ToolCalls, nativeToolCall{
				ID: b.ID, Name: b.Name, Arguments: rawJSONValue(b.Arguments),
				Timestamp: ts, Request: idx, Source: source, File: file,
			})
		}
		state.hasAssistant = true
		state.lastStopReason = m.StopReason
		state.lastText = req.Text
		state.lastIsError = isErr
	case "toolResult":
		name := m.ToolName
		if name == "" {
			name = piCallName(ev, m.ToolCallID)
		}
		ev.ToolResults = append(ev.ToolResults, nativeToolResult{
			CallID: m.ToolCallID, Name: name, Output: rawJSONValue(m.Content),
			IsError: m.IsError, Timestamp: ts, DurationMS: m.DurationMS,
			Source: source, File: file,
		})
	}
}

func piCallName(ev *nativeEvidence, id string) string {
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

func piFinishState(ev *nativeEvidence, file string, state *piFileState) {
	if !state.hasAssistant {
		return
	}
	if state.lastStopReason != "" {
		ev.StopReason = state.lastStopReason
		term := &nativeTerminal{
			Marker: "pi_stop_reason", StopReason: state.lastStopReason, Timestamp: ev.EndedAt,
			Source: "message", File: file,
		}
		if state.lastIsError {
			term.IsError = boolPtr(true)
		}
		ev.Terminal = term
	}
	// A final assistant text is only final when the CLI reported a normal
	// stop. A tool-use-only or failed/aborted turn leaves FinalText absent.
	if state.lastStopReason == "stop" && !state.lastIsError && state.lastText != "" {
		ev.FinalText = state.lastText
	}
}

// parsePiStdout is the raw-stream fallback when no Pi native session file
// exists. Plain text stdout is preserved by the launch journal and carries
// no structured event fields, so nothing is invented here.
func parsePiStdout(ev *nativeEvidence, raw []byte) {
	if len(ev.Requests) > 0 {
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	var state piFileState
	_ = forEachNativeLine(bytes.NewReader(raw), nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			return
		}
		var envelope struct {
			Type    string     `json:"type"`
			Message *piMessage `json:"message"`
		}
		if err := json.Unmarshal(line, &envelope); err != nil {
			return
		}
		if envelope.Message == nil {
			return
		}
		t := strings.ToLower(envelope.Type)
		if t != "" && !strings.Contains(t, "message") && !strings.HasSuffix(t, "_end") && t != "result" {
			return
		}
		if t != "" && strings.Contains(t, "update") {
			return
		}
		piHandleMessage(ev, "", "", envelope.Message, "", "", "stdout", &state)
	})
	piFinishState(ev, "", &state)
}
