//go:build linux

// Package fsbox is the shared Linux filesystem isolation primitive for
// managed ClickVibe processes: it builds the bubblewrap argv that confines a
// process and all of its descendants to an explicitly listed set of
// read-only and writable paths under a synthetic runtime root, failing
// closed with actionable diagnostics when isolation cannot be established.
//
// Unlike the earlier team-local wrapper (apps/internal/team/fsbox_linux.go),
// which read-only-binds the whole host root and therefore still exposed
// unrelated directories (Issue #1017), this primitive starts from an empty
// root (--tmpfs /): nothing from the host is visible unless a bind lists it.
//
// The directory and credential scope itself is decided by the callers per
// the execution grants of #1015 (procenv, memberenv, clistate, toolcache);
// this package only enforces whatever those callers declare. It never
// invents authorization rules per tool and never treats an ambient
// environment path as authority: every exposed path must be passed
// explicitly, must exist, must resolve without crossing a symlink, and must
// not be the home directory or one of its ancestors.
//
// The platform layer of the caller composes one Spec per launch:
//
//	fsbox.Argv(argv, fsbox.Spec{
//	    Dir:           workDir,          // writable worktree (or read-only)
//	    ReadOnlyDir:   false,
//	    Writable:      []string{tmpDir, artifactDir, ...},
//	    ReadOnly:      []string{toolDir, cacheDir, configFile, ...},
//	    SystemRuntime: true,             // /usr, /lib*, and the necessary
//	                                     // /etc runtime entries (Issue #1017)
//	    Hide:          []string{...},    // mount aliases masked inside an
//	                                     // exposed directory
//	    Tmpfs:         []string{"/tmp"}, // synthetic private dirs, only
//	                                     // when the caller grants them
//	})
//
// Descendants are covered because the confinement lives in the kernel
// mount/PID namespaces created by bubblewrap, not in the process's
// environment. Changing HOME or prompting the model cannot substitute for
// the system refusing the read.
//
// Failure is never silent: Argv and Available return an error that names
// the missing component (bubblewrap binary, user-namespace permission),
// what to check, and how to re-check. A caller must refuse an unprotected
// launch on any error instead of falling back to bare execution.
package fsbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Spec describes the complete filesystem view of one sandboxed launch.
// Every field is an explicit grant; paths left out are invisible to the
// sandboxed process and its descendants.
type Spec struct {
	// Dir is the working directory of the command. It is writable unless
	// ReadOnlyDir is set, in which case it is bound read-only and nothing
	// inside it may be granted as Writable. Dir must not be the home
	// directory: a whole-home grant would expose every private directory
	// the isolation exists to hide.
	Dir string
	// ReadOnlyDir binds Dir read-only instead of read-write.
	ReadOnlyDir bool
	// Writable lists additional writable host directories (for example the
	// managed TMPDIR, artifact dir and dependency caches of #1015). A path
	// nested inside a ReadOnly entry is allowed and wins: later binds
	// shadow earlier ones, so a read-only parent with a writable cache
	// subtree composes deterministically.
	Writable []string
	// ReadOnly lists additional read-only host directories or files (for
	// example authorized tools, dependency caches and identity
	// configuration files of #1015).
	ReadOnly []string
	// SystemRuntime adds the discovered default system runtime: the
	// existing directories among /usr, /bin, /sbin, /lib, /lib32, /lib64
	// and the necessary /etc runtime entries (dynamic loader cache and
	// configuration, name resolution, user/group tables, zone data, CA
	// trust). Nothing outside that closed list enters automatically.
	SystemRuntime bool
	// Hide masks paths with an empty tmpfs inside an otherwise exposed
	// directory: mount aliases and submounts of a bound directory are not
	// inherited unless listed, and a Hide entry keeps a nested mount (or a
	// sensitive subtree of an exposed tool directory) invisible even
	// though its parent is bound. Hide entries must lie strictly inside an
	// exposed directory and never inside or equal to a Writable path.
	Hide []string
	// Tmpfs creates synthetic empty writable directories in the sandbox
	// (for example /tmp). Each entry is a grant: write permission is not
	// expanded beyond this list, matching the earlier box where /tmp was
	// not writable.
	Tmpfs []string
}

