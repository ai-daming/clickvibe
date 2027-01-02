//go:build linux

package team

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// fsboxToolPath is the isolation executable the Team wrapper checks and
// names. Production uses bubblewrap; tests replace it with a transparent
// stand-in or a missing path to exercise the fail-closed/recovery contract.
var fsboxToolPath = "/usr/bin/bwrap"

// sandboxArgv wraps argv in the shared Linux filesystem isolation primitive
// (fsbox) under a synthetic root. Every host path the command or its
// descendants may see is an explicit grant composed from trusted #1015
// inputs: the working copy and its existing writable directories, the
// selected tool and verified companion roots from the controlled PATH,
// recorded #1015 profile-link sources, trusted private-clone provenance, the
// selected TLS trust files and the system runtime. Unrelated host paths stay
// invisible.
func sandboxArgv(argv []string, dir string, writable []string) ([]string, error) {
	return sandboxArgvEnvReadOnly(context.Background(), argv, dir, writable, procBaseEnv(), false)
}

// SandboxArgvRead is the Linux read-grant form of SandboxArgv: readable adds
// entries the command may read but not write — a directory grants its
// recursive subpath, a regular file its exact real literal. On Linux these
// entries are only validated for the shared contract (absolute, existing,
// regular file or directory, not the filesystem root); they add no mounts of
// their own. linuxSandboxSpec builds a closed synthetic root from the trusted
// launch layout and explicit grants, so every sandboxed read comes from that
// constructed root, not from the readable list. An error means the boundary
// could not be established and the command must not run.
func SandboxArgvRead(argv []string, dir string, writable, readable []string) ([]string, error) {
	boxed, _, _, err := sandboxArgvCommandReadGrantReadOnly(context.Background(), argv, dir, writable, readable, procBaseEnv(), false)
	return boxed, err
}

func sandboxArgvReadOnly(argv []string, dir string, writable []string, readOnlyDir bool) ([]string, error) {
	return sandboxArgvEnvReadOnly(context.Background(), argv, dir, writable, procBaseEnv(), readOnlyDir)
}

func sandboxArgvEnvReadOnly(ctx context.Context, argv []string, dir string, writable, env []string, readOnlyDir bool) ([]string, error) {
	boxed, _, _, err := sandboxArgvCommandReadOnly(ctx, argv, dir, writable, env, readOnlyDir)
	return boxed, err
}

