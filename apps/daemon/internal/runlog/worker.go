package runlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

const (
	WorkerOutputBytes = 8 << 10
	workerLogSpace    = WorkerOutputBytes - 256 // Leave room for the continuation or omission notice.
)

type WorkerPage struct {
	Lines  []string
	Notice string
}

type logEvidence struct {
	Type         string `json:"type"`
	Message      string `json:"message"`
	Verification bool   `json:"verification,omitempty"`
}

type nativeLog struct {
	Type       string `json:"type"`
	Status     string `json:"status"`
	Summary    string `json:"summary"`
	Tool       string `json:"toolName"`
	ToolCallID string `json:"toolCallId"`
	IsError    bool   `json:"isError"`
	Error      json.RawMessage
	Args       struct{ Command, Path string }
	Assistant  struct{ Type string } `json:"assistantMessageEvent"`
	Item       struct {
		Type     string
		Command  string
		ExitCode *int   `json:"exit_code"`
		Output   string `json:"aggregated_output"`
	}
	Result struct {
		Content []struct{ Text string }
	}
	Message struct {
		ErrorMessage string
	}
}

func WorkerEvidence(ctx context.Context, root string, run store.Run, tail int, types []string) (WorkerPage, error) {
	filter := make(map[string]bool, len(types))
	for _, kind := range types {
		switch kind {
		case "error", "tool_error", "verification", "result", "stderr", "bash", "file_read", "file_edit", "message", "thinking", "turn":
			filter[kind] = true
		default:
			return WorkerPage{}, fmt.Errorf("unknown log event type %q", kind)
		}
	}
	tail = min(maxLimit, max(1, tail))
	var selected [3][]string
	toolChecks := make(map[string]string)
	omitted := false
	err := scan(root, run.LogPath, func(line []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		var entry struct {
			Type   string
			Detail json.RawMessage
		}
		if json.Unmarshal(line, &entry) != nil {
			return true
		}
		evidence, important := summarizeWorkerEntry(entry.Type, entry.Detail, toolChecks, filter[entry.Type])
		matches := len(filter) == 0 || filter[entry.Type] || filter[evidence.Type] ||
			(evidence.Verification && filter["verification"])
		if evidence.Message == "" || !matches {
			omitted = true
			return true
		}
		if len(evidence.Message) > 768 {
			evidence.Message = utf8Prefix(evidence.Message, 765) + "…"
			omitted = true
		}
		evidence.Message = strings.Join(strings.Fields(evidence.Message), " ")
		data, _ := json.Marshal(evidence)
		band := 2
		if important {
			band = 1
			if evidence.Type == "error" || evidence.Type == "tool_error" {
				band = 0
			}
		}
		if len(selected[band]) == tail {
			copy(selected[band], selected[band][1:])
			selected[band] = selected[band][:tail-1]
			omitted = true
		}
		selected[band] = append(selected[band], string(data))
		return true
	})
	if err != nil {
		return WorkerPage{}, err
	}
	if err := ctx.Err(); err != nil {
		return WorkerPage{}, err
	}
	var page WorkerPage
	remaining := workerLogSpace
	for _, band := range selected {
		for i := len(band) - 1; i >= 0; i-- {
			size := len(band[i]) + 1
			if len(page.Lines) == tail || size > remaining {
				omitted = true
				continue
			}
			page.Lines = append(page.Lines, band[i])
			remaining -= size
		}
	}
	if omitted {
		page.Notice = "Some records or text were omitted. Use --raw --offset 0 for the original log in bounded chunks."
	}
	return page, nil
}

var verificationCommand = regexp.MustCompile(`(?i)\b(?:(?:npm|pnpm|yarn)\s+(?:--(?:prefix|dir)\s+\S+\s+)?(?:run\s+)?(?:test|build|lint|typecheck)|go\s+(?:test|build|vet)|pytest|vitest|tsc|eslint|cargo\s+(?:test|check|build))\b`)

