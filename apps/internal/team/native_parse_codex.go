package team

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

type codexLine struct {
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

type codexState struct {
	provider        string
	model           string
	pendingText     []string
	pendingCalls    []int
	lastAgent       string
	terminalSeen    bool
	lastTimestamp   string
	sawSessionEvent bool
}

func parseCodexRollout(ev *nativeEvidence, file string, r io.Reader) error {
	st := &codexState{}
	err := forEachNativeLine(r, nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		if !terminated && len(bytes.TrimSpace(line)) == 0 && !oversized {
			return
		}
		var cl codexLine
		if !nativeJSONLine(ev, file, lineNo, line, terminated, oversized, &cl) {
			return
		}
		if cl.Timestamp != "" {
			noteTimestamp(ev, cl.Timestamp)
			st.lastTimestamp = cl.Timestamp
		}
		payload, ok := decodeJSONMap(cl.Payload)
		if !ok {
			if cl.Type != "world_state" {
				ev.Gaps = append(ev.Gaps, nativeGap{Reason: nativeGapMalformedRecord, File: file, Line: lineNo, Detail: "payload is not a JSON object"})
			}
			return
		}
		st.sawSessionEvent = true
		switch cl.Type {
		case "session_meta":
			if id := firstJSONString(payload, "session_id", "id"); id != "" && ev.NativeSessionID == "" {
				ev.NativeSessionID = id
			}
			if v := jsonString(payload["cli_version"]); v != "" && ev.CLIVersion == "" {
				ev.CLIVersion = v
			}
			if p := jsonString(payload["model_provider"]); p != "" {
				st.provider = p
				ev.Provider = p
			}
			if ts := jsonString(payload["timestamp"]); ts != "" {
				noteTimestamp(ev, ts)
			}
		case "turn_context":
			if m := jsonString(payload["model"]); m != "" {
				st.model = m
				if ev.Model == "" {
					ev.Model = m
				}
			}
		case "token_usage_record":
			codexHandleUsage(ev, file, cl.Timestamp, payload, st)
		case "response_item":
			codexHandleResponseItem(ev, file, cl.Timestamp, payload, st)
		case "event_msg":
			codexHandleEventMsg(ev, file, cl.Timestamp, payload, st)
		}
	})
	codexFinish(ev, file, st)
	return err
}

func codexHandleUsage(ev *nativeEvidence, file, ts string, payload map[string]json.RawMessage, st *codexState) {
	req := nativeRequest{
		Timestamp: ts,
		Model:     jsonString(payload["model"]),
		Provider:  st.provider,
		RequestID: jsonString(payload["response_id"]),
		Usage:     rawJSON(payload["usage"]),
		Text:      joinTextBlocks(st.pendingText),
		Source:    "token_usage_record",
		File:      file,
	}
	if req.Model == "" {
		req.Model = st.model
	}
	idx := addNativeRequest(ev, req)
	for _, ci := range st.pendingCalls {
		if ci >= 0 && ci < len(ev.ToolCalls) {
			ev.ToolCalls[ci].Request = idx
		}
	}
	st.pendingText = nil
	st.pendingCalls = nil
}

func codexHandleResponseItem(ev *nativeEvidence, file, ts string, payload map[string]json.RawMessage, st *codexState) {
	typ := jsonString(payload["type"])
	switch typ {
	case "message":
		role := jsonString(payload["role"])
		texts := codexContentTexts(payload["content"])
		text := joinTextBlocks(texts)
		switch role {
		case "user":
			if text != "" {
				codexAddPrompt(ev, text, ts, "response_item.message", file)
			}
		case "assistant":
			if text != "" {
				st.pendingText = append(st.pendingText, text)
			}
		}
	case "custom_tool_call", "function_call":
		id := firstJSONString(payload, "call_id", "id")
		argsKey := "input"
		if typ == "function_call" {
			argsKey = "arguments"
		}
		ci := len(ev.ToolCalls)
		ev.ToolCalls = append(ev.ToolCalls, nativeToolCall{
			ID: id, Name: jsonString(payload["name"]), Arguments: rawJSONValue(payload[argsKey]),
			Timestamp: ts, Status: jsonString(payload["status"]), Source: "response_item", File: file,
		})
		st.pendingCalls = append(st.pendingCalls, ci)
	case "custom_tool_call_output", "function_call_output":
		id := jsonString(payload["call_id"])
		ev.ToolResults = append(ev.ToolResults, nativeToolResult{
			CallID: id, Name: codexCallName(ev, id), Output: rawJSONValue(payload["output"]),
			Timestamp: ts, Source: "response_item", File: file,
		})
	}
}

