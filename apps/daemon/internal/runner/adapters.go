package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

func executable(backend string) string {
	if backend == "acp" {
		if bridge := os.Getenv("CLICKVIBE_ACP_BRIDGE"); bridge != "" {
			return bridge
		}
	}
	return backend
}

type parseState struct {
	backend           string
	workDir           string
	sessionID         string
	reportedSessionID string
	expectedSessionID string
	text              string
	acpText           strings.Builder
	usage             Usage
	plain             strings.Builder
	jsonOutput        bool
	lastUpdate        time.Time
	lastError         string
}

type content struct {
	Type  string          `json:"type"`
	Text  string          `json:"text"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type eventUsage struct {
	Input       int `json:"input"`
	Output      int `json:"output"`
	InputTokens int `json:"input_tokens"`
	OutTokens   int `json:"output_tokens"`
}

type eventMessage struct {
	Role         string          `json:"role"`
	Provider     json.RawMessage `json:"provider"`
	Model        json.RawMessage `json:"model"`
	StopReason   string          `json:"stopReason"`
	ErrorMessage string          `json:"errorMessage"`
	Content      []content       `json:"content"`
	Usage        eventUsage      `json:"usage"`
	Text         string          `json:"-"`
}

func (m *eventMessage) UnmarshalJSON(data []byte) error {
	if len(data) > 0 && data[0] == '"' {
		return json.Unmarshal(data, &m.Text)
	}
	type fields eventMessage
	return json.Unmarshal(data, (*fields)(m))
}

type cliEvent struct {
	Type                  string `json:"type"`
	ID                    string `json:"id"`
	Subtype               string `json:"subtype"`
	ThreadID              string `json:"thread_id"`
	SessionID             string `json:"session_id"`
	ToolName              string `json:"toolName"`
	AssistantMessageEvent struct {
		Type string `json:"type"`
	} `json:"assistantMessageEvent"`
	Args struct {
		Path    string `json:"path"`
		Command string `json:"command"`
	} `json:"args"`
	Result  string `json:"result"`
	IsError bool   `json:"is_error"`
	Method  string `json:"method"`
	Item    struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Command string `json:"command"`
		Changes []struct {
			Path string `json:"path"`
		} `json:"changes"`
	} `json:"item"`
	ContentBlock struct {
		Type  string          `json:"type"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	} `json:"content_block"`
	Usage   eventUsage      `json:"usage"`
	Message eventMessage    `json:"message"`
	Error   json.RawMessage `json:"error"`
	Params  struct {
		Update struct {
			SessionUpdate string  `json:"sessionUpdate"`
			Content       content `json:"content"`
			ToolCall      struct {
				Kind  string `json:"kind"`
				Title string `json:"title"`
			} `json:"toolCall"`
		} `json:"update"`
	} `json:"params"`
}

func terminalErrorMessage(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var errorObject struct {
		Message string          `json:"message"`
		Code    json.RawMessage `json:"code"`
	}
	if json.Unmarshal(raw, &errorObject) == nil {
		if errorObject.Message != "" {
			return errorObject.Message
		}
		if json.Unmarshal(errorObject.Code, &text) == nil {
			return text
		}
		if len(errorObject.Code) > 0 && errorObject.Code[0] >= '0' && errorObject.Code[0] <= '9' {
			return "error code " + string(errorObject.Code)
		}
	}
	return ""
}

var (
	agentErrorURL       = regexp.MustCompile(`https?://[^\s"'<>]+`)
	redactedUserinfoURL = regexp.MustCompile(`(?i)(https?|socks5h?)://\[REDACTED\]@`)
	// A quoted value is consumed whole, so a synthetic credential with
	// spaces survives the fold; the bare form keeps the original character
	// class. A cookie jar runs to its deterministic value boundary — the
	// next separator or the end of the line, with no length cap — so no
	// prefix residue survives any synthetic length. On the actor failure
	// path the shared github.RedactDiagnostic runs first and keeps normal
	// URLs intact; this sweep then covers the quoted-space and cookie
	// forms it may not.
	agentErrorSecret = regexp.MustCompile(`(?i)(?:(?:set-)?cookie["']?\s*[:=]\s*(?:"[^"]*"|'[^']*'|[^;\n]*)|(?:authorization)["']?\s*[:=]\s*(?:bearer\s+|basic\s+)?(?:"[^"]*"|'[^']*'|[^\s,"';]+)|bearer\s+(?:"[^"]*"|'[^']*'|[^\s,"';]+)|(?:api[_ -]?key|(?:access[_ -]?)?token|password|secret)["']?\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s,"';]+)|\b(?:sk-|gh[pousr]_|github_pat_)[A-Za-z0-9_-]{12,}\b`)
)

