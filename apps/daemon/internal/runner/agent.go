// Package runner adapts coding-agent CLIs and manages isolated Git worktrees.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
)

var workerContextEnv = map[string]bool{
	"CLICKVIBE_TASK_ID":         true,
	"CLICKVIBE_WORKTREE":        true,
	"CLICKVIBE_REPO":            true,
	"CLICKVIBE_WORKER_ROOT":     true,
	"CLICKVIBE_WORKER_ENDPOINT": true,
	"CLICKVIBE_WORKER_SOCKET":   true,
	"CLICKVIBE_WORKER_CONTEXT":  true,
}

type AgentRequest struct {
	Role       config.Role
	WorkDir    string
	Prompt     string
	SessionID  string
	SessionDir string
	Resume     bool
	ReadOnly   bool
	// Env supplies daemon-owned overrides such as the active worker context.
	Env map[string]string

	// Set by the driver after preparing directories for a fresh launch.
	managed managedPaths
}

type Usage struct{ In, Out int }

type Result struct {
	Text      string
	Usage     Usage
	SessionID string
	Model     string
}

type Hooks struct {
	Started func(pid int, marker string) error
	Session func(string) error
	// Model receives the first actual model observed during the turn.
	Model    func(sessionID, model string) error
	Progress func(json.RawMessage) error
	// Trace receives normalized run-log entries (NDJSON types: turn,
	// file_read, file_edit, bash, message, result, stderr). Native events are
	// preserved verbatim as Detail. Errors returned by Trace abort the run
	// promptly. Trace is never funneled into the sanitized Progress path.
	Trace func(runlog.Entry) error
}

type AgentRunner interface {
	Run(context.Context, AgentRequest, Hooks) (Result, error)
}

const (
	// maxAgentLineBytes bounds one stdout or stderr line's payload.
	maxAgentLineBytes = 32 << 20
	// maxACPTextBytes bounds accumulated ACP agent result text.
	maxACPTextBytes = 1 << 20
	killGrace       = 5 * time.Second
)

// blockedChildEnv lists credential-bearing variables that are never handed to
// a child agent process, neither inherited nor set via AgentRequest.Env.
var blockedChildEnv = map[string]bool{
	"CLICKVIBE_DAEMON_TOKEN":  true,
	"GH_TOKEN":                true,
	"GITHUB_TOKEN":            true,
	"GH_CONFIG_DIR":           true,
	"GH_ENTERPRISE_TOKEN":     true,
	"GITHUB_ENTERPRISE_TOKEN": true,
}

func Available() map[string]bool {
	backends := map[string]bool{}
	for _, name := range []string{"pi", "codex", "claude", "acp"} {
		_, err := exec.LookPath(executable(name))
		backends[name] = err == nil
	}
	return backends
}

type CLI struct {
	PiTurns             *PiTurns
	PiInferenceRetry    bool
	ControlTokenEnv     string
	Proxy               config.Proxy
	BrowserQAExecutable string
	StateDir            string
}

func (cli CLI) Run(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
	return cli.RunSession(ctx, req, hooks)
}

// childEnv never inherits task-scoped state from another Lead.
func (cli CLI) childEnv(req AgentRequest) ([]string, error) {
	parent := os.Environ()
	env := make([]string, 0, len(parent)+len(req.Env))
	for _, entry := range parent {
		key, _, _ := strings.Cut(entry, "=")
		_, overridden := req.Env[key]
		if !overridden && !req.managed.ownsEnv(key) && !blockedChildEnv[key] && key != cli.ControlTokenEnv && !strings.HasPrefix(key, "CLICKVIBE_") {
			env = append(env, entry)
		}
	}
	for key, value := range req.Env {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("invalid child env key")
		}
		if req.managed.ownsEnv(key) {
			continue
		}
		if blockedChildEnv[key] || key == cli.ControlTokenEnv || strings.HasPrefix(key, "CLICKVIBE_") && !workerContextEnv[key] {
			return nil, fmt.Errorf("refusing protected child env override %q", key)
		}
		env = append(env, key+"="+value)
	}
	if req.managed.goCache != "" {
		env = append(env, "GOCACHE="+req.managed.goCache, "TMPDIR="+req.managed.tempDir)
	}
	if cli.BrowserQAExecutable != "" {
		env = append(env, "CLICKVIBE_BROWSER_QA="+cli.BrowserQAExecutable)
	}
	return cli.Proxy.ApplyEnv(env), nil
}

func (paths managedPaths) ownsEnv(key string) bool {
	return paths.goCache != "" && (key == "GOCACHE" || key == "TMPDIR")
}