func codexHandleEventMsg(ev *nativeEvidence, file, ts string, payload map[string]json.RawMessage, st *codexState) {
	typ := jsonString(payload["type"])
	switch typ {
	case "task_complete":
		msg := jsonString(payload["last_agent_message"])
		if msg != "" {
			ev.FinalText = msg
			st.lastAgent = msg
		}
		term := &nativeTerminal{Marker: "task_complete", Timestamp: ts, Source: "rollout", File: file}
		if v, ok := payload["duration_ms"]; ok {
			var n int64
			if json.Unmarshal(v, &n) == nil {
				term.DurationMS = int64Ptr(n)
			}
		}
		ev.Terminal = term
		st.terminalSeen = true
	case "turn_aborted", "turn_failed", "error":
		reason := firstJSONString(payload, "reason", "message", "error")
		term := &nativeTerminal{Marker: typ, Error: reason, Timestamp: ts, Source: "rollout", File: file}
		if v, ok := payload["duration_ms"]; ok {
			var n int64
			if json.Unmarshal(v, &n) == nil {
				term.DurationMS = int64Ptr(n)
			}
		}
		if typ != "turn_aborted" {
			term.IsError = boolPtr(true)
			addNativeError(ev, nativeError{Message: reason, Kind: typ, Timestamp: ts, Source: "rollout", File: file})
		}
		ev.Terminal = term
		st.terminalSeen = true
	case "item_completed":
		var item map[string]json.RawMessage
		if json.Unmarshal(payload["item"], &item) != nil {
			return
		}
		itemType := jsonString(item["type"])
		id := jsonString(item["id"])
		status := jsonString(item["status"])
		switch itemType {
		case "UserMessage":
			text := joinTextBlocks(codexContentTexts(item["content"]))
			if text != "" {
				codexAddPrompt(ev, text, ts, "event_msg.UserMessage", file)
			}
		case "AgentMessage":
			if text := joinTextBlocks(codexContentTexts(item["content"])); text != "" {
				st.lastAgent = text
			}
		case "Reasoning":
			// reasoning payload is preserved in the raw rollout; no separate evidence row
		case "":
		default:
			codexAddCompletedItem(ev, file, ts, id, itemType, status, item)
		}
	}
}

func codexAddCompletedItem(ev *nativeEvidence, file, ts, id, itemType, status string, item map[string]json.RawMessage) {
	args := map[string]json.RawMessage{}
	for _, k := range []string{"command", "cwd", "parsed_cmd", "source", "changes", "server", "tool", "arguments", "kind", "query", "action"} {
		if v, ok := item[k]; ok {
			args[k] = v
		}
	}
	var argsRaw json.RawMessage
	if len(args) > 0 {
		argsRaw = rawJSON(nativeMustJSON(args))
	}
	ev.ToolCalls = append(ev.ToolCalls, nativeToolCall{
		ID: id, Name: itemType, Arguments: argsRaw, Timestamp: ts,
		Status: status, Source: "item_completed", File: file,
	})
	res := nativeToolResult{
		CallID: id, Name: itemType, Output: rawJSONValue(nativeMustJSON(item)),
		Timestamp: ts, Status: status, Source: "item_completed", File: file,
	}
	switch status {
	case "failed":
		res.IsError = boolPtr(true)
	case "completed":
		if ec, ok := item["exit_code"]; ok {
			var code int
			if json.Unmarshal(ec, &code) == nil {
				if code != 0 {
					res.IsError = boolPtr(true)
				} else {
					res.IsError = boolPtr(false)
				}
			}
		}
	}
	if d, ok := codexDurationMS(item["duration"]); ok {
		res.DurationMS = int64Ptr(d)
	}
	ev.ToolResults = append(ev.ToolResults, res)
	if status == "failed" {
		msg := ""
		if em, ok := item["error"]; ok {
			if m, ok := decodeJSONMap(em); ok {
				msg = jsonString(m["message"])
			} else {
				msg = jsonString(em)
			}
		}
		addNativeError(ev, nativeError{
			Message: msg, Kind: itemType, Timestamp: ts, Source: "item_completed", File: file,
		})
	}
}

func codexFinish(ev *nativeEvidence, file string, st *codexState) {
	if len(st.pendingText) > 0 || len(st.pendingCalls) > 0 {
		req := nativeRequest{
			Timestamp: st.lastTimestamp,
			Model:     st.model,
			Provider:  st.provider,
			Text:      joinTextBlocks(st.pendingText),
			Source:    "response_item",
			File:      file,
		}
		idx := addNativeRequest(ev, req)
		for _, ci := range st.pendingCalls {
			if ci >= 0 && ci < len(ev.ToolCalls) {
				ev.ToolCalls[ci].Request = idx
			}
		}
		ev.Gaps = append(ev.Gaps, nativeGap{
			Reason: nativeGapTruncatedRecord, File: file,
			Detail: "response observed without a token_usage_record; usage and request id are unknown",
		})
	}
	if st.sawSessionEvent && !st.terminalSeen && ev.Terminal == nil {
		ev.Gaps = append(ev.Gaps, nativeGap{
			Reason: nativeGapTruncatedRecord, File: file,
			Detail: "no task_complete terminal event observed",
		})
	}
}

