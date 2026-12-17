package main

import (
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/cliauth"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func intakeAttachmentDir(cfg config.Config) string {
	return filepath.Join(cfg.StateDir, "intake", "attachments")
}

func newDiscussionLead(cfg config.Config, lead config.Role) intakeagent.Agent {
	opts := newDiscussionLeadOptions(cfg, lead)
	switch lead.Backend {
	case config.BackendCodex:
		return intakeagent.NewCodexAgent(opts, intakeAttachmentDir(cfg))
	case config.BackendClaude:
		return intakeagent.NewClaudeAgent(opts, intakeAttachmentDir(cfg), nil)
	default:
		opts.PassEnv = []string{"ZAI_API_KEY", "ZAI_CODING_CN_API_KEY", "PI_CODING_AGENT_DIR"}
		return intakeagent.NewPiAgent(opts)
	}
}

func newDiscussionLeadOptions(cfg config.Config, lead config.Role) intakeagent.PiOptions {
	opts := intakeagent.PiOptions{
		Model:            lead.Model,
		ReservedEnv:      cliauth.ReservedEnv(config.ControlTokenEnv, cfg.ModelConnections),
		WorkCacheDir:     filepath.Join(cfg.StateDir, "intake", "repos"),
		SkillsDir:        cfg.SkillsDir,
		Timeout:          leadTimeout(lead.TimeoutSeconds),
		FetchMinInterval: leadTimeout(lead.FetchMinIntervalSeconds),
		Proxy:            cfg.Proxy,
	}
	if connection, ok := cfg.ModelConnections[lead.Provider]; ok {
		opts.Connection = &intakeagent.ModelConnection{
			Protocol: connection.Protocol, BaseURL: connection.BaseURL, CredentialEnv: connection.CredentialEnv,
		}
	}
	return opts
}

func leadTimeout(seconds *int) time.Duration {
	if seconds == nil {
		return 0
	}
	return time.Duration(*seconds) * time.Second
}

// newLeadResolver shares the repository's execution Lead route with its
// discussions. A reload replaces only the affected repository adapter.
// The adapter holds the Git fetch throttle and lock, not the topic history.
func newLeadResolver(cfg config.Config) func(config.Repo) (intakeagent.Agent, string, string, string, error) {
	type entry struct {
		backend, provider, model  string
		timeout, fetchMinInterval time.Duration
		agent                     intakeagent.Agent
	}
	var mu sync.Mutex
	adapters := make(map[string]entry)
	return func(repo config.Repo) (intakeagent.Agent, string, string, string, error) {
		lead := repo.Roles.Lead
		switch lead.Backend {
		case config.BackendPi, config.BackendCodex, config.BackendClaude:
		default:
			return nil, lead.Backend, lead.Provider, lead.Model, fmt.Errorf("Lead discussion does not support backend %q", lead.Backend)
		}
		if _, ok := cfg.ModelConnections[lead.Provider]; lead.Provider != "" && !ok {
			return nil, lead.Backend, lead.Provider, lead.Model, fmt.Errorf("Lead connection %q is unavailable", lead.Provider)
		}
		timeout := leadTimeout(lead.TimeoutSeconds)
		fetchMinInterval := leadTimeout(lead.FetchMinIntervalSeconds)
		mu.Lock()
		defer mu.Unlock()
		e, ok := adapters[repo.Repo]
		if !ok || e.backend != lead.Backend || e.provider != lead.Provider || e.model != lead.Model ||
			e.timeout != timeout || e.fetchMinInterval != fetchMinInterval {
			e = entry{
				backend: lead.Backend, provider: lead.Provider, model: lead.Model,
				timeout: timeout, fetchMinInterval: fetchMinInterval,
				agent: newDiscussionLead(cfg, lead),
			}
			adapters[repo.Repo] = e
		}
		return e.agent, e.backend, e.provider, e.model, nil
	}
}
