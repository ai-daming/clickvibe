//go:build darwin

package team

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
	"github.com/ai-daming/clickvibe/apps/internal/taskservices"
)

var fsboxToolPath = "/usr/bin/sandbox-exec"

// sandboxUnixOutboundDenyRule is the service-project boundary rule (#1221):
// outbound Unix-domain socket connects are denied for service project
// launches (managed member checks and model sessions). A macOS file-read
// deny never stops a daemon-socket connect — the connect is a
// network-outbound operation, so a socket whose subpath is read-denied
// still accepts connections (verified against the host Docker Desktop
// socket: a read-denied ~/.docker subpath kept answering /_ping until this
// rule was added). A service member has no intentional Unix-socket channel:
// the managed environment allowlist carries no socket address and native
// model traffic runs over its configured TCP endpoints, which this rule
// leaves untouched. Every Team also denies the supported daemon endpoints,
// since an ordinary project can run on the same Runner as a service group.
const sandboxUnixOutboundDenyRule = ` (deny network-outbound (remote unix-socket))`

// sandboxSystemReads is the minimal set of macOS system resources every
// sandboxed process needs to start and run. Directories are granted as
// recursive subpaths, standalone files as exact literals. The set covers the
// dynamic linker and system libraries, frameworks, share data, the synthetic
// /bin and /sbin trees with their /private targets, the Apple-shipped
// /usr/bin command-line tools (env, git, the POSIX utilities — Homebrew and
// other package managers never install there), the individual BSD config
// files and shell startup files the CLI tools read, their resolution targets
// (/etc/resolv.conf and /etc/localtime are symlinks into /private/var/run and
// /var/db/timezone), the timezone database, and the device files the runtime
// needs: null, zero, tty, urandom and the /dev/fd stdio tree. Nothing here
// reaches operator or application data: it deliberately excludes broad
// /System, /Users, /private, /Library, /usr/local, /opt, /Volumes, whole-
// directory /dev and /private/etc grants, and the later personal-home deny
// re-closes any overlap such as /System/Volumes/Data/Users (#1016).
type sandboxSystemRead struct {
	path string
	file bool
}

var sandboxSystemReads = []sandboxSystemRead{
	{"/private/var/select/developer_dir", true},
	{"/private/var/select/sh", true},
	{"/Library/Developer/CommandLineTools", true},
	{"/Library/Developer/CommandLineTools/usr", false},
	{"/Library/Developer/CommandLineTools/SDKs", false},
	{"/usr/lib", false},
	{"/usr/share", false},
	{"/System/Library", false},
	{"/bin", false},
	{"/sbin", false},
	{"/private/bin", false},
	{"/private/sbin", false},
	{"/usr/bin", false},
	{"/private/etc/paths.d", false},
	{"/private/var/db/timezone", false},
	{"/dev/fd", false},
	{"/private/etc/hosts", true},
	{"/private/etc/ssl/openssl.cnf", true},
	{"/private/etc/ssl/cert.pem", true},
	{"/private/etc/resolv.conf", true},
	{"/private/etc/localtime", true},
	{"/private/etc/services", true},
	{"/private/etc/protocols", true},
	{"/private/etc/networks", true},
	{"/private/etc/gitconfig", true},
	{"/private/etc/paths", true},
	{"/private/etc/profile", true},
	{"/private/etc/bashrc", true},
	{"/private/etc/zshenv", true},
	{"/private/etc/zprofile", true},
	{"/private/etc/zshrc", true},
	{"/private/var/run/resolv.conf", true},
	{"/dev/null", true},
	{"/dev/zero", true},
	{"/dev/tty", true},
	{"/dev/urandom", true},
}

// sandboxArgv wraps argv in a macOS sandbox profile that denies all file
// reads except the platform runtime resources, the working directory, the
// extra writable directories and explicit read grants, regardless of where
// the host HOME points. It also denies all file writes except the working
// directory, the extra writable directories and the basic device nodes.
// sandboxPreflight is a no-op on macOS: the sandbox prefix is applied
// synchronously and its failure is already reported at launch.
func sandboxPreflight() error { return nil }

// Paths the identity legitimately needs elsewhere must arrive as explicit
// read grants; no per-tool authorization exists here (#1016).
func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvRead(argv, dir, writable, nil, false)
}

