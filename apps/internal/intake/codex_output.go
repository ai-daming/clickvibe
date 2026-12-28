package intake

// Codex output handling for Intake (#998). Plain `codex exec` prints assistant
// text only, while explicit session identity comes from the `--json` JSONL
// stream (`thread.started` carries `thread_id`). Intake normalizes the launch
// argv so Codex always emits that stream (preserving an explicitly configured
// `--json`), exposes only assistant `agent_message` text as the user reply,
// surfaces malformed/error output as bounded failures, and keeps the exact
// original stdout in call evidence.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// codexParsedOutput is the validated result of one Codex `--json` round.
type codexParsedOutput struct {
	Reply     string
	SessionID string
	// Failure is non-empty when the stream reports an error event or a
	// failed turn. No assistant reply is returned alongside it.
	Failure string
	// Malformed is non-nil when stdout does not satisfy the JSONL contract
	// (empty, non-JSON line, missing type/item fields, or no terminal event).
	Malformed error
}

// failureDetail returns the bounded diagnostic fragment for the parser
// outcome (empty when the stream is a clean success). Callers redact and
// bound the final message.
func (o codexParsedOutput) failureDetail() string {
	switch {
	case o.Malformed != nil:
		return "Codex 输出无效: " + o.Malformed.Error()
	case o.Failure != "":
		return "Codex 返回错误结果: " + o.Failure
	}
	return ""
}

// codexNormalizeArgv returns the launch argv with `--json` inserted after
// `codex exec` when the configured argv does not already request JSONL before
// the `--` positional separator. An explicitly configured `--json` is
// preserved exactly and never duplicated; the configured slice itself is
// never mutated.
func codexNormalizeArgv(argv []string) []string {
	if len(argv) < 2 || protocol.CommandName(argv) != intakeNativeCodex || argv[1] != "exec" {
		return argv
	}
	for i := 2; i < len(argv); i++ {
		if argv[i] == "--" {
			break
		}
		if argv[i] == "--json" {
			return argv
		}
	}
	out := make([]string, 0, len(argv)+1)
	out = append(out, argv[:2]...)
	out = append(out, "--json")
	out = append(out, argv[2:]...)
	return out
}

// parseCodexOutput validates one round's stdout against Codex's `--json`
// JSONL event contract. Every non-empty line must be a JSON object with a
// string `type`; a clean stream ends with `turn.completed`. Error events and
// failed turns surface as Failure; truncation and malformed lines surface as
// Malformed, so callers never treat them as a successful round.
func parseCodexOutput(raw string) codexParsedOutput {
	var out codexParsedOutput
	var texts []string
	foundEvent := false
	terminal := false
	pendingDiagnostic := ""
	lineNo := 0
	for _, line := range strings.Split(raw, "\n") {
		lineNo++
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &obj); err != nil || obj == nil {
			return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行不是合法 JSON 对象", lineNo)}
		}
		typ, ok := codexStrictString(obj["type"])
		if !ok || typ == "" {
			return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行缺少 type 字段", lineNo)}
		}
		foundEvent = true
		switch typ {
		case "thread.started":
			if rawID, present := obj["thread_id"]; present {
				id, valid := codexStrictString(rawID)
				if !valid {
					return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 thread_id 不是字符串", lineNo)}
				}
				if id != "" {
					if out.SessionID != "" && out.SessionID != id {
						return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 thread.started 会话标识不一致", lineNo)}
					}
					out.SessionID = id
				}
			}
		case "item.started", "item.updated", "item.completed":
			itemRaw, present := obj["item"]
			if !present {
				return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行缺少 item 字段", lineNo)}
			}
			var item map[string]json.RawMessage
			if err := json.Unmarshal(itemRaw, &item); err != nil || item == nil {
				return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 item 不是 JSON 对象", lineNo)}
			}
			itemTypeRaw, present := item["type"]
			if !present {
				return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 item 缺少 type 字段", lineNo)}
			}
			itemType, valid := codexStrictString(itemTypeRaw)
			if !valid || itemType == "" {
				return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 item.type 不是非空字符串", lineNo)}
			}
			switch itemType {
			case "agent_message":
				if typ != "item.completed" {
					continue
				}
				textRaw, present := item["text"]
				if !present {
					return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 agent_message 缺少 text 字段", lineNo)}
				}
				text, valid := codexStrictString(textRaw)
				if !valid {
					return codexParsedOutput{Malformed: fmt.Errorf("Codex JSONL 第 %d 行 agent_message.text 不是字符串", lineNo)}
				}
				if text != "" {
					texts = append(texts, text)
				}
			case "error":
				// Codex emits recoverable warning/error items (for example a
				// model-metadata warning) before continuing the turn. Keep the
				// diagnostic for a failed/truncated stream, but let a later
				// successful turn.completed settle the round; the raw event
				// stays in call evidence.
				msg := codexErrorItemMessage(item)
				if msg == "" {
					msg = "Codex 返回错误事件"
				}
				if pendingDiagnostic == "" {
					pendingDiagnostic = msg
				}
			}
		case "turn.completed":
			terminal = true
			// A recovered diagnostic before the successful terminal does not
			// fail the round; only a failed/missing terminal does.
			pendingDiagnostic = ""
		case "turn.failed":
			msg := codexErrorMessage(obj)
			if msg == "" {
				msg = "Codex 回合失败"
			}
			out.Failure = msg
			return out
		case "error":
			// A nonterminal error event may precede a recovered turn; hold
			// it as a diagnostic unless the stream ends without success.
			msg := codexErrorMessage(obj)
			if msg == "" {
				msg = "Codex 返回错误事件"
			}
			if pendingDiagnostic == "" {
				pendingDiagnostic = msg
			}
		}
	}
	switch {
	case !foundEvent:
		return codexParsedOutput{Malformed: errors.New("Codex JSONL 输出为空")}
	case !terminal:
		if pendingDiagnostic != "" {
			out.Failure = pendingDiagnostic
			return out
		}
		return codexParsedOutput{Malformed: errors.New("Codex JSONL 输出缺少 turn.completed 结束事件")}
	}
	out.Reply = strings.TrimSpace(strings.Join(texts, "\n"))
	return out
}

func codexErrorMessage(obj map[string]json.RawMessage) string {
	if raw, present := obj["error"]; present {
		if s, ok := codexStrictString(raw); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
		var nested map[string]json.RawMessage
		if json.Unmarshal(raw, &nested) == nil {
			if msg := codexFirstStringField(nested, "message", "text"); msg != "" {
				return msg
			}
		}
	}
	return codexFirstStringField(obj, "message", "text")
}

func codexErrorItemMessage(item map[string]json.RawMessage) string {
	return codexFirstStringField(item, "message", "text")
}

func codexFirstStringField(obj map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		if raw, present := obj[key]; present {
			if s, ok := codexStrictString(raw); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// codexStrictString decodes a JSON string field and rejects null, missing or
// non-string values (json.Unmarshal silently maps null to "").
func codexStrictString(raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal([]byte(trimmed), &s) != nil {
		return "", false
	}
	return s, true
}