// layout is the validated canonical path set of one Spec.
type layout struct {
	dir      string
	readOnly []bind // system, spec read-only, then dir when ReadOnlyDir
	writable []bind // dir first when writable, then spec writable
	hide     []string
	tmpfs    []string
}

// bind pairs a host path with its sandbox path (they differ when a system
// entry is reached through a host symlink such as merged-/usr /lib64).
type bind struct {
	host string
	box  string
}

// toolPath is the isolation executable; it is a variable so tests can prove
// the fail-closed diagnostics without uninstalling bubblewrap.
var toolPath = "/usr/bin/bwrap"

// Argv validates spec and wraps argv in the bubblewrap invocation that
// enforces it. An error means the boundary was not established and the
// command must not run; it names the failing path or component.
func Argv(argv []string, spec Spec) ([]string, error) {
	l, err := validate(spec)
	if err != nil {
		return nil, err
	}
	if err := checkTool(); err != nil {
		return nil, err
	}
	for i, a := range argv {
		if strings.IndexByte(a, 0) >= 0 {
			return nil, fmt.Errorf("fsbox: argv[%d] contains NUL", i)
		}
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, errors.New("fsbox: empty argv")
	}
	out := []string{
		toolPath,
		"--die-with-parent",
		"--unshare-pid",
		// Synthetic runtime root: nothing from the host is visible unless
		// bound below (Issue #1017).
		"--tmpfs", "/",
		// Synthetic device and process trees; the host mount table never
		// enters.
		"--proc", "/proc",
		"--dev", "/dev",
		"--tmpfs", "/dev/shm",
	}
	if !spec.hasTmpfs("/tmp") {
		// A read-only synthetic /tmp: it holds no host content and is not
		// writable, matching the earlier box where /tmp was part of the
		// read-only root (managed processes receive their writable TMPDIR
		// as an explicit grant of #1015). The directory must exist because
		// bubblewrap itself mounts a private tmpfs over /tmp before exec,
		// which is what keeps a nested sandbox launchable inside this one
		// (Issue #1017 nested isolation entry).
		out = append(out, "--perms", "0555", "--tmpfs", "/tmp")
	}
	for _, t := range l.tmpfs {
		out = append(out, "--tmpfs", t)
	}
	out = append(out, "--chdir", l.dir)
	for _, b := range l.readOnly {
		out = append(out, "--ro-bind", b.host, b.box)
	}
	for _, b := range l.writable {
		out = append(out, "--bind", b.host, b.box)
	}
	// Hide covers come last so a masked alias stays empty even inside a
	// bound directory.
	for _, h := range l.hide {
		out = append(out, "--tmpfs", h)
	}
	out = append(out, "--")
	return append(out, argv...), nil
}

func (s Spec) hasTmpfs(path string) bool {
	p := filepath.Clean(path)
	for _, t := range s.Tmpfs {
		if filepath.Clean(t) == p {
			return true
		}
	}
	return false
}

