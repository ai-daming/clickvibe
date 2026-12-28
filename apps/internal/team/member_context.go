package team

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const memberFallbackTurns = 12

type memberContext struct {
	model    string
	window   int64
	request  bool
	latest   json.RawMessage
	terminal json.RawMessage
}

func (c *memberContext) setModel(model string) {
	if model != "" && model != "<synthetic>" && model != c.model {
		if c.model != "" {
			c.window = 0
		}
		c.model = model
	}
}

func (c *memberContext) report(raw json.RawMessage) {
	c.request = true
	if in, _, _, _ := usageTokensOf(raw); in != nil {
		c.latest = raw
	}
}

func (c *memberContext) occupancy(cli string) (int64, bool) {
	raw := c.latest
	if !c.request {
		raw = c.terminal
	}
	in, _, cached, _ := usageTokensOf(raw)
	if in == nil || *in < 0 {
		return 0, false
	}
	// OpenAI's Codex input count already includes cached input. Claude
	// and Pi report uncached input and cache reads as separate quantities.
	if cli != nativeCLICodex && cached != nil {
		if *cached < 0 || *cached > math.MaxInt64-*in {
			return 0, false
		}
		return *in + *cached, true
	}
	return *in, true
}

func (c *memberContext) observe(cli string, line []byte, current bool) {
	type modelMetadata struct {
		ContextWindow int64 `json:"contextWindow"`
	}
	var event struct {
		Type     string `json:"type"`
		ModelID  string `json:"modelId"`
		Provider string `json:"provider"`
		Model    json.RawMessage
		modelMetadata
		Message struct {
			Role, Model, Provider string
			modelMetadata
			Usage json.RawMessage
		}
		Payload struct {
			Type, Model string
			Window      int64 `json:"model_context_window"`
			Usage       json.RawMessage
			Info        struct {
				Window int64           `json:"model_context_window"`
				Usage  json.RawMessage `json:"last_token_usage"`
			}
		}
		Usage      json.RawMessage
		ModelUsage map[string]modelMetadata
	}
	if json.Unmarshal(line, &event) != nil {
		return
	}
	setWindow := func(window int64) {
		if window > 0 {
			c.window = window
		}
	}
	switch cli {
	case nativeCLICodex:
		p := event.Payload
		switch {
		case event.Type == "turn_context":
			c.setModel(p.Model)
			setWindow(p.Window)
		case event.Type == "token_count" || event.Type == "event_msg" && p.Type == "token_count":
			setWindow(p.Window)
			setWindow(p.Info.Window)
			if current && len(p.Info.Usage) > 0 {
				c.report(p.Info.Usage)
			}
		case event.Type == "token_usage_record":
			c.setModel(p.Model)
			if current {
				c.report(p.Usage)
			}
		case current && event.Type == "turn.completed":
			c.terminal = event.Usage
		}
	case nativeCLIClaude:
		if event.Type == "assistant" && event.Message.Model != "<synthetic>" {
			c.setModel(event.Message.Model)
			if current {
				c.report(event.Message.Usage)
			}
		}
		if current && event.Type == "result" {
			c.terminal = event.Usage
			if m, ok := event.ModelUsage[c.model]; ok {
				setWindow(m.ContextWindow)
			} else if c.model == "" && len(event.ModelUsage) == 1 {
				for model, m := range event.ModelUsage {
					c.setModel(model)
					setWindow(m.ContextWindow)
				}
			}
		}
	case nativeCLIPi:
		switch {
		case event.Type == "model_change" && event.ModelID != "":
			c.setModel(event.Provider + "/" + event.ModelID)
			setWindow(event.ContextWindow)
			var model modelMetadata
			if json.Unmarshal(event.Model, &model) == nil {
				setWindow(model.ContextWindow)
			}
		case (event.Type == "message" || event.Type == "message_end") && event.Message.Role == "assistant":
			if event.Message.Model != "" {
				c.setModel(event.Message.Provider + "/" + event.Message.Model)
			}
			setWindow(event.Message.ContextWindow)
			if current {
				c.report(event.Message.Usage)
			}
		}
	}
}

type memberContextLaunch struct {
	file os.FileInfo
	at   time.Time
}

func (g *memberSession) beginContextLaunch() memberContextLaunch {
	file, _ := os.Stat(g.file)
	return memberContextLaunch{file: file, at: time.Now()}
}

func (g *memberSession) readContext(launch memberContextLaunch) memberContext {
	var c memberContext
	_ = scanMemberJSONL(g.file, func(line []byte, offset int64, file os.FileInfo) bool {
		current := launch.file == nil || !strings.HasSuffix(g.file, ".zst") &&
			os.SameFile(launch.file, file) && offset >= launch.file.Size()
		if !current && (strings.HasSuffix(g.file, ".zst") || !os.SameFile(launch.file, file) || file.Size() < launch.file.Size()) {
			// Rewritten or compressed files have no reliable byte boundary.
			var row struct{ Timestamp time.Time }
			current = json.Unmarshal(line, &row) == nil && !row.Timestamp.Before(launch.at)
		}
		c.observe(g.cli, line, current)
		return true
	})
	return c
}

var datedMemberModel = regexp.MustCompile(`-(?:\d{8}|\d{4}-\d{2}-\d{2})$`)

// Standard provider limits. Native metadata takes precedence because account,
// CLI, and model configuration can change the effective window.
func knownMemberWindow(model string) int64 {
	switch datedMemberModel.ReplaceAllString(path.Base(strings.ToLower(model)), "") {
	case "claude-haiku-4-5", "claude-sonnet-4-5", "claude-sonnet-4", "claude-opus-4", "claude-opus-4-1", "claude-opus-4-5":
		return 200_000
	case "claude-sonnet-4-6", "claude-opus-4-6":
		return 1_000_000
	case "gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-codex", "gpt-5.1", "gpt-5.1-codex", "gpt-5.1-codex-max", "gpt-5.2", "gpt-5.2-codex", "gpt-5.3-codex":
		return 400_000
	case "gpt-5.4":
		return 1_050_000
	case "gemini-2.5-pro", "gemini-2.5-flash", "gemini-2.5-flash-lite", "gemini-3-pro-preview", "gemini-3-flash-preview", "gemini-3.1-pro-preview":
		return 1_048_576
	default:
		return 0
	}
}

func (g *memberSession) observeRotation(c, stream memberContext, argv []string, input, output, rotateBytes int) {
	g.contextBytes += int64(input) + int64(output)
	g.contextTurns++
	model := c.model
	if model == "" {
		model = stream.model
		if model == "" {
			_, model = modelPartsOf(argv)
		}
	}
	window := c.window
	if stream.window > 0 && (c.model == "" || stream.model == c.model) {
		window = stream.window
	}
	if window == 0 {
		window = knownMemberWindow(model)
	}
	tokens, ok := c.occupancy(g.cli)
	if !ok && (!c.request || stream.request) {
		tokens, ok = stream.occupancy(g.cli)
	}
	switch {
	case ok && window > 0:
		// ceil(3*window/5), without overflowing on reported token values.
		if tokens >= window/5*3+(window%5*3+4)/5 {
			g.pendingRotate = fmt.Sprintf("context reached the 60%% soft threshold (%d/%d tokens)", tokens, window)
		}
	case rotateBytes > 0 && g.contextBytes >= int64(rotateBytes):
		g.pendingRotate = fmt.Sprintf("context fallback reached %d bytes without token/window data", rotateBytes)
	case g.contextTurns >= memberFallbackTurns:
		g.pendingRotate = fmt.Sprintf("context fallback reached %d turns without token/window data", memberFallbackTurns)
	}
}