// Keep an actionable diagnostic in the group notice, with full event data
// still available in the run log.
func (s *parseState) executionError(detail string) error {
	// Redact credentials fully, project proven actor-local paths, and only
	// then fold and clip, so a long root cannot push the trailing cause out
	// of the notice and no rewrite can hide a value from an earlier pass.
	detail = finalizeExecutionDetail(projectExecutionPaths(redactExecutionDetail(detail), s.workDir))
	if detail == "" {
		return fmt.Errorf("%s agent execution failed", s.backend)
	}
	return fmt.Errorf("%s agent: %s", s.backend, detail)
}

// summarizeExecutionError keeps the root-less shape for diagnostics that
// do not belong to an actor turn: no path projection; URLs reduce to their
// origin as before, and credentials are folded, quoted-value and cookie
// aware, over the display budget.
func summarizeExecutionError(detail string) string {
	detail = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
	detail = agentErrorURL.ReplaceAllStringFunc(detail, func(raw string) string {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			return u.Scheme + "://" + u.Hostname()
		}
		return "[URL]"
	})
	return finalizeExecutionDetail(agentErrorSecret.ReplaceAllString(detail, "[凭据已省略]"))
}

// redactExecutionDetail is the actor failure path: the shared full
// credential protection runs first on the raw text — userinfo, query
// tokens, quoted and multi-line values, PEM blocks — so normal URLs keep
// their path and query; one local sweep then covers quoted-space and
// cookie forms the shared vocabulary may not, bounded by deterministic
// value boundaries; only after every value is withheld does the control
// fold collapse the line, so no rewrite can hide a value from an earlier
// pass. The GitHub public text policy is a separate, untouched envelope.
func redactExecutionDetail(detail string) string {
	detail = github.RedactDiagnostic(detail)
	// A userinfo credential reduced to the shared marker would leave the
	// URL unparsable for later passes; strip only the marker token so the
	// normal scheme, host, path and query keep their display.
	detail = redactedUserinfoURL.ReplaceAllString(detail, "$1://")
	detail = agentErrorSecret.ReplaceAllString(detail, "[凭据已省略]")
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, detail)
}

func projectExecutionPaths(detail, workDir string) string {
	if workDir == "" {
		return detail
	}
	return runlog.ProjectDiagnosticPaths(workDir, detail)
}

func finalizeExecutionDetail(detail string) string {
	detail = strings.Join(strings.Fields(detail), " ")
	if runes := []rune(detail); len(runes) > 360 {
		detail = string(runes[:360]) + "…"
	}
	return detail
}

// classify maps a native event to the normalized NDJSON trace type.
func classify(backend string, ev cliEvent) string {
	switch backend {
	case "pi":
		if ev.Type == "message_update" && ev.AssistantMessageEvent.Type == "thinking_start" {
			return "thinking"
		}
		if strings.HasPrefix(ev.Type, "tool_execution") {
			return piToolClass(ev.ToolName)
		}
	case "codex":
		if strings.HasPrefix(ev.Type, "item.") {
			switch ev.Item.Type {
			case "command_execution":
				return "bash"
			case "file_change":
				return "file_edit"
			case "agent_message":
				return "message"
			case "reasoning":
				if ev.Type == "item.started" {
					return "thinking"
				}
			}
			return "turn"
		}
		if ev.Type == "turn.completed" {
			return "result"
		}
	case "claude":
		if ev.Type == "content_block_start" && (ev.ContentBlock.Type == "thinking" || ev.ContentBlock.Type == "redacted_thinking") {
			return "thinking"
		}
		if ev.Type == "content_block_start" && ev.ContentBlock.Type == "tool_use" {
			return claudeToolClass(ev.ContentBlock.Name)
		}
		if ev.Type == "assistant" {
			for _, part := range ev.Message.Content {
				if part.Type == "tool_use" {
					return claudeToolClass(part.Name)
				}
			}
		}
		if ev.Type == "result" {
			return "result"
		}
	}
	if ev.Method == "session/update" {
		switch ev.Params.Update.ToolCall.Kind {
		case "read":
			return "file_read"
		case "edit":
			return "file_edit"
		case "execute":
			return "bash"
		}
		return "turn"
	}
	switch {
	case ev.Type == "message_end" || ev.Type == "assistant" || ev.Type == "message_update":
		return "message"
	case ev.Type == "result":
		return "result"
	}
	return "turn"
}

func piToolClass(name string) string {
	switch strings.ToLower(name) {
	case "read", "grep", "find", "ls":
		return "file_read"
	case "edit", "write":
		return "file_edit"
	case "bash":
		return "bash"
	}
	return "turn"
}

func claudeToolClass(name string) string {
	switch strings.ToLower(name) {
	case "read", "grep", "glob":
		return "file_read"
	case "edit", "write", "notebookedit":
		return "file_edit"
	case "bash":
		return "bash"
	}
	return "turn"
}

