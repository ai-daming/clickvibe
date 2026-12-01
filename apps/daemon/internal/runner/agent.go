// Package runner adapts coding-agent CLIs and manages isolated Git worktrees.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/google/uuid"
)

type AgentRequest struct {
	Role       config.Role
	WorkDir    string
	Prompt     string
	SessionID  string
	SessionDir string
	Resume     bool
	ReadOnly   bool
}

type Usage struct{ In, Out int }

type Result struct {
	Text      string
	Usage     Usage
	SessionID string
}

type Hooks struct {
	Started  func(pid int, marker string) error
	Progress func(json.RawMessage) error
}

type AgentRunner interface {
	Run(context.Context, AgentRequest, Hooks) (Result, error)
}

const (
	maxOutputLines = 20000
	maxLineBytes   = 1 << 20
	killGrace      = 5 * time.Second
)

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
	env := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if cli.ControlTokenEnv != "" && key == cli.ControlTokenEnv {
			continue
		}
		switch key {
		case "CLICKVIBE_DAEMON_TOKEN", "GH_TOKEN", "GITHUB_TOKEN", "GH_CONFIG_DIR", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN":
			continue
		}
		env = append(env, entry)
	}
	st := &parseState{backend: backend, sessionID: req.SessionID}
	spec := execSpec{Path: argv[0], Args: argv[1:], Dir: req.WorkDir, Input: stdin, Env: env}
	if err := runProcess(ctx, spec, hooks, func(line []byte) error {
		return st.ingest(line, hooks)
	}); err != nil {
		return Result{}, err
	}
	return st.result()
}
