//go:build linux

package procenv

// Shared Linux sandbox read-grant resolution (#1017). The platform sandbox
// (apps/internal/fsbox) enforces an explicit mount set; this file turns the
// trusted #1015 launch inputs — the controlled tool PATH, one explicitly
// selected executable, independently authorized installation roots and the
// already-filtered TLS trust variables — into validated read-only mounts.
// Nothing is enumerated from the worktree, mutable session state or a
// caller-supplied environment path: only an explicitly named path, its
// symlink chain and the verified layout of a dedicated tool/package root
// are resolved.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SandboxMount is one read-only host path exposed into the Linux sandbox.
// Host is the canonical existing host file or directory; Box is the path
// inside the sandbox. Host and Box are equal for ordinary grants and differ
// only for a trusted path alias or an exact resolved symlink spelling that
// must stay usable by descendants.
type SandboxMount struct {
	Host string
	Box  string
	// Optional marks an exact executable file grant discovered
	// opportunistically from a trusted PATH directory. It is skipped if the
	// entry vanishes during launch; explicit grants, verified companion
	// roots and the selected executable stay required.
	Optional bool
}

// LinuxTool is the resolved result for one trusted-selected executable and
// the trusted controlled tool directories. Executable is the path to place
// in the sandboxed argv[0] (the alias spelling when it stays resolvable,
// otherwise the real target). Mounts already include the selected tool,
// verified companion roots of executable aliases in trusted PATH directories
// and any explicitly authorized installation roots. Links are sandbox-only
// symlinks for exact executable entries: the link box path points at the
// canonical real file, which every link target covers — a launcher reached
// through a symlink keeps its real path and package context once the
// sandbox resolves the link (a flat bind of the file would lose it).
type LinuxTool struct {
	Executable     string
	RealExecutable string
	InstallRoots   []string
	Mounts         []SandboxMount
	Links          []SandboxLink
}

// SandboxLink is one sandbox-visible symlink: Link is the new sandbox path
// (never a host path) and Target the sandbox path of an already covered
// file it resolves to.
type SandboxLink struct {
	Link   string
	Target string
	// Optional marks a link derived from an opportunistic PATH exact entry:
	// if its target grant is also optional and vanished, the link is omitted.
	Optional bool
}

// LinuxExactMounts validates explicitly trusted exact host paths (an
// installation directory, a profile link target recorded by provisioning, a
// shared Git object directory or a TLS certificate) into read-only mounts.
// A symlink keeps its original absolute spelling as Box while Host is the
// resolved target; a real path uses Host == Box. Directories are never
// enumerated and every invalid path fails closed with its name.
func LinuxExactMounts(paths []string) ([]SandboxMount, error) {
	mb := newMountBuilder()
	for i, raw := range paths {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		clean, err := linuxCleanAbsolute(raw)
		if err != nil {
			return nil, fmt.Errorf("linux exact mount[%d]: %w", i, err)
		}
		real, fi, _, err := linuxResolve(clean)
		if err != nil {
			return nil, fmt.Errorf("linux exact mount[%d] %q: %w", i, clean, err)
		}
		if err := linuxRejectBroad(real, "linux exact mount"); err != nil {
			return nil, err
		}
		if err := linuxRejectBroad(clean, "linux exact mount"); err != nil {
			return nil, err
		}
		if err := mb.add(real, clean, fi.IsDir()); err != nil {
			return nil, fmt.Errorf("linux exact mount[%d] %q: %w", i, clean, err)
		}
	}
	return mb.mounts(), nil
}

// LinuxTLSMounts returns exact read-only mounts for the TLS trust variables
// that procenv's closed allowlist already carried into the managed
// environment (SSL_CERT_FILE, SSL_CERT_DIR, CURL_CA_BUNDLE,
// REQUESTS_CA_BUNDLE, NODE_EXTRA_CA_CERTS). Only an existing configured path
// is granted; a symlink keeps its configured spelling as Box and its real
// target as Host. A missing or relative value grants nothing and an existing
// path covering the home directory or root fails closed.
func LinuxTLSMounts(env []string) ([]SandboxMount, error) {
	mb := newMountBuilder()
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok || !certEnv[normalizedKey(key)] {
			continue
		}
		values := []string{value}
		if normalizedKey(key) == "SSL_CERT_DIR" {
			values = filepath.SplitList(value)
		}
		for _, raw := range values {
			raw = strings.TrimSpace(raw)
			if raw == "" || !filepath.IsAbs(raw) || hasControlChar(raw) {
				continue
			}
			clean := filepath.Clean(raw)
			if clean == string(filepath.Separator) {
				return nil, fmt.Errorf("linux tls %s: refusing the filesystem root", key)
			}
			if _, err := os.Lstat(clean); err != nil {
				continue
			}
			real, fi, _, err := linuxResolve(clean)
			if err != nil {
				return nil, fmt.Errorf("linux tls %s %q: %w", key, clean, err)
			}
			if err := linuxRejectBroad(real, "linux tls "+key); err != nil {
				return nil, err
			}
			if err := linuxRejectBroad(clean, "linux tls "+key); err != nil {
				return nil, err
			}
			if err := mb.add(real, clean, fi.IsDir()); err != nil {
				return nil, fmt.Errorf("linux tls %s %q: %w", key, clean, err)
			}
		}
	}
	return mb.mounts(), nil
}

