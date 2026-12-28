//go:build darwin

package team

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

var fsboxToolPath = "/usr/bin/sandbox-exec"

// sandboxSystemReads is the minimal set of macOS system resources every
// sandboxed process needs to start and run: the dynamic linker and system
// libraries, frameworks, share data, the synthetic /bin and /sbin trees with
// their /private targets, the BSD config files and the device nodes. Nothing
// here reaches operator or application data: it deliberately excludes broad
// /System, /Users, /private, /Library, /usr/local, /opt and /Volumes, and the
// later personal-home deny re-closes any overlap such as
// /System/Volumes/Data/Users (#1016).
var sandboxSystemReads = []string{
	"/usr/lib",
	"/usr/share",
	"/System/Library",
	"/bin",
	"/sbin",
	"/private/bin",
	"/private/sbin",
	"/private/etc",
	"/dev",
}

// sandboxArgv wraps argv in a macOS sandbox profile that denies all file
// reads except the platform runtime resources, the working directory, the
// extra writable directories and explicit read grants, regardless of where
// the host HOME points. It also denies all file writes except the working
// directory, the extra writable directories and the basic device nodes.
// Paths the identity legitimately needs elsewhere must arrive as explicit
// read grants; no per-tool authorization exists here (#1016).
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

// SandboxArgvReadOnly is the read-only work-dir form of SandboxArgvRead: dir
// stays readable but receives no write grant. An error means the boundary
// could not be established and the command must not run.
func SandboxArgvReadOnly(argv []string, dir string, writable, readable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, readable, true)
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

// sandboxProfileHomeParams is pure and injectable for tests: home may be
// empty, in which case the profile imposes no home-specific read deny.
//
// The profile denies every file read by default, then re-allows the platform
// runtime resources, then denies reads of the personal home (param PH, which
// re-closes system-path overlap such as /System/Volumes/Data/Users), then
// re-allows reads of the work directory (D0), every writable directory (Wi)
// and every explicit read grant (Ri), so a grant or work dir inside the home
// still works. Later SBPL rules override earlier ones. Writes stay limited
// to the writable subpaths and the device nodes.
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
	b.WriteString(`(version 1) (allow default) (deny file-read*) (allow file-read*`)
	for _, s := range sandboxSystemReads {
		fmt.Fprintf(&b, ` (subpath %q)`, s)
	}
	b.WriteString(`)`)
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
