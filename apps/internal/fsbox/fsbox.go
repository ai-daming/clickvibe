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
//	    Tmpfs:         []string{"/scratch"}, // extra synthetic private dirs;
//	                                     // /tmp is always provided as the
//	                                     // writable task-private tmpfs
//	                                     // (Issue #1217)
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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Spec describes the complete filesystem view of one sandboxed launch.
// Every field is an explicit grant; paths left out are invisible to the
// sandboxed process and its descendants.
type Spec struct {
	// Overlay mounts a private writable view of a managed HOME.
	Overlay *Overlay

	// Dir is the working directory of the command. It is writable unless
	// ReadOnlyDir is set, in which case it is bound read-only and nothing
	// inside it may be granted as Writable. Dir must not be the home
	// directory or one of its ancestors: such a grant would expose every
	// private directory the isolation exists to hide.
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
	// configuration files of #1015). Every entry must resolve or the launch
	// fails closed.
	ReadOnly []string
	// OptionalReadOnly lists exact executable files discovered from a
	// trusted tool PATH. They compose like ReadOnly, but an entry that has
	// vanished (for example a build staging file removed by an atomic tool
	// update) is skipped instead of failing the launch. Explicit grants and
	// the selected executable stay in ReadOnly and fail closed.
	OptionalReadOnly []string
	// SystemRuntime adds the discovered default system runtime: the
	// existing directories among /usr, /bin, /sbin, /lib, /lib32, /lib64
	// and the necessary /etc runtime entries (dynamic loader cache and
	// configuration, name resolution, user/group tables, zone data, CA
	// trust). Nothing outside that closed list enters automatically; entries
	// absent on the current distribution are skipped. When false, no system
	// path enters at all — the caller must grant every runtime path it
	// needs. /usr/local and /etc/ssl/private are masked automatically
	// whenever their parent is bound (see internalHides).
	SystemRuntime bool
	// Hide masks paths with an empty tmpfs inside an otherwise exposed
	// directory: mount aliases and submounts of a bound directory are not
	// inherited unless listed, and a Hide entry keeps a nested mount (or a
	// sensitive subtree of an exposed tool directory) invisible even
	// though its parent is bound. Hide entries must lie strictly inside an
	// exposed directory and never inside or equal to a Writable path.
	// Bubblewrap binds are non-recursive: a real recursive bind alias or an
	// unauthorized submount inside a bound parent does not enter the
	// sandbox by itself (verified live, Issue #1017) — Hide is for masking
	// host-visible subtrees of a bound directory, and the internal masks
	// (/usr/local, /etc/ssl/private) are applied without any Hide entry.
	Hide []string
	// Tmpfs creates synthetic empty writable directories in the sandbox
	// (for example a scratch mount). /tmp is always provided as the writable
	// task-private tmpfs (Issue #1217) — a fresh per-launch mount placed
	// before every child bind, so a process that ignores TMPDIR and writes
	// /tmp directly stays inside its own task, invisible to the host /tmp
	// and to concurrent tasks — and need not be listed; an explicit entry
	// spells out the same mount and is deduplicated. Entries beyond /tmp
	// are grants: write permission is not expanded beyond this list and
	// the task-private /tmp.
	Tmpfs []string
	// Aliases bind a host path (a file or directory, reached without
	// crossing a symlink) at a different sandbox path — the primitive used
	// for trusted PATH aliases and exact resolved symlink targets: the
	// authorized real tool tree stays at its host path while the selected
	// alias name (for example the resolved launcher path its consumers
	// already use) also resolves inside the sandbox, for the launch and all
	// descendants. Host is validated like any read-only grant; Box must be
	// an absolute non-root path that does not collide with another bind or
	// tmpfs and is not covered by a Writable grant. Aliases are read-only
	// unless Writable is set; a writable alias is an alternate sandbox
	// pathname of an already approved Writable host directory — the host
	// must normalize to exactly one of the Spec.Writable entries, so the
	// alias never creates an independent write grant (the managed identity
	// home is pinned at a short box path so host path length never leaks
	// into the sandboxed environment, Issue #1017). A writable grant nested
	// inside an alias box composes like the read-only-parent case of
	// Writable; a read-only grant inside a writable alias fails closed,
	// because the writable box bind would override it.
	Aliases []Alias
	// Symlinks creates sandbox-visible symlinks (not binds) for authorized
	// canonical files: Link is the new sandbox path and Target the sandbox
	// path of a file that another grant already binds, so the target must be
	// covered by the validated bind set or validation fails closed. A link
	// grants nothing by itself — only an alias spelling of an already
	// authorized file — but unlike a flat bind it preserves the resolution
	// semantics of a launcher reached through a symlink: a process that
	// resolves its executable path (Node, python) sees the real path and
	// keeps its package/module context. Links are validated before the
	// final remount sequence and created after every bind, mask and
	// re-application, so a link inside a masked tree lands on the mask.
	Symlinks []Symlink
}

