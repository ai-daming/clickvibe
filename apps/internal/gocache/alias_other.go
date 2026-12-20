//go:build !darwin

package gocache

// resolveAlias keeps the path unchanged on platforms without the standard
// macOS root aliases.
func resolveAlias(clean string) (string, error) {
	return clean, nil
}
