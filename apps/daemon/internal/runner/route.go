package runner

// Session route binding: a launch pins sufficient nonsecret metadata
// (backend, model, profile, protocol, endpoint, credential variable name)
// as a salted digest beside the session so a resumed session can never be
// pointed at a different service route. Values, never secrets, are covered.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/leadsession"
)

const routeFileName = "clickvibe-route.json"

// sessionRoute is the pinned launch route of one session directory.
type sessionRoute struct {
	Backend     string `json:"backend"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Fingerprint string `json:"route_fingerprint"`
}

func fingerprintRoute(role config.Role, conn *config.ModelConnection) string {
	return leadsession.RouteDigest(role, conn)
}

func routeFilePath(sessionDir string) string {
	return filepath.Join(sessionDir, routeFileName)
}

// saveSessionRoute records the launch route beside a fresh session.
func saveSessionRoute(sessionDir string, role config.Role, conn *config.ModelConnection) error {
	if sessionDir == "" {
		return nil
	}
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return fmt.Errorf("prepare session directory: %w", err)
	}
	route := sessionRoute{
		Backend: role.Backend, Provider: strings.TrimSpace(role.Provider),
		Model: strings.TrimSpace(role.Model), Fingerprint: fingerprintRoute(role, conn),
	}
	raw, err := json.Marshal(route)
	if err != nil {
		return err
	}
	target := routeFilePath(sessionDir)
	tmp := target + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("record session route: %w", err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("record session route: %w", err)
	}
	return nil
}

// removeSessionRoute clears a named connection pin when a fresh session uses
// the native tool configuration. It leaves directory ownership to the driver.
func removeSessionRoute(sessionDir string) error {
	if sessionDir == "" {
		return nil
	}
	if err := os.Remove(routeFilePath(sessionDir)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clear session route: %w", err)
	}
	return nil
}

// loadSessionRoute reads a pinned route. A missing file yields nil: the
// session either uses the native tool configuration or predates route pinning.
func loadSessionRoute(sessionDir string) (*sessionRoute, error) {
	raw, err := os.ReadFile(routeFilePath(sessionDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var route sessionRoute
	if err := json.Unmarshal(raw, &route); err != nil {
		return nil, fmt.Errorf("parse session route: %w", err)
	}
	return &route, nil
}
