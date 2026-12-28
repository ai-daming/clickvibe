//go:build !linux && !darwin

package team

import (
	"context"
	"fmt"
	"runtime"
)

// sandboxPreflight is a no-op where the platform sandbox wrapper is not
// available through fsbox; the launch itself fails closed.
func sandboxPreflight() error { return nil }

func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

func sandboxArgvEnvReadOnly(_ context.Context, argv []string, dir string, writable, _ []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, readOnlyDir)
}

func sandboxArgvCommandReadOnly(_ context.Context, argv []string, dir string, writable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	boxed, err := sandboxArgvEnvReadOnly(context.Background(), argv, dir, writable, env, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	return boxed, append([]string(nil), argv...), env, nil
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	if _, err := sandboxPathsReadOnly(argv, dir, writable, readOnlyDir); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("sandbox unsupported on %s", runtime.GOOS)
}

func expectedSandboxPath(clean string) (string, error) {
	return clean, nil
}
