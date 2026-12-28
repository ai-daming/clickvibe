//go:build !linux && !darwin

package team

import (
	"fmt"
	"runtime"
)

func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	if _, err := sandboxPathsReadOnly(argv, dir, writable, readOnlyDir); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("sandbox unsupported on %s", runtime.GOOS)
}

// validateSandboxWriteRoots: no sandbox is enforced on this platform.
func validateSandboxWriteRoots(sandboxLayout) error { return nil }

func expectedSandboxPath(clean string) (string, error) {
	return clean, nil
}