// validate turns spec into the canonical layout, failing closed on every
// path that is not an explicit, resolvable, disjoint grant.
func validate(spec Spec) (layout, error) {
	var l layout
	home := homeDir()

	if len(spec.Dir) == 0 || !filepath.IsAbs(spec.Dir) {
		return layout{}, fmt.Errorf("fsbox dir: path %q is not absolute", spec.Dir)
	}
	work, err := normalizeDir(spec.Dir)
	if err != nil {
		return layout{}, fmt.Errorf("fsbox dir: %w", err)
	}
	if home != "" && work == home {
		return layout{}, fmt.Errorf("fsbox dir: refusing to expose the home directory %q", home)
	}
	l.dir = work

	exposed := map[string]bool{} // sandbox paths visible (ro or rw)
	cover := func(b bind) {
		exposed[b.host] = true
		exposed[b.box] = true
	}

	for _, s := range spec.SystemRuntimeDirectories() {
		b, err := systemBind(s)
		if err != nil {
			return layout{}, err
		}
		l.readOnly = append(l.readOnly, b)
		cover(b)
	}
	for _, f := range systemRuntimeFiles {
		b, err := systemBind(f)
		if err != nil {
			return layout{}, err
		}
		l.readOnly = append(l.readOnly, b)
		cover(b)
	}

	seen := map[string]bool{}
	for i, w := range spec.Writable {
		p, err := normalizeDir(w)
		if err != nil {
			return layout{}, fmt.Errorf("fsbox writable[%d]: %w", i, err)
		}
		if err := rejectHomeAncestor(home, p, "fsbox writable"); err != nil {
			return layout{}, err
		}
		if seen[p] {
			return layout{}, fmt.Errorf("fsbox writable: %q listed twice", p)
		}
		seen[p] = true
		l.writable = append(l.writable, bind{p, p})
		cover(l.writable[len(l.writable)-1])
	}
	for i, r := range spec.ReadOnly {
		p, err := normalizePath(r)
		if err != nil {
			return layout{}, fmt.Errorf("fsbox read-only[%d]: %w", i, err)
		}
		if err := rejectHomeAncestor(home, p, "fsbox read-only"); err != nil {
			return layout{}, err
		}
		if seen[p] {
			return layout{}, fmt.Errorf("fsbox read-only: %q listed twice", p)
		}
		seen[p] = true
		l.readOnly = append(l.readOnly, bind{p, p})
		cover(l.readOnly[len(l.readOnly)-1])
	}

	if spec.ReadOnlyDir {
		l.readOnly = append(l.readOnly, bind{work, work})
		cover(l.readOnly[len(l.readOnly)-1])
	} else {
		l.writable = append([]bind{{work, work}}, l.writable...)
		cover(l.writable[0])
	}

	// The worktree keeps its role: a writable worktree must not swallow a
	// read-only entry, and nothing is writable inside a read-only worktree.
	for _, w := range spec.Writable {
		if spec.ReadOnlyDir && containsPath(work, normalize(w)) {
			return layout{}, fmt.Errorf("fsbox writable: %q lies inside read-only dir %q", w, work)
		}
	}
	if !spec.ReadOnlyDir {
		for _, r := range spec.ReadOnly {
			if containsPath(work, r) {
				return layout{}, fmt.Errorf("fsbox read-only: %q lies inside writable dir %q and would be overridden", r, work)
			}
		}
	}

	// Disjointness between writable and read-only grants. A read-only path
	// inside a writable one would be silently overridden by the later bind,
	// and the reverse direction is the documented writable-subtree case.
	// The worktree itself is handled above.
	for _, w := range l.writable {
		for _, r := range l.readOnly {
			if w.host == work || r.host == work {
				continue
			}
			if containsPath(w.host, r.host) {
				return layout{}, fmt.Errorf("fsbox read-only: %q lies inside writable %q and would be overridden", r.host, w.host)
			}
		}
	}

	for _, t := range spec.Tmpfs {
		if t == "" || !filepath.IsAbs(t) {
			return layout{}, fmt.Errorf("fsbox tmpfs: path %q is not absolute", t)
		}
		p := filepath.Clean(t)
		if p == "/" {
			return layout{}, errors.New("fsbox tmpfs: refusing to replace the synthetic root")
		}
		for _, b := range append(append([]bind{}, l.readOnly...), l.writable...) {
			if b.box == p {
				return layout{}, fmt.Errorf("fsbox tmpfs: %q collides with a bind", p)
			}
		}
		l.tmpfs = append(l.tmpfs, p)
	}
	for i, h := range spec.Hide {
		if h == "" || !filepath.IsAbs(h) {
			return layout{}, fmt.Errorf("fsbox hide[%d]: path %q is not absolute", i, h)
		}
		p := filepath.Clean(h)
		if p == "/" {
			return layout{}, errors.New("fsbox hide: refusing to mask the synthetic root")
		}
		if !insideExposed(exposed, p) {
			return layout{}, fmt.Errorf("fsbox hide: %q lies outside every exposed path", p)
		}
		for _, w := range l.writable {
			if containsPath(w.box, p) {
				return layout{}, fmt.Errorf("fsbox hide: %q lies inside writable %q", p, w.box)
			}
		}
		l.hide = append(l.hide, p)
	}
	return l, nil
}

