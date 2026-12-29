//go:build linux

package intake

// Linux composition of the sandboxed production model entry (#1017). The
// tool and TLS grants come from the shared procenv resolvers (#1015
// semantics): LinuxToolMounts grants the trusted-selected executable, the
// exact executable entries discovered in the controlled tool PATH and only
// their verified companion roots — never a wholesale PATH directory — and
// LinuxTLSMounts grants the configured TLS trust paths. Intake keeps no
// local duplicate of that discovery.

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// argv wraps the resolved launch argv in the shared fsbox bubblewrap
// invocation. env is the managed model environment already composed by the
// caller; only its TLS trust variables are read here. An error means the
// isolation boundary was not established and the caller must refuse the
// launch instead of starting unprotected; the error names the missing
// component, what to check and how to re-check. Descendants are covered by
// the kernel mount/PID namespaces fsbox establishes; the loopback tool
// endpoint keeps working because the spec grants no network namespace
// change, and the intentional lock FDs are inherited through the bubblewrap
// exec unchanged.
func (s modelSandbox) argv(launchArgs []string, env []string) ([]string, error) {
	tool, err := procenv.LinuxToolMounts(s.exe, s.workDir, s.tools, nil, true)
	if err != nil {
		return nil, fmt.Errorf("intake sandbox tool grants: %w", err)
	}
	tls, err := procenv.LinuxTLSMounts(env)
	if err != nil {
		return nil, fmt.Errorf("intake sandbox TLS grants: %w", err)
	}
	spec := fsbox.Spec{SystemRuntime: true}
	writable := []string{s.dir}
	if s.workDir != s.dir {
		writable = append(writable, s.workDir)
	}
	if s.callDir != "" && s.callDir != s.dir {
		writable = append(writable, s.callDir)
	}
	if s.stateDir != "" {
		writable = append(writable, s.stateDir)
	}
	if s.tempRoot != "" {
		writable = append(writable, s.tempRoot)
	}
	writable = dedupePaths(writable)
	var readOnly, optionalReadOnly []string
	var aliases []fsbox.Alias
	// A mount whose host already lies inside one of the writable grants is
	// carried by that writable bind; fsbox refuses a read-only entry inside
	// a writable one, so the redundant entry is dropped rather than widened.
	covered := func(p string) bool {
		for _, w := range writable {
			if p == w || strings.HasPrefix(p, w+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	for _, m := range append(append([]procenv.SandboxMount{}, tool.Mounts...), tls...) {
		if covered(m.Host) || covered(m.Box) {
			continue
		}
		if m.Host == m.Box {
			if m.Optional {
				optionalReadOnly = append(optionalReadOnly, m.Host)
			} else {
				readOnly = append(readOnly, m.Host)
			}
			continue
		}
		aliases = append(aliases, fsbox.Alias{Host: m.Host, Box: m.Box, Optional: m.Optional})
	}
	// Sandbox-visible symlinks keep the trusted PATH spellings of symlinked
	// launchers resolvable without widening any bind (Node realpath and
	// package context stay intact).
	for _, l := range tool.Links {
		spec.Symlinks = append(spec.Symlinks, fsbox.Symlink{Link: l.Link, Target: l.Target, Optional: l.Optional})
	}
	// The private state directory links the selected identity's allowlisted
	// config entries into the ambient configuration; inside the sandbox the
	// link targets are visible only when granted, so each real target
	// enters as an explicit read-only grant — unless it is already inside a
	// writable grant, in which case the writable bind already carries it.
	readOnly = dedupePaths(append(readOnly, s.stateDirLinkTargets(writable)...))
	spec.Dir = s.workDir
	for _, w := range writable {
		if w != filepath.Clean(s.workDir) {
			spec.Writable = append(spec.Writable, w)
		}
	}
	spec.ReadOnly = readOnly
	spec.OptionalReadOnly = dedupePaths(optionalReadOnly)
	spec.Aliases = aliases
	// The shared resolver keeps the trusted alias spelling usable when it
	// stays resolvable inside the sandbox; otherwise the launch uses the
	// granted real target.
	// The launch shares the one enforcement decision of the Team preflight:
	// fsbox.Available proves on this host that bubblewrap launches the
	// payload and the kernel actually enforces the read-only boundary. A
	// runtime that accepts the argv but leaves the mounts inert must refuse
	// the launch here, not start with a silently absent boundary (Issue
	// #1017).
	if err := fsbox.Available(); err != nil {
		return nil, fmt.Errorf("intake filesystem isolation unavailable: %w; the launch must not proceed unprotected", err)
	}
	boxed := append([]string{tool.Executable}, launchArgs[1:]...)
	return fsbox.Argv(boxed, spec)
}