func parseCodexHistory(ev *nativeEvidence, file string, r io.Reader) error {
	return forEachNativeLine(r, nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		if !terminated && len(bytes.TrimSpace(line)) == 0 && !oversized {
			return
		}
		var h struct {
			SessionID string `json:"session_id"`
			Text      string `json:"text"`
		}
		if !nativeJSONLine(ev, file, lineNo, line, terminated, oversized, &h) {
			return
		}
		if ev.NativeSessionID == "" && h.SessionID != "" {
			ev.NativeSessionID = h.SessionID
		}
		if h.Text != "" {
			addNativePrompt(ev, h.Text, "", "history", file)
		}
	})
}

func codexAddPrompt(ev *nativeEvidence, text, ts, source, file string) {
	for i := range ev.Prompts {
		if ev.Prompts[i].Text == text {
			return
		}
	}
	addNativePrompt(ev, text, ts, source, file)
}

func codexContentTexts(raw json.RawMessage) []string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return []string{s}
		}
		return nil
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(trimmed, &blocks) != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		if b.Text != "" && (b.Type == "" || strings.Contains(strings.ToLower(b.Type), "text")) {
			out = append(out, b.Text)
		}
	}
	return out
}

func codexCallName(ev *nativeEvidence, id string) string {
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

func codexDurationMS(raw json.RawMessage) (int64, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, false
	}
	var d struct {
		Secs  int64 `json:"secs"`
		Nanos int64 `json:"nanos"`
	}
	if json.Unmarshal(raw, &d) != nil {
		return 0, false
	}
	return d.Secs*1000 + d.Nanos/1e6, true
}

func decodeJSONMap(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(trimmed, &m) != nil {
		return nil, false
	}
	return m, true
}

func jsonString(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	return ""
}

func firstJSONString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		if v := jsonString(m[k]); v != "" {
			return v
		}
	}
	return ""
}

// parseCodexStdout is the fallback for `codex exec --json` raw streams
// when no native rollout exists. Plain text stdout is preserved by the
// launch journal and contributes no structured facts.
func parseCodexStdout(ev *nativeEvidence, raw []byte) {
	if len(ev.Requests) > 0 {
		return
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}
	lastAgent := ""
	var pendingCallIDs []int
	_ = forEachNativeLine(bytes.NewReader(raw), nativeMaxLine, func(line []byte, lineNo int, terminated, oversized bool) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			return
		}
		var m map[string]json.RawMessage
		if json.Unmarshal(line, &m) != nil {
			return
		}
		typ := jsonString(m["type"])
		switch typ {
		case "thread.started":
			if id := firstJSONString(m, "thread_id", "session_id"); id != "" && ev.NativeSessionID == "" {
				ev.NativeSessionID = id
			}
		case "item.completed", "item.started":
			var item map[string]json.RawMessage
			if json.Unmarshal(m["item"], &item) != nil {
				return
			}
			itemType := jsonString(item["type"])
			id := jsonString(item["id"])
			status := jsonString(item["status"])
			switch itemType {
			case "agent_message":
				if text := firstJSONString(item, "text"); text != "" {
					lastAgent = text
				}
			case "command_execution":
				if typ == "item.completed" {
					codexAddCompletedItem(ev, "", "", id, "command_execution", status, item)
				} else {
					ci := len(ev.ToolCalls)
					ev.ToolCalls = append(ev.ToolCalls, nativeToolCall{
						ID: id, Name: "command_execution", Arguments: rawJSONValue(item["command"]),
						Status: status, Source: "stdout",
					})
					pendingCallIDs = append(pendingCallIDs, ci)
				}
			case "error":
				addNativeError(ev, nativeError{
					Message: firstJSONString(item, "message"), Kind: "error", Source: "stdout",
				})
			}
		case "turn.completed":
			req := nativeRequest{
				Usage:  rawJSON(m["usage"]),
				Source: "stdout",
			}
			if len(req.Usage) > 0 {
				idx := addNativeRequest(ev, req)
				for _, ci := range pendingCallIDs {
					if ci >= 0 && ci < len(ev.ToolCalls) {
						ev.ToolCalls[ci].Request = idx
					}
				}
				pendingCallIDs = nil
			}
			term := &nativeTerminal{Marker: "turn_completed", Usage: rawJSON(m["usage"]), Source: "stdout"}
			ev.Terminal = term
			if lastAgent != "" {
				ev.FinalText = lastAgent
			}
		case "turn.failed", "error":
			msg := ""
			if em, ok := decodeJSONMap(m["error"]); ok {
				msg = firstJSONString(em, "message")
			}
			if msg == "" {
				msg = firstJSONString(m, "message")
			}
			ev.Terminal = &nativeTerminal{Marker: typ, IsError: boolPtr(true), Error: msg, Source: "stdout"}
			addNativeError(ev, nativeError{Message: msg, Kind: typ, Source: "stdout"})
		}
	})
}