func sandboxArgvEnvReadOnly(_ context.Context, argv []string, dir string, writable, _ []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvReadOnly(argv, dir, writable, readOnlyDir)
}

// sandboxArgvCommandReadGrantReadOnly matches sandboxArgvCommandReadOnly and
// applies the launch's explicit read grants (#1016: the exact selected
// executable and, only for the trusted native-model entry, the identity
// configuration entries) together with trusted launch-context grants.
func sandboxArgvCommandReadGrantReadOnly(ctx context.Context, argv []string, dir string, writable, readable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	dirs := trustedToolDirsFromContext(ctx)
	if len(dirs) > 0 && len(argv) > 0 {
		runtimes, javaHome := procenv.TrustedToolRuntimeRoots(dirs, dir, writable)
		runtimeReads := append(append([]string(nil), toolReadGrants(ctx)...), runtimes...)
		if err := CheckConfiguredToolTarget(argv[0], env, dirs, runtimeReads); err != nil {
			return nil, nil, nil, err
		}
		readable = append(append([]string(nil), readable...), dirs...)
		readable = append(readable, runtimes...)
		if envEntryValue(env, "JAVA_HOME") == "" && javaHome != "" {
			java := []string{"JAVA_HOME=" + javaHome}
			env = append(overrideEnv(env, java), java...)
		}
	}
	grants := append(sandboxReadOnlyFromContext(ctx), readable...)
	// A service project launch (#1221) records its state path in the launch
	// context; its managed member checks and model sessions run under the
	// Unix-socket outbound deny. Ordinary launches keep today's profile.
	boxed, err := sandboxArgvReadDenyUnixOutbound(argv, dir, writable, grants, readOnlyDir, serviceStatePath(ctx) != "")
	if err != nil {
		return nil, nil, nil, err
	}
	return boxed, append([]string(nil), argv...), env, nil
}

// CheckConfiguredToolTarget enforces the trusted-directory symlink policy
// before a selected executable is granted to the macOS sandbox.
func CheckConfiguredToolTarget(program string, env, dirs, runtimeReads []string) error {
	path, _ := envEntry(env, "PATH")
	entry, err := procenv.ExecutableLookup(program, filepath.SplitList(path))
	if err != nil {
		return nil // the ordinary sandbox selection reports the lookup failure
	}
	for _, root := range dirs {
		if !containsPath(root, entry) {
			continue
		}
		real, err := filepath.EvalSymlinks(entry)
		if err != nil {
			return fmt.Errorf("trusted tool dirs: sandbox selection: executable target is unavailable")
		}
		for _, grant := range append(append([]string(nil), dirs...), runtimeReads...) {
			if containsPath(grant, real) {
				return nil
			}
		}
		for _, system := range sandboxSystemReads {
			if system.path == real || (!system.file && containsPath(system.path, real)) {
				return nil
			}
		}
		return &procenv.ToolPolicyError{Msg: "trusted tool dirs: sandbox selection resolves outside configured directories and verified runtime roots"}
	}
	return nil
}

// sandboxArgvCommandReadOnly builds the macOS sandbox prefix and returns the
// exact inner argv it wraps plus the unchanged environment; macOS keeps the
// original argv spelling and host paths.
func sandboxArgvCommandReadOnly(ctx context.Context, argv []string, dir string, writable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	return sandboxArgvCommandReadGrantReadOnly(ctx, argv, dir, writable, nil, env, readOnlyDir)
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
	return sandboxArgvReadDenyUnixOutbound(argv, dir, writable, readable, readOnlyDir, false)
}

