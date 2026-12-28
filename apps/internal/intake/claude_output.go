package intake

// Claude Code output handling for Intake (#998). A configured plain
// `claude -p` prints the assistant text only; the explicit session identity
// is preassigned with `--session-id <uuid>` (see native_session.go), so the
// text output stays untouched. Configured `--output-format json` or
// `stream-json` wraps the same reply in a protocol envelope; Intake returns
// the envelope's `result` as the reply, surfaces error results/malformed
// output as bounded failures, and keeps the raw stdout in call evidence.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// claudeParsedOutput is the validated result of one structured Claude round.
type claudeParsedOutput struct {
	Reply     string
	SessionID string
	// Failure is non-empty when the CLI reported an error result
	// (`is_error: true`, an error subtype, or an error event).
	Failure string
	// Malformed is non-nil when stdout does not match the configured
	// structured format (bad JSON, missing result event, missing result).
	Malformed error
}

// claudeOutputFormat returns the configured Claude write format, last flag
// wins, respecting `--` positional separator. Unconfigured defaults to
// "text".
func claudeOutputFormat(argv []string) string {
	format := "text"
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if a == "--output-format" {
			if i+1 < len(argv) {
				format = strings.ToLower(strings.TrimSpace(argv[i+1]))
				i++
			}
			continue
		}
		if v, ok := strings.CutPrefix(a, "--output-format="); ok {
			format = strings.ToLower(strings.TrimSpace(v))
		}
	}
	return format
}

// parseClaudeOutput validates the configured structured stdout format.
// Unstructured ("text") output is never JSON-parsed by this helper.
func parseClaudeOutput(format, raw string) claudeParsedOutput {
	switch format {
	case "json":
		return parseClaudeJSONOutput(raw)
	case "stream-json":
		return parseClaudeStreamOutput(raw)
	default:
		return claudeParsedOutput{Malformed: fmt.Errorf("不支持的 Claude 输出格式 %q", format)}
	}
}

func parseClaudeJSONOutput(raw string) claudeParsedOutput {
	body := strings.TrimSpace(raw)
	if body == "" {
		return claudeParsedOutput{Malformed: errors.New("Claude JSON 输出为空")}
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(body)))
	var obj map[string]json.RawMessage
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return claudeParsedOutput{Malformed: errors.New("Claude JSON 输出无法解析")}
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return claudeParsedOutput{Malformed: errors.New("Claude JSON 输出包含多余内容或多个 JSON 值")}
	}
	return claudeResultFromObject(obj, true)
}

func parseClaudeStreamOutput(raw string) claudeParsedOutput {
	var (
		out         claudeParsedOutput
		result      claudeParsedOutput
		foundResult bool
	)
	lineNo := 0
	for _, line := range strings.Split(raw, "\n") {
		lineNo++
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &obj); err != nil || obj == nil {
			return claudeParsedOutput{Malformed: fmt.Errorf("Claude stream-json 第 %d 行不是合法 JSON 对象", lineNo)}
		}
		typ := claudeStringField(obj, "type")
		if typ == "system" || typ == "result" {
			if sid := claudeStringField(obj, "session_id"); sid != "" {
				out.SessionID = sid
			}
		}
		switch typ {
		case "result":
			result = claudeResultFromObject(obj, false)
			if result.Malformed != nil {
				return result
			}
			foundResult = true
		case "error":
			msg := claudeStringField(obj, "error")
			if msg == "" {
				msg = claudeStringField(obj, "message")
			}
			if msg == "" {
				msg = "Claude stream-json 返回错误事件"
			}
			out.Failure = msg
			return out
		}
	}
	if !foundResult {
		return claudeParsedOutput{Malformed: errors.New("Claude stream-json 输出缺少 result 事件")}
	}
	if result.SessionID == "" {
		result.SessionID = out.SessionID
	}
	return result
}

func claudeResultFromObject(obj map[string]json.RawMessage, requireType bool) claudeParsedOutput {
	var out claudeParsedOutput
	if requireType {
		if typ := claudeStringField(obj, "type"); typ != "" && typ != "result" {
			return claudeParsedOutput{Malformed: fmt.Errorf("Claude JSON 输出类型 %q 不是 result", typ)}
		}
	}
	if raw, ok := obj["session_id"]; ok {
		sid, valid := claudeStrictString(raw)
		if !valid {
			return claudeParsedOutput{Malformed: errors.New("Claude session_id 字段不是字符串")}
		}
		out.SessionID = sid
	}
	isError := false
	if raw, ok := obj["is_error"]; ok {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &isError) != nil {
			return claudeParsedOutput{Malformed: errors.New("Claude is_error 字段无效")}
		}
	}
	subtype := claudeStringField(obj, "subtype")
	if raw, ok := obj["result"]; ok {
		text, valid := claudeStrictString(raw)
		if !valid {
			return claudeParsedOutput{Malformed: errors.New("Claude result 字段不是字符串")}
		}
		out.Reply = text
	} else if !(isError || strings.HasPrefix(strings.ToLower(subtype), "error")) {
		return claudeParsedOutput{Malformed: errors.New("Claude 输出缺少 result 字段")}
	}
	if isError || strings.HasPrefix(strings.ToLower(subtype), "error") {
		msg := strings.TrimSpace(out.Reply)
		if msg == "" {
			msg = strings.TrimSpace(subtype)
		}
		if msg == "" {
			msg = "未知错误"
		}
		out.Failure = msg
	}
	return out
}

func claudeStringField(obj map[string]json.RawMessage, key string) string {
	raw, ok := obj[key]
	if !ok {
		return ""
	}
	s, _ := claudeStrictString(raw)
	return s
}

// claudeStrictString decodes a JSON string field and rejects null or
// non-string values (json.Unmarshal silently maps null to "").
func claudeStrictString(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(trimmed, &s) != nil {
		return "", false
	}
	return s, true
}
