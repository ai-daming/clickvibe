package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

func executable(backend string) string {
	if backend == "acp" {
		if bridge := os.Getenv("CLICKVIBE_ACP_BRIDGE"); bridge != "" {
			return bridge
		}
	}
	return backend
}

func buildArgv(backend string, req AgentRequest) ([]string, error) {
	var args []string
	model := req.Role.Model
	if model == "default" {
		model = ""
	}
	switch backend {
	case "pi":
		args = []string{"-p", "--mode", "json", "--no-extensions", "--no-mcp", "--no-skills"}
		if req.ReadOnly {
			args = append(args, "--tools", "read,grep,find,ls")
		}
		if model != "" {
			args = append(args, "--model", model)
		}
	case "claude":
		args = []string{"-p", "--output-format", "stream-json", "--verbose"}
		if req.Resume {
			args = append(args, "--resume", req.SessionID)
		} else {
			args = append(args, "--session-id", req.SessionID)
		}
		if req.ReadOnly {
			args = append(args, "--permission-mode", "plan", "--tools", "Read,Grep,Glob")
		}
		if model != "" {
			args = append(args, "--model", model)
		}
	case "codex":
		sandbox := "workspace-write"
		if req.ReadOnly {
			sandbox = "read-only"
		}
		args = []string{"-s", sandbox, "-a", "never", "exec"}
		if req.Resume {
			args = append(args, "resume")
		}
		args = append(args, "--json")
		if model != "" {
			args = append(args, "-m", model)
		}
		args = append(args, "--")
		if req.Resume {
			args = append(args, req.SessionID)
		}
		args = append(args, "-")
	case "acp":
		// The CLI bridge takes the prompt from stdin and returns Pi-compatible
		// events or ACP session/update messages on stdout.
		args = []string{"--session", req.SessionID}
		if req.ReadOnly {
			args = append(args, "--read-only")
		}
		if req.Resume {
			args = append(args, "--resume")
		}
		if model != "" {
			args = append(args, "--model", model)
		}
	default:
		return nil, fmt.Errorf("unsupported agent backend %q", backend)
	}
	return append([]string{executable(backend)}, args...), nil
}

type parseState struct {
	backend    string
	sessionID  string
	text       string
	acpText    strings.Builder
	usage      Usage
	plain      strings.Builder
	jsonOutput bool
	lastUpdate time.Time
}

type content struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type eventUsage struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	InputTokens int `json:"input_tokens"`
	OutTokens   int `json:"output_tokens"`
}

type cliEvent struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	ThreadID  string `json:"thread_id"`
	SessionID string `json:"session_id"`
	ToolName  string `json:"toolName"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
	Method    string `json:"method"`
	Item      struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"item"`
	Usage   eventUsage `json:"usage"`
	Message struct {
		Role       string     `json:"role"`
		StopReason string     `json:"stopReason"`
		Content    []content  `json:"content"`
		Usage      eventUsage `json:"usage"`
	} `json:"message"`
	Params struct {
		Update struct {
			SessionUpdate string  `json:"sessionUpdate"`
			Content       content `json:"content"`
		} `json:"update"`
	} `json:"params"`
}

func (s *parseState) ingest(line []byte, hooks Hooks) error {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil
	}
	var ev cliEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		if s.plain.Len()+len(line) < 65536 {
			s.plain.Write(line)
			s.plain.WriteByte('\n')
		}
		return nil
	}
	s.jsonOutput = true
	switch {
	case ev.Type == "message_end" && ev.Message.Role == "assistant":
		switch ev.Message.StopReason {
		case "error", "aborted":
			return fmt.Errorf("agent stopped with an unsuccessful message")
		}
		for _, part := range ev.Message.Content {
			if part.Type == "text" && part.Text != "" {
				s.text = part.Text
			}
		}
		s.usage.In += ev.Message.Usage.Input
		s.usage.Out += ev.Message.Usage.Output
	case ev.Type == "assistant":
		for _, part := range ev.Message.Content {
			if part.Type == "text" && part.Text != "" {
				s.text = part.Text
			}
		}
	case ev.Type == "result":
		if ev.IsError {
			return fmt.Errorf("agent reported an unsuccessful result")
		}
		if ev.Result != "" {
			s.text = ev.Result
		}
		s.usage = Usage{ev.Usage.InputTokens, ev.Usage.OutTokens}
	case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
		s.text = ev.Item.Text
	case ev.Type == "turn.completed":
		s.usage = Usage{ev.Usage.InputTokens, ev.Usage.OutTokens}
	case ev.Type == "turn.failed" || ev.Type == "error":
		return fmt.Errorf("agent execution failed")
	case ev.Type == "thread.started" && ev.ThreadID != "":
		s.sessionID = ev.ThreadID
	case ev.Method == "session/update" && ev.Params.Update.SessionUpdate == "agent_message_chunk":
		if s.acpText.Len()+len(ev.Params.Update.Content.Text) > maxLineBytes {
			return fmt.Errorf("agent result exceeds size limit")
		}
		s.acpText.WriteString(ev.Params.Update.Content.Text)
	}
	return s.progress(ev, hooks)
}

func (s *parseState) progress(ev cliEvent, hooks Hooks) error {
	if hooks.Progress == nil || ev.Type == "" {
		return nil
	}
	switch ev.Type {
	case "message_update", "tool_execution_update":
		if time.Since(s.lastUpdate) < 200*time.Millisecond {
			return nil
		}
	}
	s.lastUpdate = time.Now()
	// Preserve lifecycle evidence without sending raw prompt, reasoning, shell
	// output, or tool inputs across the public control interface.
	progress, err := json.Marshal(struct {
		Type     string `json:"type"`
		Tool     string `json:"tool,omitempty"`
		ItemType string `json:"item_type,omitempty"`
	}{ev.Type, ev.ToolName, ev.Item.Type})
	if err != nil {
		return err
	}
	return hooks.Progress(progress)
}

func (s *parseState) result() (Result, error) {
	text := s.text
	if text == "" && s.acpText.Len() > 0 {
		text = s.acpText.String()
	}
	if text == "" && !s.jsonOutput {
		text = strings.TrimSpace(s.plain.String())
	}
	if text == "" {
		return Result{}, fmt.Errorf("agent did not return a final result")
	}
	return Result{Text: text, Usage: s.usage, SessionID: s.sessionID}, nil
}
