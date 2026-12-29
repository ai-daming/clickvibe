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
	return sandboxArgvRead(argv, dir, writable, nil, readOnlyDir)
}

// SandboxArgvRead is the read-grant form of SandboxArgv. This platform has
// no isolation boundary, so it always refuses, exactly like SandboxArgv: an
// error means the boundary could not be established and the command must
// not run.
func SandboxArgvRead(argv []string, dir string, writable, readable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, false)
}

func sandboxArgvRead(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	if _, err := sandboxPathsReadGrant(argv, dir, writable, readable, readOnlyDir); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("sandbox unsupported on %s", runtime.GOOS)
}

// validateSandboxWriteRoots: no sandbox is enforced on this platform.
func validateSandboxWriteRoots(sandboxLayout) error { return nil }

func expectedSandboxPath(clean string) (string, error) {
	return clean, nil
}
