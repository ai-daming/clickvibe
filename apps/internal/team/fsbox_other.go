//go:build !linux && !darwin

package team

import (
	"fmt"
	"runtime"
)

func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	if _, err := sandboxPaths(argv, dir, writable); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("sandbox unsupported on %s", runtime.GOOS)
}

func expectedSandboxPath(clean string) (string, error) {
	return clean, nil
}
