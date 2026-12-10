package config

import (
	"fmt"
	"strings"
	"time"
)

const (
	IntakeBackendPi     = "pi"
	IntakeBackendCodex  = "codex"
	IntakeBackendClaude = "claude"
)

// IntakeAgent controls the startup model for demand collection. The repo
// and proxy are taken from the Daemon configuration, not from the channel.
// Provider optionally names a model_connections entry and requires a
// concrete model.
type IntakeAgent struct {
	Backend                 string `json:"backend,omitempty"`
	Provider                string `json:"provider,omitempty"`
	Model                   string `json:"model,omitempty"`
	TimeoutSeconds          int    `json:"timeout_seconds,omitempty"`
	FetchMinIntervalSeconds int    `json:"fetch_min_interval_seconds,omitempty"`
}

func normalizeIntakeAgent(agent IntakeAgent, conns map[string]ModelConnection) (IntakeAgent, error) {
	agent.Backend = strings.TrimSpace(agent.Backend)
	agent.Provider = strings.TrimSpace(agent.Provider)
	agent.Model = strings.TrimSpace(agent.Model)
	if agent.Backend == "" {
		agent.Backend = IntakeBackendPi
	}
	switch agent.Backend {
	case IntakeBackendPi, IntakeBackendCodex, IntakeBackendClaude:
	default:
		return IntakeAgent{}, fmt.Errorf("config: intake_agent.backend must be pi, codex or claude")
	}
	if agent.Provider != "" {
		conn, ok := conns[agent.Provider]
		if !ok {
			return IntakeAgent{}, fmt.Errorf("config: intake_agent.provider %q does not match any model_connections entry", agent.Provider)
		}
		if err := validateConnectionProtocol("config: intake_agent.provider "+fmt.Sprintf("%q", agent.Provider), agent.Backend, conn.Protocol); err != nil {
			return IntakeAgent{}, err
		}
		if !validConcreteModel(agent.Model) {
			return IntakeAgent{}, fmt.Errorf("config: intake_agent.model must name a concrete model when provider %q is selected", agent.Provider)
		}
	}
	const maxSeconds = int64((1<<63 - 1) / time.Second)
	if agent.TimeoutSeconds < 0 || int64(agent.TimeoutSeconds) > maxSeconds {
		return IntakeAgent{}, fmt.Errorf("config: intake_agent.timeout_seconds is outside the supported range")
	}
	if agent.FetchMinIntervalSeconds < 0 || int64(agent.FetchMinIntervalSeconds) > maxSeconds {
		return IntakeAgent{}, fmt.Errorf("config: intake_agent.fetch_min_interval_seconds is outside the supported range")
	}
	return agent, nil
}
