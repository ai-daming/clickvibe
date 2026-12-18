package connector

import (
	"net/http/httptest"
	"testing"

	"github.com/ai-daming/clickvibe/apps/standalone/internal/intake"
	"github.com/ai-daming/clickvibe/apps/standalone/internal/intakeapi"
)

func testIntake(t *testing.T, argv []string) Config {
	var cfg Config
	if len(argv) > 0 {
		cfg.setModel(t, argv)
	}
	return cfg
}

// Run both real HTTP directions even in the connector's model fixtures.
func (c *Config) setModel(t *testing.T, argv []string) {
	t.Helper()
	c.Token = "intake-test-only"
	c.Registry = intakeapi.NewRegistry(c.Token)
	desk := httptest.NewServer(c.Registry)
	t.Cleanup(desk.Close)
	svc := httptest.NewServer(intake.Handler(intake.Config{Server: desk.URL, Model: argv, ModelTimeout: 10}, c.Token))
	t.Cleanup(svc.Close)
	c.Intake = Endpoint{URL: svc.URL, Timeout: 20}
}
