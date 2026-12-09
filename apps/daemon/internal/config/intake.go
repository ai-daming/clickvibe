package config

import (
	"fmt"
	"strings"
	"time"
)

const (
	IntakeBackendPi    = "pi"
	IntakeBackendCodex = "codex"
)

// IntakeAgent controls the startup model for demand collection. The repo
// and proxy are taken from the Daemon configuration, not from the channel.
type IntakeAgent struct {
	Backend                 string `json:"backend,omitempty"`
	Model                   string `json:"model,omitempty"`
	TimeoutSeconds          int    `json:"timeout_seconds,omitempty"`
	FetchMinIntervalSeconds int    `json:"fetch_min_interval_seconds,omitempty"`
}

func normalizeIntakeAgent(agent IntakeAgent) (IntakeAgent, error) {
	agent.Backend = strings.TrimSpace(agent.Backend)
	agent.Model = strings.TrimSpace(agent.Model)
	if agent.Backend == "" {
		agent.Backend = IntakeBackendPi
	}
	switch agent.Backend {
	case IntakeBackendPi, IntakeBackendCodex:
	default:
		return IntakeAgent{}, fmt.Errorf("config: intake_agent.backend must be pi or codex")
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
