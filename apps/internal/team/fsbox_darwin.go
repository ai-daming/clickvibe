//go:build darwin

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var fsboxToolPath = "/usr/bin/sandbox-exec"

// sandboxArgv wraps argv in a macOS sandbox profile that allows normal
// engineering activity but denies all file writes except the working
// directory, the extra writable directories and the basic device nodes, and
// denies every read under the operator's personal home directory. Paths the
// identity legitimately needs inside that home must arrive as explicit read
// grants; no per-tool authorization exists here (#1016).
func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, nil, false)
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, nil, readOnlyDir)
}

// SandboxArgvRead is the exported read-grant form of SandboxArgv: readable
// adds directories the command may read but not write. An error means the
// boundary could not be established and the command must not run.
func SandboxArgvRead(argv []string, dir string, writable, readable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, false)
}

func sandboxArgvRead(argv []string, dir string, writable, readable []string, readOnlyDir bool) ([]string, error) {
	paths, err := sandboxPathsReadGrant(argv, dir, writable, readable, readOnlyDir)
	if err != nil {
		return nil, err
	}
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		return nil, err
	}
	ph, _ := personalHomePath()
	params, profile := sandboxProfileHomeParams(ph, paths.dir, paths.writable, paths.readable)
	out := []string{fsboxToolPath}
	for _, kv := range params {
		out = append(out, "-D", kv)
	}
	out = append(out, "-p", profile, "--")
	return append(out, argv...), nil
}

// sandboxProfileParams is pure: it pairs the sandbox parameters with the
// profile that consumes them. The profile denies reads of the personal home
// (param PH) and then re-allows reads of the work directory (D0), every
// writable directory (Wi) and every explicit read grant (Ri), so a grant or
// work dir inside the home still works. Later SBPL rules override earlier
// ones. Writes stay limited to the writable subpaths and the device nodes.
func sandboxProfileParams(dir string, writable, readable []string) ([]string, string) {
	home, _ := personalHomePath()
	return sandboxProfileHomeParams(home, dir, writable, readable)
}

// sandboxProfileHomeParams is pure and injectable for tests: home may be
// empty, in which case the profile imposes no home-specific read deny.
func sandboxProfileHomeParams(home string, dir string, writable, readable []string) ([]string, string) {
	var params []string
	hasHome := home != ""
	if hasHome {
		params = append(params, "PH="+home)
	}
	params = append(params, "D0="+dir)
	for i, d := range writable {
		params = append(params, fmt.Sprintf("W%d=%s", i, d))
	}
	for i, d := range readable {
		params = append(params, fmt.Sprintf("R%d=%s", i, d))
	}

	var b strings.Builder
	b.WriteString(`(version 1) (allow default)`)
	if hasHome {
		b.WriteString(` (deny file-read* (subpath (param "PH")))`)
	}
	b.WriteString(` (allow file-read* (subpath (param "D0"))`)
	for i := range writable {
		fmt.Fprintf(&b, ` (subpath (param "W%d"))`, i)
	}
	for i := range readable {
		fmt.Fprintf(&b, ` (subpath (param "R%d"))`, i)
	}
	b.WriteString(`) (deny file-write*) (allow file-write*`)
	for i := range writable {
		fmt.Fprintf(&b, ` (subpath (param "W%d"))`, i)
	}
	b.WriteString(` (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (subpath "/dev/fd"))`)
	return params, b.String()
}

// personalHomePath resolves the operator's real personal home directory for
// the PH read-deny parameter. It returns false when no usable home exists
// (CI containers, unresolvable paths), in which case the profile imposes no
// home-specific deny and the rest of the boundary still applies.
func personalHomePath() (string, bool) {
	h, err := os.UserHomeDir()
	if err != nil || h == "" || !filepath.IsAbs(h) {
		return "", false
	}
	real, err := filepath.EvalSymlinks(h)
	if err != nil {
		return "", false
	}
	real = filepath.Clean(real)
	if real == string(filepath.Separator) {
		return "", false
	}
	return real, true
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