// SystemRuntimeDirectories returns the default system runtime directories
// that exist on this host: /usr plus the compatibility links of a
// merged-/usr layout. Callers pass the result through Spec.SystemRuntime.
func (s Spec) SystemRuntimeDirectories() []string {
	if !s.SystemRuntime {
		return nil
	}
	var out []string
	for _, d := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64"} {
		if fi, err := os.Lstat(d); err == nil && (fi.Mode().IsDir() || fi.Mode()&os.ModeSymlink != 0) {
			out = append(out, d)
		}
	}
	return out
}

// systemRuntimeFiles is the closed list of /etc entries a managed process
// needs for dynamic linking, name resolution, user and group lookup, time
// zone handling and TLS trust. Individual entries instead of the /etc
// directory, so host credentials under /etc (shadow, ssh, deploy keys) stay
// invisible (Issue #1017).
var systemRuntimeFiles = []string{
	"/etc/ld.so.cache",
	"/etc/ld.so.conf",
	"/etc/ld.so.conf.d",
	"/etc/nsswitch.conf",
	"/etc/hosts",
	"/etc/resolv.conf",
	"/etc/gai.conf",
	"/etc/passwd",
	"/etc/group",
	"/etc/localtime",
	"/etc/mime.types",
	"/etc/ssl",
	// systemd-resolved's stub resolver directory: /etc/resolv.conf is a
	// symlink into it on stock Ubuntu, and a nested sandbox must be able to
	// resolve that source path again. No other /run subtree enters.
	"/run/systemd/resolve",
}

// systemBind turns one system runtime entry into a bind of its real target
// at its original sandbox path: merged-/usr symlinks such as /lib64 ->
// /usr/lib64 are bound as real directories at the name the dynamic loader
// expects. Entries that do not exist are skipped silently — the list is a
// superset across distributions.
func systemBind(p string) (bind, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return bind{}, fmt.Errorf("fsbox system runtime: %w", err)
	}
	real = filepath.Clean(real)
	if real == "/" {
		return bind{}, fmt.Errorf("fsbox system runtime: %q resolves to the host root", p)
	}
	return bind{real, p}, nil
}

// normalizeDir validates one directory grant: absolute, existing, a real
// directory, not the root, and reached without crossing a symlink so a
// path cannot stand in for a different directory.
func normalizeDir(p string) (string, error) {
	clean, err := normalizePath(p)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(clean)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("%q is not a directory", clean)
	}
	return clean, nil
}

// normalizePath validates one grant of either kind: absolute, existing, not
// the filesystem root, and reached without crossing a symlink.
func normalizePath(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return "", fmt.Errorf("path %q contains a control character", p)
		}
	}
	clean := filepath.Clean(p)
	if clean == "/" {
		return "", errors.New("refusing to expose the filesystem root")
	}
	if _, err := os.Lstat(clean); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", err
	}
	real = filepath.Clean(real)
	if real == "/" {
		return "", errors.New("refusing to expose the filesystem root")
	}
	if real != clean {
		return "", fmt.Errorf("path %q resolves through symlink to %q", clean, real)
	}
	return real, nil
}

// normalize cleans an already existence-checked path for prefix comparison.
func normalize(p string) string { return filepath.Clean(p) }

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" || h == "/" {
		return ""
	}
	return filepath.Clean(h)
}

// rejectHomeAncestor refuses a grant that is the home directory itself or an
// ancestor of it: binding such a path would expose every private directory
// under it. Grants nested inside the home (the workspace, managed caches)
// stay allowed — that is the ordinary shape of an authorized grant.
func rejectHomeAncestor(home, p, what string) error {
	if home != "" && (p == home || containsPath(p, home)) {
		return fmt.Errorf("%s: %q covers the home directory %q; split the grant to concrete paths", what, p, home)
	}
	return nil
}

// insideExposed reports whether p lies strictly inside one exposed path.
func insideExposed(exposed map[string]bool, p string) bool {
	for d := filepath.Dir(p); d != "/" && len(d) > 1; d = filepath.Dir(d) {
		if exposed[d] {
			return true
		}
	}
	return false
}

// containsPath reports whether child equals parent or lies inside it. Both
// paths must already be cleaned.
func containsPath(parent, child string) bool {
	if parent == child {
		return true
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}
