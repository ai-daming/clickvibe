//go:build darwin

package gocache

import (
	"path/filepath"
	"strings"
)

// resolveAlias resolves only the standard macOS root aliases /tmp and /var
// (/private/tmp and /private/var); any other symlink in the path is
// rejected by validateManagedPath.
func resolveAlias(clean string) (string, error) {
	for _, root := range []string{"/tmp", "/var"} {
		if clean != root && !strings.HasPrefix(clean, root+"/") {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", err
		}
		return filepath.Clean(realRoot) + strings.TrimPrefix(clean, root), nil
	}
	return clean, nil
}
