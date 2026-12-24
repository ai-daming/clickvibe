//go:build darwin

package team

import (
	"fmt"
	"path/filepath"
	"strings"
)

var fsboxToolPath = "/usr/bin/sandbox-exec"

// sandboxArgv wraps argv in a macOS sandbox profile that allows normal
// engineering activity but denies all file writes except the working
// directory, the extra writable directories and the basic device nodes.
func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, false)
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