// sandboxArgvCommandReadGrantReadOnly matches sandboxArgvCommandReadOnly and
// additionally grants the launch's explicit read grants (#1016: the exact
// selected executable and, only for the trusted native-model entry, the
// identity configuration entries). readable is validated by
// sandboxPathsReadGrant like any other grant entry.
func sandboxArgvCommandReadGrantReadOnly(ctx context.Context, argv []string, dir string, writable, readable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	if err := linuxCheckSandboxToolPath(); err != nil {
		return nil, nil, nil, err
	}
	paths, err := sandboxPathsReadGrant(argv, dir, writable, readable, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	return sandboxArgvCommandSpec(ctx, argv, env, readOnlyDir, paths)
}

// sandboxArgvCommandReadOnly builds the bubblewrap prefix and returns the
// effective inner argv and the sandbox environment. A resolved absolute
// symlink executable whose alias path is not itself visible is invoked by
// its real target inside the sandbox; bare and checkout-relative spellings
// stay unchanged, so PATH lookup and existing argv[0] conventions keep
// working. The returned environment carries the box spellings of the
// sandbox (the managed identity home is pinned at its short box path), so
// it is the only environment the boxed command may receive.
func sandboxArgvCommandReadOnly(ctx context.Context, argv []string, dir string, writable, env []string, readOnlyDir bool) ([]string, []string, []string, error) {
	if err := linuxCheckSandboxToolPath(); err != nil {
		return nil, nil, nil, err
	}
	paths, err := sandboxPathsReadOnly(argv, dir, writable, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	return sandboxArgvCommandSpec(ctx, argv, env, readOnlyDir, paths)
}

// sandboxArgvCommandSpec boxes the validated layout into a bwrap prefix and
// returns the effective inner argv and the sandbox environment.
func sandboxArgvCommandSpec(ctx context.Context, argv []string, env []string, readOnlyDir bool, paths sandboxLayout) ([]string, []string, []string, error) {
	if env == nil {
		env = procBaseEnv()
	}
	spec, runArgv, boxedEnv, err := linuxSandboxSpec(ctx, argv, paths, env, readOnlyDir)
	if err != nil {
		return nil, nil, nil, err
	}
	boxed, err := fsbox.Argv(runArgv, spec)
	if err != nil {
		return nil, nil, nil, err
	}
	if fsboxToolPath != "/usr/bin/bwrap" {
		boxed[0] = fsboxToolPath
	}
	return boxed, runArgv, boxedEnv, nil
}

// linuxCheckSandboxToolPath keeps the Team test stand-in/refusal contract:
// the production path is validated by fsbox.Argv (with its full actionable
// diagnostics), while an injected path (stand-in or missing tool) is
// validated here before any command is built.
func linuxCheckSandboxToolPath() error {
	if fsboxToolPath == "/usr/bin/bwrap" {
		return nil
	}
	if err := checkSandboxExecutable(fsboxToolPath); err != nil {
		return fmt.Errorf("%w; install bubblewrap (the bwrap binary, e.g. /usr/bin/bwrap), check /proc/sys/user/max_user_namespaces, kernel.unprivileged_userns_clone and any AppArmor restriction on unprivileged user namespaces, then re-run the launch; the command must not run without isolation", err)
	}
	return nil
}

// linuxPreflightOK caches only a successful real probe for the production
// tool path; a failure is never cached, so restoring the host condition makes
// the next attempt re-probe and run normally.
var linuxPreflightOK atomic.Bool

// sandboxPreflight proves the real isolation primitive can run on this host
// before a top-level entry starts work, producing the actionable
// component/permission/re-check diagnostic instead of a mid-run failure. The
// injected test stand-in skips the real probe.
func sandboxPreflight() error {
	if fsboxToolPath != "/usr/bin/bwrap" {
		return linuxCheckSandboxToolPath()
	}
	if linuxPreflightOK.Load() {
		return nil
	}
	if err := fsbox.Available(); err != nil {
		return err
	}
	linuxPreflightOK.Store(true)
	return nil
}

// linuxSystemRuntimePath reports whether p is already part of the closed
// system runtime the sandbox binds automatically.
func linuxSystemRuntimePath(p string) bool {
	if p == "/usr/local" || containsPath("/usr/local", p) {
		return false
	}
	for _, root := range []string{"/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64"} {
		if p == root || containsPath(root, p) {
			return true
		}
	}
	return false
}

func linuxEnvToolPath(env []string) []string {
	raw := ""
	found := false
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && envKey(k) == "PATH" {
			raw, found = v, true
		}
	}
	if !found || raw == "" {
		return procControlledPath()
	}
	return filepath.SplitList(raw)
}

// linuxResolveSelection resolves argv[0] without trusting an unverified
// relative name: a bare command is looked up in the trusted controlled PATH
// only, a checkout-relative path is joined to the authorized worktree, and
// an absolute path stays as spelled (LinuxToolMounts decides whether that
// absolute selection is authorized).
func linuxResolveSelection(name, work string, toolPath []string) (string, error) {
	if name == "" {
		return "", errors.New("empty executable")
	}
	if filepath.IsAbs(name) {
		return filepath.Clean(name), nil
	}
	if strings.ContainsRune(name, '/') {
		return filepath.Clean(filepath.Join(work, name)), nil
	}
	p, err := procenv.ExecutableLookup(name, toolPath)
	if err != nil {
		return "", err
	}
	return p, nil
}

type linuxMount struct {
	host     string
	box      string
	dir      bool
	optional bool
}

// linuxSandboxSpec composes the complete fsbox Spec from the trusted launch
// inputs and returns the effective inner argv (possibly rewritten to the
// real target when an absolute alias spelling cannot be materialized).
func linuxSandboxSpec(ctx context.Context, argv []string, paths sandboxLayout, env []string, readOnlyDir bool) (fsbox.Spec, []string, []string, error) {
	if len(argv) == 0 {
		return fsbox.Spec{}, nil, nil, errors.New("sandbox: empty argv")
	}
	toolPath := linuxEnvToolPath(env)
	selected, err := linuxResolveSelection(argv[0], paths.dir, toolPath)
	if err != nil {
		return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: resolve selected executable: %w", err)
	}
	tool, err := procenv.LinuxToolMounts(selected, paths.dir, toolPath, trustedToolDirsFromContext(ctx), sandboxTrustedSelectionFromContext(ctx))
	if err != nil {
		return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}

	// Exact trusted grants: the trusted private-clone object directories
	// attached by the git boundary and the profile-link sources recorded by
	// the #1015 CLI provisioning step. Absent optional profile sources are
	// skipped individually; every other exact grant must resolve.
	exact := make([]string, 0, len(sandboxReadOnlyFromContext(ctx))+4)
	exact = append(exact, sandboxReadOnlyFromContext(ctx)...)
	// A private clone's trusted repository objects stay readable from the
	// clone itself, so Git inside the worktree (direct privateGit calls,
	// member shell commands and project checks) resolves shared objects.
	// Only provenance recorded from the trusted clone source contributes.
	exact = append(exact, trustedCloneObjectDirs(paths.dir)...)
	for _, src := range trustedCLIStateReadOnly(env) {
		if _, serr := os.Lstat(src); serr == nil {
			exact = append(exact, src)
		}
	}
	var mounts []linuxMount
	if len(exact) > 0 {
		ms, merr := procenv.LinuxExactMounts(exact)
		if merr != nil {
			return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: %w", merr)
		}
		for _, m := range ms {
			mounts = append(mounts, linuxMount{host: m.Host, box: m.Box, dir: linuxIsDir(m.Host), optional: m.Optional})
		}
	}
	tlsMounts, err := procenv.LinuxTLSMounts(env)
	if err != nil {
		return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	for _, m := range tlsMounts {
		mounts = append(mounts, linuxMount{host: m.Host, box: m.Box, dir: linuxIsDir(m.Host), optional: m.Optional})
	}
	for _, m := range tool.Mounts {
		mounts = append(mounts, linuxMount{host: m.Host, box: m.Box, dir: linuxIsDir(m.Host), optional: m.Optional})
	}

	writable := paths.writable
	var extras []string
	if !readOnlyDir && len(writable) > 0 && writable[0] == paths.dir {
		extras = append(extras, writable[1:]...)
	} else {
		extras = append(extras, writable...)
	}
	coveredByWritable := func(box string) bool {
		if containsPath(paths.dir, box) {
			return true // the worktree itself is already bound (rw or ro)
		}
		for _, w := range extras {
			if containsPath(w, box) {
				return true
			}
		}
		return false
	}
	merged, err := linuxMergeMounts(mounts, coveredByWritable)
	if err != nil {
		return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: %w", err)
	}
	// A required link (the selected executable's alias spelling) must not
	// depend on an opportunistic target grant: promote any covering grant so
	// a vanished target fails closed instead of skipping the launch entry.
	linuxPromoteRequiredLinkTargets(paths.dir, extras, merged, tool.Links)
	spec := fsbox.Spec{
		Dir:           paths.dir,
		ReadOnlyDir:   readOnlyDir,
		Writable:      extras,
		SystemRuntime: true,
	}
	exactBoxes := map[string]string{}
	for _, m := range merged {
		if m.host == m.box {
			if m.optional {
				spec.OptionalReadOnly = append(spec.OptionalReadOnly, m.host)
			} else {
				spec.ReadOnly = append(spec.ReadOnly, m.host)
			}
		} else {
			spec.Aliases = append(spec.Aliases, fsbox.Alias{Host: m.host, Box: m.box})
		}
		exactBoxes[m.box] = m.host
	}
	// Sandbox-visible symlinks preserve the trusted PATH/launcher spelling
	// for Node/package resolution. Only links whose target is already
	// visible through the final bind set are kept; links inside the writable
	// set are dropped because the host bind already carries the same entry.
	visible := func(box string) bool {
		if containsPath(paths.dir, box) {
			return true
		}
		if linuxSystemRuntimePath(box) {
			return true
		}
		for _, w := range extras {
			if containsPath(w, box) {
				return true
			}
		}
		for _, m := range merged {
			if m.box == box || (m.dir && containsPath(m.box, box)) {
				return true
			}
		}
		return false
	}
	seenLinks := map[string]string{}
	for _, l := range tool.Links {
		if l.Link == "" || l.Target == "" {
			continue
		}
		link := filepath.Clean(l.Link)
		target := filepath.Clean(l.Target)
		if coveredByWritable(link) {
			continue
		}
		if prev, ok := seenLinks[link]; ok {
			if prev != target {
				return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: sandbox link %q has conflicting targets %q and %q", link, prev, target)
			}
			continue
		}
		if host, ok := exactBoxes[link]; ok {
			if host == target || host == "" {
				continue
			}
			// An existing bind already owns this sandbox path; fail closed
			// instead of silently overriding it with a link.
			return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: sandbox link %q collides with an existing grant", link)
		}
		if !visible(target) {
			if l.Optional {
				continue
			}
			return fsbox.Spec{}, nil, nil, fmt.Errorf("filesystem isolation: sandbox link %q target %q is not covered by the approved grants", link, target)
		}
		seenLinks[link] = target
		spec.Symlinks = append(spec.Symlinks, fsbox.Symlink{Link: link, Target: target, Optional: linuxSymlinkOptional(l, paths.dir, extras, merged, target)})
	}
	runArgv := append([]string(nil), argv...)
	if filepath.IsAbs(argv[0]) && tool.Executable != "" && tool.Executable != argv[0] {
		runArgv[0] = tool.Executable
	}
	boxedEnv, err := boxHomeAlias(env, &spec, readOnlyDir)
	if err != nil {
		return fsbox.Spec{}, nil, nil, err
	}
	applySandboxHomeOverlay(ctx, &spec)
	return spec, runArgv, boxedEnv, nil
}

// boxHomeAlias pins the managed identity home at a short sandbox spelling
// and rewrites the environment onto it. Host paths of a managed run sit
// under the Runner's runtime directory, so the absolute home path is as
// long as the surrounding runtime layout; a home path long enough to push
// a tool's derived path (curl's ~/.ssh/known_hosts probe, for one) past an
// internal fixed bound makes the tool fail inside a perfectly valid
// boundary (Ubuntu curl 8.18 exits 100, "a value or data field grew larger
// than allowed", once the home-derived candidate path reaches 256 bytes).
// The writable box alias exposes the same home content at a short sandbox
// path. Only authoritative managed path values are rewritten onto it: a
// value that is the home or a managed path under it (HOME, USERPROFILE,
// the XDG directories, CLI-state roots) and the structured JVM -Duser.home
// token — never unrelated values or auth/config payloads. The grants stay
// at their host paths; the alias only adds a short pathname for the home
// the launch already approved as writable, and the environment the boxed
// command receives is the only thing that changes. A launch without a
// usable HOME entry, a read-only role, or a home that is not an approved
// writable grant (including the runner's own home, which the boundary
// exists to hide) keeps the host spellings and the existing fail-closed
// validation governs it.
func boxHomeAlias(env []string, spec *fsbox.Spec, readOnlyDir bool) ([]string, error) {
	var home string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok && v != "" {
			home = filepath.Clean(v)
			break
		}
	}
	if home == "" || !filepath.IsAbs(home) || home == "/" || readOnlyDir {
		return env, nil
	}
	// The alias is an alternate pathname of an already approved writable
	// grant, never an independent write authority.
	approved := false
	for _, w := range spec.Writable {
		if filepath.Clean(w) == home {
			approved = true
			break
		}
	}
	if !approved {
		return env, nil
	}
	// Never alias the runner's own home directory (or an ancestor of it):
	// that home is exactly what the boundary exists to hide, and fsbox
	// refuses such a grant; the launch keeps the host spellings so the
	// existing fail-closed validation governs it.
	if own, err := os.UserHomeDir(); err == nil && own != "" {
		own = filepath.Clean(own)
		if own == home || strings.HasPrefix(own, home+string(filepath.Separator)) {
			return env, nil
		}
	}
	fi, err := os.Stat(home)
	if err != nil || !fi.IsDir() {
		return env, nil
	}
	box := filepath.Join("/home", boxHomeName(filepath.Base(home)))
	spec.Aliases = append(spec.Aliases, fsbox.Alias{Host: home, Box: box, Writable: true})
	boxed := make([]string, len(env))
	for i, kv := range env {
		boxed[i] = rewriteBoxHomeValue(kv, home, box)
	}
	return boxed, nil
}

// rewriteBoxHomeValue rewrites one KEY=VALUE entry onto the box spelling:
// a value that is the managed home or a managed path under it gets its
// prefix replaced, and the JVM -Duser.home token inside JAVA_TOOL_OPTIONS
// is rewritten structurally. Every other value passes through untouched.
func rewriteBoxHomeValue(kv, home, box string) string {
	key, v, ok := strings.Cut(kv, "=")
	if !ok {
		return kv
	}
	if v == home || strings.HasPrefix(v, home+string(filepath.Separator)) {
		return key + "=" + box + strings.TrimPrefix(v, home)
	}
	if key == "JAVA_TOOL_OPTIONS" && strings.Contains(v, `-Duser.home="`+home+`"`) {
		return key + "=" + strings.Replace(v, `-Duser.home="`+home+`"`, `-Duser.home="`+box+`"`, 1)
	}
	return kv
}

func linuxIsDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// linuxLinkTargetRequired reports whether target is already exposed by a
// required grant: the worktree, a writable extra, the system runtime or a
// non-optional merged mount (exact or directory).
func linuxLinkTargetRequired(dir string, extras []string, merged []linuxMount, target string) bool {
	if containsPath(dir, target) || linuxSystemRuntimePath(target) {
		return true
	}
	for _, w := range extras {
		if containsPath(w, target) {
			return true
		}
	}
	for _, m := range merged {
		if m.optional {
			continue
		}
		if m.box == target || (m.dir && containsPath(m.box, target)) {
			return true
		}
	}
	return false
}

// linuxPromoteRequiredLinkTargets promotes every merged mount covering the
// target of a required link to required, so a required entry never becomes
// skippable through opportunistic grant propagation.
func linuxPromoteRequiredLinkTargets(dir string, extras []string, merged []linuxMount, links []procenv.SandboxLink) {
	for _, l := range links {
		if l.Optional || l.Link == "" || l.Target == "" {
			continue
		}
		target := filepath.Clean(l.Target)
		if linuxLinkTargetRequired(dir, extras, merged, target) {
			continue
		}
		for i := range merged {
			if merged[i].box == target || (merged[i].dir && containsPath(merged[i].box, target)) {
				merged[i].optional = false
			}
		}
	}
}

// linuxSymlinkOptional marks a link optional only when the link itself is an
// opportunistic PATH-derived link and its target has no required grant.
func linuxSymlinkOptional(l procenv.SandboxLink, dir string, extras []string, merged []linuxMount, target string) bool {
	return l.Optional && !linuxLinkTargetRequired(dir, extras, merged, target)
}

// linuxMergeMounts deduplicates trusted read-only mounts, omits entries the
// worktree or a writable grant already exposes (including their writable
// nested shadows), and skips paths covered by the system runtime. A
// directory mount supersedes narrower mounts that share its host/box
// relative layout so no mountpoint is created on a read-only bind; a
// required grant always keeps the merged mount required in either order; a
// real conflict on the same box path fails closed.
func linuxMergeMounts(mounts []linuxMount, coveredByWritable func(string) bool) ([]linuxMount, error) {
	var out []linuxMount
	findBox := func(box string) int {
		for i := range out {
			if out[i].box == box {
				return i
			}
		}
		return -1
	}
	for _, m := range mounts {
		if m.host == "" || m.box == "" {
			continue
		}
		if coveredByWritable(m.box) {
			continue
		}
		if m.host == m.box && linuxSystemRuntimePath(m.box) {
			continue
		}
		if i := findBox(m.box); i >= 0 {
			if out[i].host != m.host {
				return nil, fmt.Errorf("sandbox box path %q is bound from two hosts (%q and %q)", m.box, out[i].host, m.host)
			}
			if !m.optional {
				out[i].optional = false
			}
			continue
		}
		// Skip a child already visible through a bound directory with the
		// same relative layout; never mount inside a read-only directory bind.
		covered := false
		for i := range out {
			e := &out[i]
			if e.dir && containsPath(e.box, m.box) && containsPath(e.host, m.host) &&
				strings.TrimPrefix(m.box, e.box) == strings.TrimPrefix(m.host, e.host) {
				if !m.optional {
					e.optional = false
				}
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		// A wider directory mount supersedes earlier mounts that fall
		// strictly inside its box and host tree. Removing any required
		// child makes the merged parent required too.
		if m.dir {
			kept := out[:0]
			for _, e := range out {
				if containsPath(m.box, e.box) && containsPath(m.host, e.host) &&
					strings.TrimPrefix(e.box, m.box) == strings.TrimPrefix(e.host, m.host) {
					if !e.optional {
						m.optional = false
					}
					continue
				}
				kept = append(kept, e)
			}
			out = kept
		}
		out = append(out, m)
	}
	return out, nil
}

// validateSandboxWriteRoots: bubblewrap re-binds each writable path over the
// read-only root, and the platform contract keeps ancestor grants allowed,
// so no extra layout constraint applies beyond the shared validation.
func validateSandboxWriteRoots(sandboxLayout) error { return nil }

// expectedSandboxPath keeps the Linux normalizer identity: the standard
// Linux root has no /tmp or /var alias to resolve.
func expectedSandboxPath(clean string) (string, error) {
	return filepath.Clean(clean), nil
}

// expandSandboxAlias: the Linux root has no short-name aliases to expand.
func expandSandboxAlias(clean string) (string, error) {
	return clean, nil
}
