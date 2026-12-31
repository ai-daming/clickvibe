//go:build !linux && !darwin && !windows

package team

// expandSandboxAlias: no short-name aliases exist on this platform.
func expandSandboxAlias(clean string) (string, error) {
	return clean, nil
}
