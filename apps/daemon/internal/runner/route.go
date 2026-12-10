package runner

// Session route binding: a launch pins sufficient nonsecret metadata
// (backend, model, profile, protocol, endpoint, credential variable name)
// as a salted digest beside the session so a resumed session can never be
// pointed at a different service route. Values, never secrets, are covered.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

const routeFileName = "clickvibe-route.json"

// sessionRoute is the pinned launch route of one session directory.
type sessionRoute struct {
	Backend     string `json:"backend"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Fingerprint string `json:"route_fingerprint"`
}

// fingerprintRoute digests the route's nonsecret identity. Connection
// values (and therefore any secret) never enter the digest.
func fingerprintRoute(role config.Role, conn *config.ModelConnection) string {
	model := ""
	// Native routes (no explicit profile) have no pinned model: the driver
	// expands the native default/alias into the persisted actor.Model, so
	// the configured alias must not participate in the digest.
	if strings.TrimSpace(role.Provider) != "" {
		model = strings.TrimSpace(role.Model)
	}
	h := sha256.Sum256([]byte(strings.Join([]string{
		"clickvibe-route-v1",
		role.Backend,
		model,
		strings.TrimSpace(role.Provider),
		connProtocolPart(conn),
	}, "\x00")))
	return hex.EncodeToString(h[:])
}

func connProtocolPart(conn *config.ModelConnection) string {
	if conn == nil {
		return ""
	}
	return conn.Protocol + "\x00" + conn.BaseURL + "\x00" + conn.CredentialEnv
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