// mountBuilder keeps the deduplicated read-only mount set and refuses a
// mount nested inside an already bound read-only host directory (bubblewrap
// would have to create a mountpoint on a read-only bind) unless the new
// directory mount supersedes a narrower previous entry.
type mountBuilder struct {
	list   []SandboxMount
	dir    map[string]bool
	shape  map[string]bool // key -> host is dir
	byBox  map[string]string
	links  []SandboxLink
	byLink map[string]string
	// broken records alias spellings whose sandbox path is already exposed
	// by a directory bind but does not resolve to the granted file inside
	// the bound tree: the entry is skipped independently in the PATH scan
	// (unrelated PATH entries never fail an ordinary launch) but must fail
	// closed when it is the explicitly selected tool.
	broken map[string]string
}

func newMountBuilder() *mountBuilder {
	return &mountBuilder{dir: map[string]bool{}, shape: map[string]bool{}, byBox: map[string]string{}, byLink: map[string]string{}, broken: map[string]string{}}
}

func mountKey(host, box string) string { return host + "\x00" + box }

func (m *mountBuilder) add(host, box string, isDir bool) error {
	return m.addMode(host, box, isDir, false)
}

func (m *mountBuilder) addMode(host, box string, isDir, optional bool) error {
	if host == "" || box == "" {
		return fmt.Errorf("empty mount path")
	}
	key := mountKey(host, box)
	if existing, ok := m.byBox[box]; ok {
		if existing == host {
			if !optional {
				for i := range m.list {
					if m.list[i].Host == host && m.list[i].Box == box {
						m.list[i].Optional = false
						break
					}
				}
			}
			return nil
		}
		return fmt.Errorf("sandbox path %q is already bound from %q", box, existing)
	}
	// A mount below a directory mount would require creating a mountpoint
	// inside a read-only host bind. The parent already exposes the same
	// host tree, so an identical-path child is simply omitted; a required
	// child still makes the covering directory required.
	for i, existing := range m.list {
		ekey := mountKey(existing.Host, existing.Box)
		if m.shape[ekey] && linuxPathContains(existing.Box, box) && existing.Box != box {
			if !optional {
				m.list[i].Optional = false
			}
			return nil
		}
	}
	// A wider directory mount supersedes earlier mounts that fall strictly
	// inside its box and host tree (only when both mappings share the same
	// relative paths, so an unrelated alias is never hidden). An
	// opportunistic directory never downgrades a required child: the
	// merged parent is required when it removed any required grant.
	if isDir {
		kept := m.list[:0]
		for _, existing := range m.list {
			if linuxPathContains(box, existing.Box) && existing.Box != box &&
				linuxPathContains(host, existing.Host) &&
				strings.TrimPrefix(existing.Box, box) == strings.TrimPrefix(existing.Host, host) {
				if !existing.Optional {
					optional = false
				}
				ekey := mountKey(existing.Host, existing.Box)
				delete(m.byBox, existing.Box)
				delete(m.shape, ekey)
				delete(m.dir, ekey)
				continue
			}
			kept = append(kept, existing)
		}
		m.list = kept
	}
	m.list = append(m.list, SandboxMount{Host: host, Box: box, Optional: optional})
	m.byBox[box] = host
	m.shape[key] = isDir
	if isDir {
		m.dir[key] = true
	}
	return nil
}

// require clears the optional mark from every grant covering box and from
// the sandbox link at box: the selected executable and anything it needs
// must stay fail-closed.
func (m *mountBuilder) require(box string) {
	for i := range m.list {
		existing := &m.list[i]
		key := mountKey(existing.Host, existing.Box)
		if existing.Box == box || (m.shape[key] && linuxPathContains(existing.Box, box)) {
			existing.Optional = false
		}
	}
	for i := range m.links {
		if m.links[i].Link == box {
			m.links[i].Optional = false
		}
	}
}

