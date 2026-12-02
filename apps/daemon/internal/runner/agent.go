// Package runner adapts coding-agent CLIs and manages isolated Git worktrees.
package runner

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/runlog"
	"github.com/google/uuid"
)

var workerContextEnv = map[string]bool{
	"CLICKVIBE_TASK_ID":         true,
	"CLICKVIBE_PARENT_RUN_ID":   true,
	"CLICKVIBE_WORKTREE":        true,
	"CLICKVIBE_REPO":            true,
	"CLICKVIBE_WORKER_ROOT":     true,
	"CLICKVIBE_WORKER_ENDPOINT": true,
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
}

type Usage struct{ In, Out int }

type Result struct {
	Text      string
	Usage     Usage
	SessionID string
}

type Hooks struct {
	Started  func(pid int, marker string) error
	Session  func(string) error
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
	maxOutputLines = 20000
	maxLineBytes   = 1 << 20
	killGrace      = 5 * time.Second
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
	ControlTokenEnv string
}

func (cli CLI) Run(ctx context.Context, req AgentRequest, hooks Hooks) (Result, error) {
	backend := req.Role.Backend
	if backend == "pi" || backend == "claude" || backend == "acp" {
		if req.SessionID == "" {
			req.SessionID = uuid.NewString()
		}
	}
	argv, err := buildArgv(backend, req)
	if err != nil {
		return Result{}, err
	}
	var stdin string
	if backend == "pi" {
		if req.Resume {
			path, err := piSession(req.SessionDir, req.SessionID, req.WorkDir)
			if err != nil {
				return Result{}, err
			}
			argv = append(argv, "--session", path)
		} else if req.ReadOnly {
			argv = append(argv, "--no-session")
		} else {
			if req.SessionDir == "" {
				return Result{}, fmt.Errorf("pi requires a session directory")
			}
			if err := os.MkdirAll(req.SessionDir, 0700); err != nil {
				return Result{}, err
			}
			argv = append(argv, "--session-id", req.SessionID, "--session-dir", req.SessionDir)
		}
		promptDir, err := os.MkdirTemp("", "clickvibe-agent-")
		if err != nil {
			return Result{}, err
		}
		defer os.RemoveAll(promptDir)
		path := filepath.Join(promptDir, "prompt.md")
		if err := os.WriteFile(path, []byte(req.Prompt), 0600); err != nil {
			return Result{}, err
		}
		argv = append(argv, "--", "@"+path)
	} else {
		stdin = req.Prompt
	}
	env, err := cli.childEnv(req)
	if err != nil {
		return Result{}, err
	}
	st := &parseState{backend: backend, sessionID: req.SessionID}
	if req.Resume {
		st.expectedSessionID = req.SessionID
	}
	onLine := func(line []byte) error {
		return st.ingest(line, hooks)
	}
	var stderrFailure string
	onStderr := func(line []byte) error {
		if utf8.Valid(line) {
			text := strings.TrimSpace(string(line))
			lower := strings.ToLower(text)
			if strings.Contains(lower, "error") || strings.Contains(lower, "fatal") {
				stderrFailure = text
			}
		}
		if hooks.Trace == nil {
			return nil
		}
		detail := any(string(line))
		if !utf8.Valid(line) {
			detail = map[string]string{"encoding": "base64", "data": base64.StdEncoding.EncodeToString(line)}
		}
		return hooks.Trace(runlog.Entry{TS: time.Now(), Type: "stderr", Detail: detail})
	}
	spec := execSpec{Path: argv[0], Args: argv[1:], Dir: req.WorkDir, Input: stdin, Env: env}
	if err := runProcess(ctx, spec, hooks, onLine, onStderr); err != nil {
		if ctx.Err() == nil {
			detail := st.lastError
			var exitErr *exec.ExitError
			if detail == "" && errors.As(err, &exitErr) {
				detail = stderrFailure
			}
			if detail != "" {
				return Result{Usage: st.usage}, fmt.Errorf("%w (%v)", st.executionError(detail), err)
			}
		}
		return Result{Usage: st.usage}, err
	}
	res, err := st.result()
	if err != nil {
		return Result{Usage: st.usage}, err
	}
	if hooks.Trace != nil {
		if err := hooks.Trace(runlog.Entry{
			TS:        time.Now(),
			Type:      "result",
			Detail:    map[string]any{"text": res.Text, "session_id": res.SessionID},
			TokensIn:  res.Usage.In,
			TokensOut: res.Usage.Out,
		}); err != nil {
			return res, err
		}
	}
	return res, nil
}

// childEnv never inherits task-scoped state from another Lead.
func (cli CLI) childEnv(req AgentRequest) ([]string, error) {
	parent := os.Environ()
	env := make([]string, 0, len(parent)+len(req.Env))
	for _, entry := range parent {
		key, _, _ := strings.Cut(entry, "=")
		_, overridden := req.Env[key]
		if !overridden && !blockedChildEnv[key] && key != cli.ControlTokenEnv && !strings.HasPrefix(key, "CLICKVIBE_") {
			env = append(env, entry)
		}
	}
	for key, value := range req.Env {
		if blockedChildEnv[key] || key == cli.ControlTokenEnv || strings.HasPrefix(key, "CLICKVIBE_") && !workerContextEnv[key] {
			return nil, fmt.Errorf("refusing protected child env override %q", key)
		}
		env = append(env, key+"="+value)
	}
	return env, nil
}
