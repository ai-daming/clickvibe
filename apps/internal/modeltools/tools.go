// Package modeltools exposes per-turn native tools to Pi, Codex and Claude Code.
package modeltools

import (
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

//go:embed pi-tools.mjs
var extension []byte

type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"inputSchema"`
}

type Result struct {
	Content []map[string]string `json:"content"`
	IsError bool                `json:"isError,omitempty"`
}

func Reply(text string, err error) Result {
	if err != nil {
		text = protocol.Diagnostic(err.Error())
	}
	return Result{[]map[string]string{{"type": "text", "text": text}}, err != nil}
}

// ToolReport is one native-tool lifecycle notification from a CLI
// extension. Every field is the CLI-visible fact the extension observed:
// the tool name, its call id (the pairing key), the actual arguments and
// raw result, whether the CLI reported an error, timing when the CLI
// provided it, and any explicitly named capture gap. Absent facts stay
// absent; the observer never invents them.
type ToolReport struct {
	Stage           string          `json:"stage"`
	Tool            string          `json:"tool"`
	CallID          string          `json:"call_id"`
	ParentCallID    string          `json:"parent_call_id"`
	Source          string          `json:"source"`
	Args            json.RawMessage `json:"args"`
	Result          json.RawMessage `json:"result"`
	IsError         *bool           `json:"is_error"`
	DurationMS      *int64          `json:"duration_ms"`
	DurationSource  string          `json:"duration_source"`
	FullOutput      *string         `json:"full_output"`
	FullOutputError string          `json:"full_output_error"`
	Gaps            []string        `json:"gaps"`
}

type Handler struct {
	Command     func(command, stage, output string) bool
	Tool        func(report ToolReport) bool
	Definitions []Definition
	Call        func(id, name string, args json.RawMessage) Result
	// Steer and Confirm are the internal Pi steering entry (#737). They
	// are never registered as model tools and never listed: the extension
	// claims pending input at a turn boundary and confirms it only once
	// the message actually entered the model context. Steer returns
	// (id, body); an empty id means nothing pending. Confirm marks the
	// batch as seen; unknown or late ids are no-ops.
	Steer   func() (id, body string)
	Confirm func(id string)
}

type Endpoint struct {
	Args, Env []string
	ReadFile  string // Temporary config or extension owned by this endpoint until Close.
	URL       string
	Close     func()
}

// Start opens a private loopback endpoint for one CLI invocation.
func (s Handler) Start(dir string, argv []string) (*Endpoint, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	// The steering entry is live only for the actual Pi launch (#737): the
	// decision keys on this invocation's argv, not on the member's
	// configured identity, so failover between CLIs never mismatches. A
	// non-Pi endpoint answers the steering methods with -32601 and its
	// extension is never told steering exists. The shared command
	// recognition also accepts the Windows .exe/.cmd entry forms.
	if protocol.CommandName(argv) != "pi" {
		s.Steer, s.Confirm = nil, nil
	}

	path := "/mcp/" + rand.Text()
	url := "http://" + ln.Addr().String() + path
	args, env, file, cleanup, err := s.advertise(argv, dir, url)
	if err != nil {
		cleanup()
		ln.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.Handle(path, s)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: 15 * time.Second}
	go server.Serve(ln)

	return &Endpoint{Args: args, Env: env, ReadFile: file, URL: url, Close: func() { _ = server.Close(); _ = ln.Close(); cleanup() }}, nil
}

type rpcRequest struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Protocol  string          `json:"protocolVersion"`
		ID        string          `json:"id"`
		Command   string          `json:"command"`
		Output    string          `json:"output"`
		ToolReport
	} `json:"params"`
}

// Stateless Streamable HTTP MCP. JSON is confined to the transport.
func (s Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("Origin") != "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	var req rpcRequest
	// Native tool reports carry the CLI-visible args and raw result (plus a
	// captured full output when the CLI truncated its own result), so the
	// loopback body bound accommodates a large single report while remaining
	// bounded. It is never reachable outside the private loopback endpoint.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<20))
	if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || req.Version != "2.0" {
		http.Error(w, "invalid MCP request", 400)
		return
	}
	if len(req.ID) == 0 {
		pending := false
		switch req.Method {
		case "notifications/clickvibe/command":
			if s.Command != nil {
				pending = s.Command(req.Params.Command, req.Params.Stage, req.Params.Output)
			}
		case "notifications/clickvibe/tool":
			if s.Tool != nil {
				pending = s.Tool(req.Params.ToolReport)
			}
		}
		if pending {
			w.Header().Set("ClickVibe-Inbox", "pending")
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	res := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch req.Method {
	case "initialize":
		version := req.Params.Protocol
		if version == "" {
			version = "2025-03-26"
		}
		res["result"] = map[string]any{"protocolVersion": version, "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "clickvibe", "version": "1"}}
	case "ping":
		res["result"] = struct{}{}
	case "tools/list":
		res["result"] = map[string]any{"tools": s.Definitions}
	case "tools/call":
		res["result"] = s.Call(string(req.ID), req.Params.Name, req.Params.Arguments)
	case "clickvibe/steer/take":
		if s.Steer == nil {
			res["error"] = map[string]any{"code": -32601, "message": "Unknown MCP method"}
			break
		}
		id, body := s.Steer()
		res["result"] = map[string]any{"id": id, "body": body}
	case "clickvibe/steer/confirm":
		if s.Confirm == nil {
			res["error"] = map[string]any{"code": -32601, "message": "Unknown MCP method"}
			break
		}
		s.Confirm(req.Params.ID)
		res["result"] = struct{}{}
	default:
		res["error"] = map[string]any{"code": -32601, "message": "Unknown MCP method"}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}

// advertise configures native tools for the CLI. Wrapper CLIs may use the
// same ephemeral MCP transport through the two environment variables.
func (s Handler) advertise(argv []string, dir, url string) ([]string, []string, string, func(), error) {
	var path string
	cleanup := func() {}
	if len(argv) == 0 {
		return nil, nil, "", cleanup, fmt.Errorf("missing model command")
	}
	args := append([]string(nil), argv...)
	raw, e := json.Marshal(s.Definitions)
	if e != nil {
		return nil, nil, "", cleanup, e
	}
	env := []string{"CLICKVIBE_MCP=" + url, "CLICKVIBE_TOOLS=" + string(raw)}
	// The per-CLI injection keys on the same shared recognition as the
	// steering gate: exact basename elsewhere, Windows entry forms on
	// Windows, so every CLI actually launched gets its tool transport.
	switch protocol.CommandName(args) {
	case "claude":
		for _, d := range s.Definitions {
			if !protocol.ValidToolName(d.Name) {
				return nil, nil, "", cleanup, fmt.Errorf("invalid tool name %q", d.Name)
			}
		}
		f, e := os.CreateTemp(dir, "clickvibe-*.json")
		if e != nil {
			return nil, nil, "", cleanup, e
		}
		path = f.Name()
		cleanup = func() { os.Remove(path) }
		if e = json.NewEncoder(f).Encode(map[string]any{"mcpServers": map[string]any{"clickvibe": map[string]string{"type": "http", "url": url}}}); e != nil {
			f.Close()
			return nil, nil, "", cleanup, e
		}
		if e = f.Close(); e != nil {
			return nil, nil, "", cleanup, e
		}
		prefix := []string{args[0], "--mcp-config", path}
		if len(s.Definitions) > 0 {
			prefix = append(prefix, "--allowedTools")
			for _, d := range s.Definitions {
				prefix = append(prefix, "mcp__clickvibe__"+d.Name)
			}
		}
		prefix = append(prefix, "--strict-mcp-config")
		args, env = append(prefix, args[1:]...), nil
	case "codex":
		prefix := []string{args[0], "-c", fmt.Sprintf("mcp_servers.clickvibe.url=%q", url), "-c", "mcp_servers.clickvibe.required=true"}
		// Only this role's ephemeral ClickVibe tools are usable without
		// an interactive prompt. Keep the configured sandbox and other tools intact.
		for _, d := range s.Definitions {
			prefix = append(prefix, "-c", fmt.Sprintf("mcp_servers.clickvibe.tools.%s.approval_mode=%q", d.Name, "approve"))
		}
		args = append(prefix, args[1:]...)
		env = nil
	case "pi":
		f, e := os.CreateTemp(dir, "clickvibe-*.mjs")
		if e != nil {
			return nil, nil, "", cleanup, e
		}
		path = f.Name()
		cleanup = func() { _ = os.Remove(path) }
		_, e = f.Write(extension)
		if closeErr := f.Close(); e == nil {
			e = closeErr
		}
		if e != nil {
			return nil, nil, "", cleanup, e
		}
		var names []string
		for _, tool := range s.Definitions {
			names = append(names, tool.Name)
		}
		for i := 1; i < len(args); i++ {
			switch {
			case (args[i] == "--tools" || args[i] == "-t") && i+1 < len(args):
				args[i+1] += "," + strings.Join(names, ",")
			case strings.HasPrefix(args[i], "--tools="):
				args[i] += "," + strings.Join(names, ",")
			}
		}
		args = append([]string{args[0], "-e", path}, args[1:]...)
		if s.Steer != nil {
			env = append(env, "CLICKVIBE_STEER=1")
		}
	}
	return args, env, path, cleanup, nil
}