// sandboxArgvReadDenyUnixOutbound is the sandboxArgvRead core: the platform
// read boundary with the optional service-mode Unix-socket outbound deny
// (#1221). Every launch without a service state context stays on the
// denyUnixOutbound=false wrapper above.
func sandboxArgvReadDenyUnixOutbound(argv []string, dir string, writable, readable []string, readOnlyDir, denyUnixOutbound bool) ([]string, error) {
	paths, err := sandboxPathsReadGrant(argv, dir, writable, readable, readOnlyDir)
	if err != nil {
		return nil, err
	}
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		return nil, err
	}
	ph, _ := personalHomePath()
	params, profile := sandboxProfileHomeParams(ph, paths.dir, paths.writable, paths.readable, paths.readFiles)
	if denyUnixOutbound {
		profile += sandboxUnixOutboundDenyRule
	}
	// Exact link metadata permits traversal, while only the validated
	// canonical target above is readable.
	for i, path := range readable {
		if real, err := filepath.EvalSymlinks(path); err == nil && real != path {
			key := fmt.Sprintf("L%d", i)
			parent, err := expectedSandboxPath(filepath.Dir(path))
			if err != nil {
				return nil, err
			}
			params = append(params, key+"="+filepath.Join(parent, filepath.Base(path)))
			profile += fmt.Sprintf(` (allow file-read-metadata (literal (param "%s")) (path-ancestors (param "%s")))`, key, key)
		}
	}
	out := []string{fsboxToolPath}
	for _, kv := range params {
		out = append(out, "-D", kv)
	}
	out = append(out, "-p", profile, "--")
	return append(out, argv...), nil
}

// validateSandboxWriteRoots rejects a write grant that contains the working
// directory: the SBPL write rule is a recursive subpath, so an ancestor
// write grant would make the entire worktree (and everything else under it)
// writable, defeating the boundary. The work dir itself is the only write
// root allowed to contain it.
func validateSandboxWriteRoots(l sandboxLayout) error {
	for _, w := range l.writable {
		if w != l.dir && containsPath(w, l.dir) {
			return fmt.Errorf("sandbox writable: %q is an ancestor of work dir %q and would grant writes to the whole subtree", w, l.dir)
		}
	}
	return nil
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
func sandboxProfileHomeParams(home string, dir string, writable, readable, readFiles []string) ([]string, string) {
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
	for i, f := range readFiles {
		params = append(params, fmt.Sprintf("F%d=%s", i, f))
	}

	var b strings.Builder
	b.WriteString(`(version 1) (allow default) (deny file-read*) (allow file-read*`)
	for _, s := range sandboxSystemReads {
		if s.file {
			fmt.Fprintf(&b, ` (literal %q)`, s.path)
		} else {
			fmt.Fprintf(&b, ` (subpath %q)`, s.path)
		}
	}
	// dyld opens / at startup. Match only that directory inode, never
	// grant reads of its descendants.
	b.WriteString(`) (allow file-read-data (literal "/")) (allow file-read-metadata (literal "/") (literal "/var") (literal "/tmp") (literal "/etc"))`)
	if hasHome {
		b.WriteString(` (deny file-read* (subpath (param "PH")))`)
	}
	// realpath and Git stat each component, without reading the
	// parent directories' contents or any sibling.
	for _, kv := range params {
		name, _, _ := strings.Cut(kv, "=")
		if name != "PH" {
			fmt.Fprintf(&b, ` (allow file-read-metadata (path-ancestors (param "%s")))`, name)
		}
	}
	b.WriteString(` (allow file-read* (subpath (param "D0"))`)
	for i := range writable {
		fmt.Fprintf(&b, ` (subpath (param "W%d"))`, i)
	}
	for i := range readable {
		fmt.Fprintf(&b, ` (subpath (param "R%d"))`, i)
	}
	for i := range readFiles {
		fmt.Fprintf(&b, ` (literal (param "F%d"))`, i)
	}
	b.WriteString(`) (deny file-write*) (allow file-write*`)
	for i := range writable {
		fmt.Fprintf(&b, ` (subpath (param "W%d"))`, i)
	}
	b.WriteString(` (literal "/dev/null") (literal "/dev/zero") (literal "/dev/tty") (subpath "/dev/fd"))`)
	b.WriteString(` (deny process-exec (literal "/usr/bin/java") (literal "/usr/bin/javac"))`)
	for i, socket := range taskservices.DarwinDockerSockets(home) {
		key := fmt.Sprintf("DS%d", i)
		params = append(params, key+"="+socket)
		fmt.Fprintf(&b, ` (deny network-outbound (remote unix-socket (literal (param "%s"))))`, key)
	}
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

// expandSandboxAlias: macOS resolves its aliases through expectedSandboxPath.
func expandSandboxAlias(clean string) (string, error) {
	return clean, nil
}