// Symlink pairs the sandbox path of one created link with the already
// covered sandbox path it points to. Neither path touches the host.
type Symlink struct {
	Link   string
	Target string
	// Optional marks a link derived from an opportunistic PATH grant; it is
	// omitted when its target grant is absent.
	Optional bool
}

// Alias pairs the authorized host path of one grant with the sandbox path
// it must appear at. Host is bound read-only unless Writable is set, in
// which case Host must be an existing directory and is bound read-write at
// the sandbox spelling.
type Alias struct {
	Host     string
	Box      string
	Writable bool
}

// layout is the validated canonical path set of one Spec.
type layout struct {
	dir          string
	readOnly     []bind    // system, spec read-only, then dir when ReadOnlyDir
	nSystemRO    int       // readOnly[:nSystemRO] are the system runtime binds
	writable     []bind    // dir first when writable, then spec writable
	symlinks     []Symlink // sandbox-visible links to already bound files
	hide         []string  // user Hide and mount masks, applied after all binds
	hideInternal []string  // /usr/local-style masks, applied right after the system binds so grants inside them can be created
	rebindRO     []bind    // authorized child grants re-applied after the masks
	rebindRW     []bind
	tmpfs        []string
}

// bind pairs a host path with its sandbox path (they differ when a system
// entry is reached through a host symlink such as merged-/usr /lib64).
type bind struct {
	host     string
	box      string
	optional bool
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
	if spec.Overlay != nil {
		if err := validateOverlay(*spec.Overlay, l); err != nil {
			return nil, err
		}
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
	// l.tmpfs holds the task-private /tmp (default or explicitly listed,
	// Issue #1217) and every other caller-granted tmpfs. They are mounted
	// here — before the working directory and every child bind — so a grant
	// nested under /tmp composes by shadowing a subtree of the private
	// tmpfs, never the reverse, and the writable /tmp keeps a nested
	// bubblewrap launchable (it mounts its own private /tmp over this one
	// before exec, Issue #1017 nested isolation entry).
	for _, t := range l.tmpfs {
		out = append(out, "--tmpfs", t)
	}
	out = append(out, "--chdir", l.dir)
	// System runtime binds first, then the internal runtime masks: a grant
	// strictly inside a masked tree (an authorized tool under /usr/local)
	// must have its destination created on the empty mask, not inside the
	// read-only bound parent.
	for _, b := range l.readOnly[:l.nSystemRO] {
		out = append(out, "--ro-bind", b.host, b.box)
	}
	for _, h := range l.hideInternal {
		out = append(out, "--tmpfs", h)
	}
	for _, b := range l.readOnly[l.nSystemRO:] {
		out = append(out, roBindFlag(b), b.host, b.box)
	}
	for _, b := range l.writable {
		out = append(out, "--bind", b.host, b.box)
	}
	// Hide covers come last so a masked alias stays empty even inside a
	// bound directory.
	for _, h := range l.hide {
		out = append(out, "--tmpfs", h)
	}
	// Authorized child grants inside a masked mounted tree are re-applied
	// after the mask: bubblewrap applies mounts in argv order, so the child
	// survives the mask of the mounted tree around it while the mount's
	// other content stays hidden (Issue #1017).
	for _, b := range l.rebindRO {
		out = append(out, roBindFlag(b), b.host, b.box)
	}
	for _, b := range l.rebindRW {
		out = append(out, "--bind", b.host, b.box)
	}
	if spec.Overlay != nil {
		out = appendOverlay(out, *spec.Overlay)
	}
	// Symlinks are created last, after every bind, mask and re-application,
	// so a link inside a masked tree lands on the mask and every target
	// path already exists in the sandbox.
	for _, s := range l.symlinks {
		out = append(out, "--symlink", s.Target, s.Link)
	}
	// Read-only finalization comes after every mount and after the symlink
	// assembly (symlinks are created on the still-writable synthetic root
	// and masks): the synthetic root and the empty masks must stay
	// default-mode while bubblewrap creates bind destination directories and
	// links inside them, and are remounted read-only once the mount tree is
	// complete (see finalize.go). The task-private /tmp keeps its own mount
	// flags: it is write authority (Issue #1217) and is never remounted.
	out = finalizeReadOnly(out, l)
	out = append(out, "--")
	return append(out, argv...), nil
}

func roBindFlag(b bind) string {
	if b.optional {
		return "--ro-bind-try"
	}
	return "--ro-bind"
}

// validate turns spec into the canonical layout, failing closed on every
// path that is not an explicit, resolvable, disjoint grant.
func validate(spec Spec) (layout, error) {
	l := layout{tmpfs: []string{"/tmp"}}
	home := homeDir()

	if len(spec.Dir) == 0 || !filepath.IsAbs(spec.Dir) {
		return layout{}, fmt.Errorf("fsbox dir: path %q is not absolute", spec.Dir)
	}
	work, err := normalizeDir(spec.Dir)
	if err != nil {
		return layout{}, fmt.Errorf("fsbox dir: %w", err)
	}
	// The work dir obeys the same rule as every other grant: it must not be
	// the home directory or an ancestor of it.
	if err := rejectHomeAncestor(home, work, "fsbox dir"); err != nil {
		return layout{}, err
	}
	l.dir = work

	exposed := map[string]bool{} // sandbox paths visible (ro or rw)
	cover := func(b bind) {
		exposed[b.host] = true
		exposed[b.box] = true
	}

	for _, s := range spec.SystemRuntimeDirectories() {
		b, ok, err := systemBind(s)
		if err != nil {
			return layout{}, err
		}
		if !ok {
			continue
		}
		l.readOnly = append(l.readOnly, b)
		cover(b)
	}
	if spec.SystemRuntime {
		for _, f := range systemRuntimeFiles {
			b, ok, err := systemBind(f)
			if err != nil {
				return layout{}, err
			}
			if !ok {
				continue // absent on this distribution: a closed superset list
			}
			l.readOnly = append(l.readOnly, b)
			cover(b)
		}
	}
	l.nSystemRO = len(l.readOnly)

	boxTaken := map[string]bool{} // sandbox paths already used by a bind
	dirBox := map[string]bool{}   // bind boxes that are directories (target cover checks)
	isDirPath := func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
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
		l.writable = append(l.writable, bind{host: p, box: p})
		cover(l.writable[len(l.writable)-1])
		dirBox[p] = true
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
		l.readOnly = append(l.readOnly, bind{host: p, box: p})
		cover(l.readOnly[len(l.readOnly)-1])
	}
	for i, r := range spec.OptionalReadOnly {
		clean, err := cleanPathShape(r)
		if err != nil {
			return layout{}, fmt.Errorf("fsbox optional read-only[%d]: %w", i, err)
		}
		if err := rejectHomeAncestor(home, clean, "fsbox optional read-only"); err != nil {
			return layout{}, err
		}
		p, ok, err := normalizeOptionalPath(clean)
		if err != nil {
			return layout{}, fmt.Errorf("fsbox optional read-only[%d]: %w", i, err)
		}
		if !ok || seen[p] {
			continue
		}
		seen[p] = true
		l.readOnly = append(l.readOnly, bind{host: p, box: p, optional: true})
		cover(l.readOnly[len(l.readOnly)-1])
	}
	for _, b := range l.readOnly {
		boxTaken[b.box] = true
		dirBox[b.box] = isDirPath(b.host)
	}
	for i, a := range spec.Aliases {
		var host string
		var herr error
		if a.Writable {
			host, herr = normalizeDir(a.Host)
		} else {
			host, herr = normalizePath(a.Host)
		}
		if herr != nil {
			return layout{}, fmt.Errorf("fsbox alias[%d] host: %w", i, herr)
		}
		if a.Writable {
			// A writable alias is never an independent grant: the host must
			// be exactly an already approved writable directory, and the
			// alias only adds a second sandbox pathname for it.
			approved := false
			for _, w := range spec.Writable {
				n, werr := normalizeDir(w)
				if werr != nil {
					continue
				}
				if n == host {
					approved = true
					break
				}
			}
			if !approved {
				return layout{}, fmt.Errorf("fsbox alias[%d]: writable host %q is not an approved writable grant", i, host)
			}
		}
		if err := rejectHomeAncestor(home, host, "fsbox alias host"); err != nil {
			return layout{}, err
		}
		if a.Box == "" || !filepath.IsAbs(a.Box) {
			return layout{}, fmt.Errorf("fsbox alias[%d]: box path %q is not absolute", i, a.Box)
		}
		box := filepath.Clean(a.Box)
		if box == "/" {
			return layout{}, errors.New("fsbox alias: refusing to bind at the sandbox root")
		}
		if box == "/tmp" {
			return layout{}, fmt.Errorf("fsbox alias[%d]: bind would shadow the task-private /tmp", i)
		}
		if boxTaken[box] {
			return layout{}, fmt.Errorf("fsbox alias[%d]: box path %q collides with another bind", i, box)
		}
		// An alias covered by write authority would be shadowed by the later
		// writable bind (worktree or grant) and must fail closed.
		if !spec.ReadOnlyDir && containsPath(work, box) {
			return layout{}, fmt.Errorf("fsbox alias[%d]: box path %q lies inside writable dir %q and would be overridden", i, box, work)
		}
		for _, w := range l.writable {
			if containsPath(w.box, box) {
				return layout{}, fmt.Errorf("fsbox alias[%d]: box path %q lies inside writable %q and would be overridden", i, box, w.box)
			}
		}
		boxTaken[box] = true
		dirBox[box] = isDirPath(host)
		b := bind{host: host, box: box}
		if a.Writable {
			l.writable = append(l.writable, b)
		} else {
			l.readOnly = append(l.readOnly, b)
		}
		cover(b)
	}

	if spec.ReadOnlyDir {
		l.readOnly = append(l.readOnly, bind{host: work, box: work})
		cover(l.readOnly[len(l.readOnly)-1])
	} else {
		l.writable = append([]bind{{host: work, box: work}}, l.writable...)
		cover(l.writable[0])
	}

	// Write authority never covers a read-only bind: writable binds are
	// applied after read-only ones, so a read-only path inside a writable
	// one would be silently turned writable — including a writable worktree
	// covering a system runtime entry or a read-only grant, and a writable
	// grant inside a read-only worktree. The allowed composition is the
	// reverse, documented direction: a writable bind nested inside a
	// read-only parent (Spec.Writable).
	for _, w := range l.writable {
		if spec.ReadOnlyDir && containsPath(work, w.host) {
			return layout{}, fmt.Errorf("fsbox writable: %q lies inside read-only dir %q", w.host, work)
		}
		for _, r := range l.readOnly {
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
		if p == "/tmp" {
			continue // The standard mount is already first, before any child mounts.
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

	// System runtime minimization, applied after every grant is validated:
	// a bound /usr is masked at /usr/local (host-installed tools, not
	// distribution runtime) and a bound /etc/ssl at /etc/ssl/private (host
	// TLS private keys). The mask is computed against every projected
	// destination that exposes the parent, so an aliased /usr is masked at
	// its aliased path too — one authoritative runtime boundary, not a
	// canonical-path special case (Issue #1017). An explicit grant that
	// covers the projected mask path replaces it; a grant strictly inside
	// the masked path (an authorized tool under /usr/local/bin, say) keeps
	// the mask and is re-applied after it, like a nested child grant under
	// a mounted tree. See internalHides.
	allBinds := append(append([]bind{}, l.readOnly...), l.writable...)
	writableSet := map[string]bool{}
	for _, b := range l.writable {
		writableSet[b.host+"\x00"+b.box] = true
	}
	if spec.SystemRuntime {
		for _, h := range internalHides {
			p := filepath.Clean(h)
			if !insideExposed(exposed, p) {
				continue
			}
			for _, b := range allBinds {
				if !containsPath(b.host, p) {
					continue // this bind does not expose the mask parent
				}
				proj := b.box + p[len(b.host):]
				covered := false
				for _, t := range l.tmpfs {
					if t == proj {
						covered = true
					}
				}
				for _, w := range l.writable {
					if containsPath(w.box, proj) {
						covered = true // write authority covering the mask path wins
					}
				}
				for _, r := range l.readOnly {
					if r.box == proj {
						covered = true // an explicit grant replaces the ambient mask
					}
				}
				if covered {
					continue
				}
				l.hideInternal = append(l.hideInternal, proj)
				for _, c := range allBinds {
					if c.box == proj || !containsPath(proj, c.box) {
						continue // not a grant strictly inside the masked path
					}
					dup := false
					for _, r := range l.rebindRO {
						if r.host == c.host && r.box == c.box {
							dup = true
							break
						}
					}
					for _, r := range l.rebindRW {
						if r.host == c.host && r.box == c.box {
							dup = true
							break
						}
					}
					if dup {
						continue
					}
					if writableSet[c.host+"\x00"+c.box] {
						l.rebindRW = append(l.rebindRW, c)
					} else {
						l.rebindRO = append(l.rebindRO, c)
					}
				}
			}
		}
	}

	// Mounted trees never enter through a bound parent: bubblewrap binds
	// are recursive (rbind), so every mount point the kernel reports under
	// a bound path is masked automatically with an empty tmpfs (recursive
	// bind aliases, unauthorized submounts); only an exact bind of the
	// mount root keeps the tree, and a grant strictly inside a mounted
	// tree is re-applied after the mask of its mounted parent. Mounts are
	// read once here; the mask set is part of the built argv, so a caller
	// that mounts into a granted path after building the argv must build a
	// fresh argv.
	mounts, err := mountPoints()
	if err != nil {
		return layout{}, fmt.Errorf("fsbox mount table: %w", err)
	}
	tmpfsSet := map[string]bool{}
	for _, t := range l.tmpfs {
		tmpfsSet[t] = true
	}
	hiddenSet := map[string]bool{}
	for _, h := range append(append([]string{}, l.hide...), l.hideInternal...) {
		hiddenSet[h] = true
	}
	allBinds = append(append([]bind{}, l.readOnly...), l.writable...)
	internalSet := map[string]bool{}
	for _, h := range l.hideInternal {
		internalSet[h] = true
	}
	// Grants are the non-system binds: they are bound after the internal
	// runtime masks and can replace a mask's content, so mounts under them
	// keep their dedicated masks (see dedupeMountMasks).
	grants := append([]bind{}, l.readOnly[l.nSystemRO:]...)
	grants = append(grants, l.writable...)
	masks, rebinds := mountMasks(mounts, allBinds, tmpfsSet, hiddenSet)
	// Nested mount points must not re-mask inside an already-masked
	// destination: deduplicate against the projected sandbox destinations,
	// keeping every mask a re-applied child grant or a covering grant
	// still needs. The re-applied grants recorded so far are the
	// internal-mask rebinds computed above; the mount rebinds deduplicate
	// alongside them.
	masks, rebinds = dedupeMountMasks(masks, rebinds, hiddenSet, internalSet, grants, l.rebindRO, l.rebindRW)
	if len(masks) > maxMountMasks {
		return layout{}, fmt.Errorf("fsbox mount table: %d mounted trees under bound paths exceed the %d-mask bound; narrow the grants", len(masks), maxMountMasks)
	}
	l.hide = append(l.hide, masks...)
	// A masked mounted tree must not take an authorized child grant with
	// it: rebinds are re-applied after the masks, read-only or writable as
	// the original grant was.
	for _, c := range rebinds {
		if writableSet[c.host+"\x00"+c.box] {
			l.rebindRW = append(l.rebindRW, c)
		} else {
			l.rebindRO = append(l.rebindRO, c)
		}
	}

	// Sandbox-visible symlinks: the link path is a new sandbox-only name
	// and the target must be covered by the validated bind set (including
	// re-applied child grants), otherwise the link would dangle and the
	// launcher it aliases would fail at exec or module resolution time.
	allBinds = append(append([]bind{}, l.readOnly...), l.writable...)
	allBinds = append(allBinds, append(append([]bind{}, l.rebindRO...), l.rebindRW...)...)
	for i, s := range spec.Symlinks {
		if s.Link == "" || !filepath.IsAbs(s.Link) {
			return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q is not absolute", i, s.Link)
		}
		link := filepath.Clean(s.Link)
		if link == "/" {
			return layout{}, errors.New("fsbox symlink: refusing the sandbox root")
		}
		for j, prev := range l.symlinks {
			if prev.Link == link {
				return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q already linked (symlink[%d])", i, link, j)
			}
		}
		if boxTaken[link] {
			return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q collides with a bind", i, link)
		}
		if containsPath(work, link) {
			return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q lies inside the work dir %q", i, link, work)
		}
		for _, w := range l.writable {
			if containsPath(w.box, link) {
				return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q lies inside writable %q", i, link, w.box)
			}
		}
		for _, t := range l.tmpfs {
			if t == link {
				return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q collides with a tmpfs", i, link)
			}
		}
		for j, prev := range l.symlinks {
			if prev.Link == link {
				return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q already linked (symlink[%d])", i, link, j)
			}
		}
		target := filepath.Clean(s.Target)
		if target == "/" || target == "" || !filepath.IsAbs(target) {
			return layout{}, fmt.Errorf("fsbox symlink[%d]: target path %q is not a usable absolute path", i, s.Target)
		}
		covered := false
		for _, b := range allBinds {
			if b.box == target || (dirBox[b.box] && containsPath(b.box, target)) {
				covered = true
				break
			}
		}
		if !covered {
			if s.Optional {
				continue
			}
			return layout{}, fmt.Errorf("fsbox symlink[%d]: target %q is not covered by any bind", i, target)
		}
		// A link path inside a bound directory already carries the host's
		// own entry: bubblewrap cannot create the sandbox link there (the
		// bind's content exists at that path, so the setup dies with
		// "existing destination is ..." — observed on runner images where a
		// host-installed tool prefix carries a relative alias symlink). When
		// the bound host entry resolves to exactly the approved target, the
		// bind already provides the identical link and the created one is
		// redundant — drop it. Any other shape (missing entry, resolution
		// elsewhere, resolution escaping the bind) fails closed so the launch
		// never silently rewrites an approved grant (Issue #1017).
		if !l.maskedAbove(link) {
			redundant := false
			for _, b := range allBinds {
				if b.box == link || !containsPath(b.box, link) || !isDirPath(b.host) {
					continue
				}
				hostLink := b.host + link[len(b.box):]
				real, err := filepath.EvalSymlinks(hostLink)
				if err != nil {
					return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q lies inside bound directory %q whose host entry does not resolve: %w", i, link, b.box, err)
				}
				real = filepath.Clean(real)
				if !containsPath(b.host, real) {
					return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q lies inside bound directory %q whose host entry resolves to %q outside it", i, link, b.box, real)
				}
				if expected := b.box + real[len(b.host):]; expected != target {
					return layout{}, fmt.Errorf("fsbox symlink[%d]: link path %q already exists inside bound directory %q resolving to %q, not the approved target %q", i, link, b.box, expected, target)
				}
				redundant = true
			}
			if redundant {
				continue
			}
		}
		l.symlinks = append(l.symlinks, Symlink{Link: link, Target: target, Optional: s.Optional})
	}
	return l, nil
}

// maskedAbove reports whether p lies at or under a synthetic mask (hide,
// internal hide or tmpfs): mounts are applied in argv order, so a mask that
// covers p replaces every bind content above it and a link created on the
// mask never collides with a bound host entry.
func (l layout) maskedAbove(p string) bool {
	for _, m := range l.hide {
		if containsPath(m, p) {
			return true
		}
	}
	for _, m := range l.hideInternal {
		if containsPath(m, p) {
			return true
		}
	}
	for _, m := range l.tmpfs {
		if m == "/tmp" {
			continue // Child binds are mounted on top of the standard tmpfs.
		}
		if containsPath(m, p) {
			return true
		}
	}
	return false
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
// expects. Entries that do not exist (or only as a dangling symlink) are
// skipped — the list is a closed superset across distributions; every other
// error fails closed.
func systemBind(p string) (bind, bool, error) {
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return bind{}, false, nil
		}
		return bind{}, false, fmt.Errorf("fsbox system runtime: %w", err)
	}
	real = filepath.Clean(real)
	if real == "/" {
		return bind{}, false, fmt.Errorf("fsbox system runtime: %q resolves to the host root", p)
	}
	return bind{host: real, box: p}, true, nil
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

// cleanPathShape validates the lexical shape shared by required and
// opportunistic grants: absolute, control-character-free, not the root.
func cleanPathShape(p string) (string, error) {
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
	if clean == "/tmp" {
		return "", errors.New("binding the host /tmp would shadow the task-private /tmp mount")
	}
	return clean, nil
}

// resolveNormalizedPath validates one lexically cleaned grant: existing,
// reaching the filesystem root only after a final check, and reached without
// crossing a symlink.
func resolveNormalizedPath(clean string) (string, error) {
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

// normalizePath validates one required grant.
func normalizePath(p string) (string, error) {
	clean, err := cleanPathShape(p)
	if err != nil {
		return "", err
	}
	return resolveNormalizedPath(clean)
}

// normalizeOptionalPath validates one opportunistic grant whose lexical
// shape was already checked. ok is false when the entry itself is absent (or
// a symlink to an absent target), which the caller skips; invalid shapes and
// other filesystem errors still fail closed.
func normalizeOptionalPath(clean string) (string, bool, error) {
	p, err := resolveNormalizedPath(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return clean, false, nil
		}
		return "", false, err
	}
	return p, true, nil
}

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