func (s *parseState) ingest(original []byte, hooks Hooks) error {
	line := bytes.TrimSpace(original)
	if len(line) == 0 {
		return nil
	}
	var ev cliEvent
	if err := json.Unmarshal(line, &ev); err != nil {
		if hooks.Trace != nil {
			if err := hooks.Trace(runlog.Entry{Type: "turn", Detail: string(original)}); err != nil {
				return err
			}
		}
		if s.plain.Len()+len(line) < 65536 {
			s.plain.Write(line)
			s.plain.WriteByte('\n')
		}
		return nil
	}
	s.jsonOutput = true
	consumeErr := s.consume(ev, hooks)
	if hooks.Trace != nil {
		kind := classify(s.backend, ev)
		action := ev.Type
		switch kind {
		case "file_read", "file_edit":
			file := ev.Args.Path
			if file == "" && len(ev.Item.Changes) > 0 {
				file = ev.Item.Changes[0].Path
			}
			if file = s.activityPath(file); file != "" {
				action = kind + " " + file
			}
		case "bash":
			command := ev.Args.Command
			if command == "" {
				command = ev.Item.Command
			}
			if command != "" {
				action = "bash " + command
			}
		}
		if err := hooks.Trace(runlog.Entry{
			Type: kind, Action: action, WorkDir: s.workDir,
			Detail:   json.RawMessage(bytes.Clone(original)),
			TokensIn: s.usage.In, TokensOut: s.usage.Out,
		}); err != nil {
			return err
		}
	}
	if consumeErr != nil {
		return consumeErr
	}
	return s.progress(ev, hooks)
}

func (s *parseState) activityPath(file string) string {
	if file == "" {
		return ""
	}
	if filepath.IsAbs(file) && s.workDir != "" {
		// Shared local projection of a proven actor-local absolute path.
		if relative := runlog.WorktreeRelative(s.workDir, file); relative != "" {
			file = relative
		}
	}
	if !filepath.IsLocal(file) {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(file))
}

func (s *parseState) consume(ev cliEvent, hooks Hooks) error {
	switch {
	case ev.Type == "thread.started" && s.backend == "codex":
		return s.acceptSession(ev.ThreadID, hooks)
	case ev.Type == "session" && s.backend == "pi":
		return s.acceptSession(ev.ID, hooks)
	case ev.Type == "system" && ev.Subtype == "init" && s.backend == "claude":
		return s.acceptSession(ev.SessionID, hooks)
	case ev.Type == "message_end" && ev.Message.Role == "assistant":
		s.usage.In += ev.Message.Usage.Input
		s.usage.Out += ev.Message.Usage.Output
		switch ev.Message.StopReason {
		case "error", "aborted":
			detail := ev.Message.ErrorMessage
			if detail == "" {
				detail = ev.Message.StopReason
			}
			return s.executionError(detail)
		}
		for _, part := range ev.Message.Content {
			if part.Type == "text" && part.Text != "" {
				s.text = part.Text
			}
		}
	case ev.Type == "assistant":
		for _, part := range ev.Message.Content {
			if part.Type == "text" && part.Text != "" {
				s.text = part.Text
			}
		}
	case ev.Type == "result":
		s.usage = Usage{ev.Usage.InputTokens, ev.Usage.OutTokens}
		if ev.IsError {
			return s.executionError(ev.Result)
		}
		if ev.Result != "" {
			s.text = ev.Result
		}
	case ev.Type == "item.completed" && ev.Item.Type == "agent_message":
		s.text = ev.Item.Text
	case ev.Type == "turn.completed":
		s.lastError = ""
		s.usage.In += ev.Usage.InputTokens
		s.usage.Out += ev.Usage.OutTokens
	case ev.Type == "turn.failed":
		detail := terminalErrorMessage(ev.Error)
		if detail == "" {
			detail = s.lastError
		}
		s.lastError = ""
		return s.executionError(detail)
	case ev.Type == "error":
		detail := ev.Message.Text
		if detail == "" {
			detail = terminalErrorMessage(ev.Error)
		}
		if s.backend == "codex" {
			// Codex also emits this event during reconnect. A completed
			// turn clears it, and a failed turn supplies the final reason.
			if detail != "" {
				s.lastError = detail
			}
			return nil
		}
		return s.executionError(detail)
	case ev.Method == "session/update" && ev.Params.Update.SessionUpdate == "agent_message_chunk":
		if s.acpText.Len()+len(ev.Params.Update.Content.Text) > maxACPTextBytes {
			return fmt.Errorf("agent result exceeds size limit")
		}
		s.acpText.WriteString(ev.Params.Update.Content.Text)
	}
	return nil
}

func (s *parseState) acceptSession(id string, hooks Hooks) error {
	if id == "" || id == s.reportedSessionID {
		return nil
	}
	if s.reportedSessionID != "" || s.expectedSessionID != "" && s.expectedSessionID != id {
		return fmt.Errorf("agent switched its session identity")
	}
	s.sessionID, s.reportedSessionID = id, id
	if hooks.Session != nil {
		return hooks.Session(id)
	}
	return nil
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
	// output, or tool inputs across the public control interface. Full native
	// payloads go exclusively to Hooks.Trace.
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
	if s.lastError != "" {
		return Result{}, s.executionError(s.lastError)
	}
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