func (m *mountBuilder) covers(p string) bool {
	for _, existing := range m.list {
		key := mountKey(existing.Host, existing.Box)
		if p == existing.Box || (m.shape[key] && linuxPathContains(existing.Box, p)) {
			return true
		}
	}
	return false
}

// coveredByRequired reports whether p is exposed by a required grant.
func (m *mountBuilder) coveredByRequired(p string) bool {
	for _, existing := range m.list {
		if existing.Optional {
			continue
		}
		key := mountKey(existing.Host, existing.Box)
		if p == existing.Box || (m.shape[key] && linuxPathContains(existing.Box, p)) {
			return true
		}
	}
	return false
}

func (m *mountBuilder) hasRoot(root string) bool {
	return m.dir[mountKey(root, root)]
}

func (m *mountBuilder) mounts() []SandboxMount { return m.list }

func (m *mountBuilder) linksList() []SandboxLink { return m.links }

// addFile grants one exact executable entry. A file at a different sandbox
// spelling (a trusted PATH alias or resolved launcher name) becomes a
// sandbox-visible symlink to the canonical file, never a flat bind: a flat
// alias bind loses the launcher's real path, which Node and similar
// runtimes need for module/package resolution (Issue #1017 follow-up). The
// canonical file is granted exactly at its real path when no verified root
// already covers it; siblings stay invisible either way.
func (m *mountBuilder) addFile(host, box string) error {
	return m.addFileMode(host, box, false)
}

func (m *mountBuilder) addFileMode(host, box string, optional bool) error {
	if host == box {
		return m.addMode(host, box, false, optional)
	}
	if err := m.addMode(host, host, false, optional); err != nil {
		return err
	}
	// A directory bind that already covers the alias spelling exposes the
	// host's own entry at that sandbox path: creating the sandbox symlink
	// there is impossible (the bind's content exists, so bubblewrap dies
	// with "existing destination is ..."). When the bound entry resolves
	// to exactly the granted file, the bind already provides the alias and
	// the link is simply omitted; any other shape fails closed (Issue
	// #1017 hosted runner follow-up).
	if cover, ok := m.coveringDir(box); ok {
		real, rerr := filepath.EvalSymlinks(box)
		if rerr != nil || filepath.Clean(real) != host || !linuxPathContains(cover.Host, host) {
			resolved := "<unresolvable>"
			if rerr == nil {
				resolved = filepath.Clean(real)
			}
			reason := fmt.Sprintf("alias %q inside bound directory %q resolves to %q, not the granted tool %q inside the bound tree", box, cover.Box, resolved, host)
			m.broken[box] = reason
			return fmt.Errorf("linux tool entry: %s", reason)
		}
		return nil
	}
	// The link is only opportunistic when its canonical target is also
	// opportunistic; a target already backed by a required grant keeps a
	// required link.
	linkOptional := optional && !m.coveredByRequired(host)
	return m.linkMode(box, host, linkOptional)
}

// coveringDir returns the directory bind that already exposes p's sandbox
// path, the innermost one when several do.
func (m *mountBuilder) coveringDir(box string) (SandboxMount, bool) {
	best, found := SandboxMount{}, false
	for _, existing := range m.list {
		key := mountKey(existing.Host, existing.Box)
		if !m.shape[key] || existing.Box == box || !linuxPathContains(existing.Box, box) {
			continue
		}
		if !found || linuxPathContains(existing.Box, best.Box) {
			best, found = existing, true
		}
	}
	return best, found
}

// link records a sandbox-only symlink at link pointing to target. It fails
// closed when the sandbox path is already bound from a different file or
// already links elsewhere; a duplicate identical link is kept once.
func (m *mountBuilder) link(link, target string) error {
	return m.linkMode(link, target, false)
}

func (m *mountBuilder) linkMode(link, target string, optional bool) error {
	if link == "" || target == "" {
		return fmt.Errorf("empty sandbox link path")
	}
	if host, ok := m.byBox[link]; ok && host != target {
		return fmt.Errorf("sandbox path %q is already bound from %q", link, host)
	}
	if cur, ok := m.byLink[link]; ok {
		if cur == target {
			if !optional {
				for i := range m.links {
					if m.links[i].Link == link && m.links[i].Target == target {
						m.links[i].Optional = false
						break
					}
				}
			}
			return nil
		}
		return fmt.Errorf("sandbox path %q already links to %q", link, cur)
	}
	m.byLink[link] = target
	m.links = append(m.links, SandboxLink{Link: link, Target: target, Optional: optional})
	return nil
}

// linkTarget returns the canonical file an existing sandbox link points to.
func (m *mountBuilder) linkTarget(box string) string {
	return m.byLink[box]
}

