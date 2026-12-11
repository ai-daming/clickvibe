package main

import (
	"path/filepath"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/intakeagent"
)

func intakeAttachmentDir(cfg config.Config) string {
	return filepath.Join(cfg.StateDir, "intake", "attachments")
}

func newIntakeAgent(cfg config.Config) intakeagent.Agent {
	opts := intakeagent.PiOptions{
		Model:            cfg.IntakeAgent.Model,
		WorkCacheDir:     filepath.Join(cfg.StateDir, "intake", "repos"),
		SkillsDir:        cfg.SkillsDir,
		Timeout:          time.Duration(cfg.IntakeAgent.TimeoutSeconds) * time.Second,
		FetchMinInterval: time.Duration(cfg.IntakeAgent.FetchMinIntervalSeconds) * time.Second,
		Proxy:            cfg.Proxy,
	}
	if connection, ok := cfg.ModelConnections[cfg.IntakeAgent.Provider]; ok {
		opts.Connection = &intakeagent.ModelConnection{
			Protocol: connection.Protocol, BaseURL: connection.BaseURL, CredentialEnv: connection.CredentialEnv,
		}
	}
	switch cfg.IntakeAgent.Backend {
	case config.IntakeBackendCodex:
		return intakeagent.NewCodexAgent(opts, intakeAttachmentDir(cfg))
	case config.IntakeBackendClaude:
		return intakeagent.NewClaudeAgent(opts, intakeAttachmentDir(cfg), nil)
	default:
		opts.PassEnv = []string{"ZAI_API_KEY", "ZAI_CODING_CN_API_KEY", "PI_CODING_AGENT_DIR"}
		return intakeagent.NewPiAgent(opts)
	}
}
