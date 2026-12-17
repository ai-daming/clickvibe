package cliauth

import "github.com/ai-daming/clickvibe/apps/daemon/internal/config"

// ReservedEnv names daemon and profile credentials that a native CLI must
// not inherit. Explicit connections resolve their own credential separately.
func ReservedEnv(control string, connections map[string]config.ModelConnection) map[string]bool {
	names := make(map[string]bool, len(connections)+1)
	names[control] = true
	for _, conn := range connections {
		names[conn.CredentialEnv] = true
	}
	return names
}