func summarizeWorkerEntry(kind string, raw json.RawMessage, checks map[string]string, includeOrdinary bool) (logEvidence, bool) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return logEvidence{Type: kind, Message: text}, kind == "stderr" || kind == "result" || kind == "error" || kind == "tool_error" || kind == "verification"
	}
	var event nativeLog
	if json.Unmarshal(raw, &event) != nil {
		return logEvidence{}, false
	}
	if kind == "result" && (event.Status != "" || event.Summary != "") {
		return logEvidence{Type: "result", Message: strings.TrimSpace(event.Status + " " + event.Summary)}, true
	}
	if includeOrdinary && kind == "thinking" && (event.Assistant.Type == "thinking_start" || event.Type == "item.started") {
		return logEvidence{Type: "thinking", Message: "analysis started"}, false
	}
	if kind == "thinking" || event.Item.Type == "reasoning" || strings.HasSuffix(event.Type, "_delta") {
		return logEvidence{}, false
	}
	switch event.Type {
	case "message_update", "tool_execution_update", "item.updated", "turn_start", "turn_end", "message_start", "agent_start":
		return logEvidence{}, false
	case "tool_execution_start":
		if command := verificationCommand.FindString(event.Args.Command); event.ToolCallID != "" && command != "" {
			checks[event.ToolCallID] = command
		}
		if includeOrdinary {
			text := strings.TrimSpace(event.Tool + " " + event.Args.Path + event.Args.Command)
			return logEvidence{Type: kind, Message: text}, false
		}
		return logEvidence{}, false
	case "tool_execution_end":
		command := checks[event.ToolCallID]
		delete(checks, event.ToolCallID)
		if command == "" && !event.IsError {
			return logEvidence{}, false
		}
		text = event.Tool
		if command != "" {
			text = command
		}
		for _, block := range event.Result.Content {
			if block.Text != "" {
				text += " · " + block.Text
				break
			}
		}
		if event.IsError {
			return logEvidence{Type: "tool_error", Message: text, Verification: command != ""}, true
		}
		return logEvidence{Type: "verification", Message: text}, true
	case "item.completed":
		if event.Item.ExitCode != nil {
			text = fmt.Sprintf("exit %d · %s\n%s", *event.Item.ExitCode, event.Item.Command, event.Item.Output)
			if *event.Item.ExitCode != 0 {
				return logEvidence{Type: "tool_error", Message: text,
					Verification: verificationCommand.MatchString(event.Item.Command)}, true
			}
			if verificationCommand.MatchString(event.Item.Command) {
				return logEvidence{Type: "verification", Message: text}, true
			}
		}
	case "item.started":
		if includeOrdinary && event.Item.Command != "" {
			return logEvidence{Type: kind, Message: event.Item.Command}, false
		}
	case "error", "turn.failed", "message_end":
		if event.Message.ErrorMessage != "" {
			return logEvidence{Type: "error", Message: event.Message.ErrorMessage}, true
		}
		if len(event.Error) > 0 && string(event.Error) != "null" {
			return logEvidence{Type: "error", Message: string(event.Error)}, true
		}
	}
	if includeOrdinary && event.Type != "" {
		return logEvidence{Type: kind, Message: event.Type}, false
	}
	return logEvidence{}, false
}

func WorkerRawChunk(root string, run store.Run, offset int64) (string, string, error) {
	file, err := openWithin(root, run.LogPath)
	if err != nil {
		return "", "", err
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return "", "", err
	}
	data, err := io.ReadAll(io.LimitReader(file, workerLogSpace+1))
	if err != nil {
		return "", "", err
	}
	if len(data) <= workerLogSpace {
		if !utf8.Valid(data) {
			return "", "", errors.New("raw log offset must begin on a UTF-8 character")
		}
		return string(data), "", nil
	}
	chunk := utf8Prefix(string(data), workerLogSpace)
	if !utf8.ValidString(chunk) {
		return "", "", errors.New("raw log offset must begin on a UTF-8 character")
	}
	return chunk, fmt.Sprintf("Raw log continues at --raw --offset %d.", offset+int64(len(chunk))), nil
}

func utf8Prefix(s string, limit int) string {
	end := min(len(s), limit)
	for end < len(s) && end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
