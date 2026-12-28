//go:build darwin

package team

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

var fsboxToolPath = "/usr/bin/sandbox-exec"

// sandboxArgv wraps argv in a macOS sandbox profile that allows normal
// engineering activity but denies all file writes except the working
// directory, the extra writable directories and the basic device nodes.
// sandboxPreflight is a no-op on macOS: the sandbox prefix is applied
// synchronously and its failure is already reported at launch.
func sandboxPreflight() error { return nil }

func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
}

func sandboxArgvEnvReadOnly(_ context.Context, argv []string, dir string, writable, _ []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, readOnlyDir)
}

// sandboxArgvCommandReadOnly builds the macOS sandbox prefix and returns the
// exact inner argv it wraps plus the unchanged environment; macOS keeps the
// original argv spelling and host paths.
func sandboxArgvCommandReadOnly(_ context.Context, argv []string, dir string, writable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	boxed, err := sandboxArgvEnvReadOnly(context.Background(), argv, dir, writable, env, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	return boxed, append([]string(nil), argv...), env, nil
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	paths, err := sandboxPathsReadOnly(argv, dir, writable, readOnlyDir)
	if err != nil {
		return nil, err
	}
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		return nil, err
	}
	out := []string{fsboxToolPath}
	for i, d := range paths.writable {
		out = append(out, "-D", fmt.Sprintf("W%d=%s", i, d))
	}
	out = append(out, "-p", sandboxProfile(len(paths.writable)), "--")
	return append(out, argv...), nil
}

func sandboxProfile(writable int) string {
	var b strings.Builder
	b.WriteString(`(version 1) (allow default) (deny file-write*) (allow file-write*`)
	for i := 0; i < writable; i++ {
		fmt.Fprintf(&b, ` (subpath (param "W%d"))`, i)
	}
	b.WriteString(` (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (subpath "/dev/fd"))`)
	return b.String()
}

// expectedSandboxPath resolves only the standard macOS root aliases /tmp and
// /var (/private/tmp and /private/var) and rejects any other symlink.
func expectedSandboxPath(clean string) (string, error) {
	for _, root := range []string{"/tmp", "/var"} {
		if clean != root && !strings.HasPrefix(clean, root+"/") {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			return "", err
		}
		realRoot = filepath.Clean(realRoot)
		return realRoot + strings.TrimPrefix(clean, root), nil
	}
	return filepath.Clean(clean), nil
}