// linuxCleanAbsolute validates an absolute, control-character-free path and
// refuses the filesystem root.
func linuxCleanAbsolute(p string) (string, error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q is not absolute", p)
	}
	if hasControlChar(p) {
		return "", fmt.Errorf("path %q contains a control character", p)
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return "", fmt.Errorf("refusing to expose the filesystem root")
	}
	return clean, nil
}

func hasControlChar(p string) bool {
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return true
		}
	}
	return false
}

func linuxHome() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" || h == string(filepath.Separator) {
		return ""
	}
	return filepath.Clean(h)
}

// linuxRejectBroad refuses the home directory, its ancestors and the mixed
// global roots below it. Dedicated versioned installs, packages and release
// trees nested inside ~/.local or ~/.codex stay allowed.
func linuxRejectBroad(p, what string) error {
	home := linuxHome()
	if home != "" && (p == home || linuxPathContains(p, home)) {
		return fmt.Errorf("%s: %q covers the home directory %q; split the grant to concrete paths", what, p, home)
	}
	if home != "" {
		for _, mixed := range []string{".local", ".local/lib", ".local/share", ".local/opt", ".codex", ".claude", ".config", ".cache"} {
			if p == filepath.Join(home, mixed) {
				return fmt.Errorf("%s: refusing broad mixed directory %q", what, p)
			}
		}
	}
	return nil
}

func linuxPathContains(parent, child string) bool {
	if parent == child {
		return true
	}
	return strings.HasPrefix(child, parent+string(filepath.Separator))
}

// linuxSystemRuntime reports whether p lies in the closed system runtime
// set shared with the sandbox layer (/usr, /bin, /sbin, /lib*). Those paths
// are already read-only in every managed sandbox, so no extra mount is
// emitted for them. /usr/local is explicitly outside the distribution
// runtime: fsbox masks it as a host-installed tree, so an authorized tool
// there needs its own narrow grant like any other tool directory.
func linuxSystemRuntime(p string) bool {
	if p == "/usr/local" || linuxPathContains("/usr/local", p) {
		return false
	}
	for _, root := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64"} {
		if p == root || linuxPathContains(root, p) {
			return true
		}
	}
	return false
}

// linuxLinkStep records one symlink resolution along a trusted selected path
// so the sandbox can keep both its alias spelling and its real target usable.
type linuxLinkStep struct {
	Link   string // path of the symlink itself
	Target string // immediate target after joining a relative link value
}

// linuxResolve resolves path component by component, recording every
// symlink encountered (including symlink directories inside a target path).
// It returns the final real path, its FileInfo and the link steps.
func linuxResolve(path string) (string, os.FileInfo, []linuxLinkStep, error) {
	cur := filepath.Clean(path)
	var steps []linuxLinkStep
	for depth := 0; depth < 40; depth++ {
		next, step, found, err := firstSymlink(cur)
		if err != nil {
			return "", nil, steps, err
		}
		if !found {
			fi, err := os.Stat(cur)
			if err != nil {
				return "", nil, steps, err
			}
			return cur, fi, steps, nil
		}
		steps = append(steps, step)
		next = filepath.Clean(next)
		if !filepath.IsAbs(next) {
			return "", nil, steps, fmt.Errorf("symlink %q has a non-absolute target", step.Link)
		}
		cur = next
	}
	return "", nil, steps, fmt.Errorf("too many symlink levels resolving %q", path)
}

// firstSymlink walks cur from the root and returns the path obtained by
// replacing the first symlink component with its target, plus the step.
func firstSymlink(cur string) (string, linuxLinkStep, bool, error) {
	parts := strings.Split(strings.TrimPrefix(cur, string(filepath.Separator)), string(filepath.Separator))
	prefix := string(filepath.Separator)
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next := filepath.Join(prefix, part)
		fi, err := os.Lstat(next)
		if err != nil {
			return "", linuxLinkStep{}, false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			raw, err := os.Readlink(next)
			if err != nil {
				return "", linuxLinkStep{}, false, err
			}
			target := raw
			if !filepath.IsAbs(target) {
				target = filepath.Join(prefix, target)
			}
			target = filepath.Clean(target)
			rebuilt := target
			if rest := parts[i+1:]; len(rest) > 0 {
				rebuilt = filepath.Join(append([]string{target}, rest...)...)
			}
			return rebuilt, linuxLinkStep{Link: next, Target: target}, true, nil
		}
		prefix = next
	}
	return cur, linuxLinkStep{}, false, nil
}

// executableFile reports whether p is a regular executable file.
func executableFile(p string) (bool, error) {
	fi, err := os.Stat(p)
	if err != nil {
		return false, err
	}
	if !fi.Mode().IsRegular() {
		return false, nil
	}
	return fi.Mode().Perm()&0o111 != 0, nil
}
