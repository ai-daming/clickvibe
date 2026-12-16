// Package leadsession describes the native session owned by one requirement.
package leadsession

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// Ref is written by the local adapter, never by the model or an HTTP client.
// Key names a directory below state/intake/repos/lead.
type Ref struct {
	Fingerprint string `json:"fingerprint"`
	Key         string `json:"key"`
	ID          string `json:"id"`
	BaseSHA     string `json:"base_sha,omitempty"`
	Repo        string `json:"repo"`
	Branch      string `json:"branch"`
	Backend     string `json:"backend"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model"`
}

// Fingerprint uses the same provider identity for the discussion and task.
func Fingerprint(role config.Role, profiles map[string]config.ModelConnection) string {
	if conn, ok := profiles[role.Provider]; role.Provider != "" && ok {
		return RouteDigest(role, &conn)
	}
	return RouteDigest(role, nil)
}

// RouteDigest digests the route's nonsecret identity. Connection
// values (and therefore any secret) never enter the digest.
func RouteDigest(role config.Role, conn *config.ModelConnection) string {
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
