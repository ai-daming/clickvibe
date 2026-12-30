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
	return sandboxArgvCommandReadGrantReadOnly(context.Background(), argv, dir, writable, nil, env, readOnlyDir)
}

// sandboxArgvCommandReadGrantReadOnly matches sandboxArgvCommandReadOnly;
// this platform has no read-grant form, so readable is validated but the
// launch still fails closed.
func sandboxArgvCommandReadGrantReadOnly(_ context.Context, argv []string, dir string, writable, readable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	boxed, err := sandboxArgvEnvReadOnly(context.Background(), argv, dir, writable, env, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	return boxed, append([]string(nil), argv...), env, nil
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

// SandboxArgvReadLaunch is the native-launch grant form of SandboxArgvRead.
// This platform has no isolation boundary, so it always refuses, exactly
// like SandboxArgvRead: an error means the boundary could not be
// established and the command must not run.
func SandboxArgvReadLaunch(argv []string, dir string, writable, env []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, nil, false)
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
