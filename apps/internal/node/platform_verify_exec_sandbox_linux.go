//go:build linux

package node

// Platform-verify Linux filesystem boundary (#1017): the acceptance command
// runs under the shared fsbox synthetic runtime root instead of the earlier
// whole-host read-only bind. Nothing from the host is visible unless
// granted: the attempt workspace is writable, the attempt's own scratch
// root (managed HOME/TMPDIR) is writable, the discovered system runtime is
// read-only, and the trusted tool grants come from the shared procenv
// resolver — exact authorized executable entries plus verified companion
// roots, never a wholesale PATH directory. /usr/local and /etc/ssl/private
// stay masked by fsbox; an authorized tool there receives its exact narrow
// grant, which fsbox re-applies after the mask.

import (
	"context"
	"fmt"
	"os"

	"github.com/ai-daming/clickvibe/apps/internal/fsbox"
	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// verifySandboxArgv is the single overlay-aware sandbox seam: a context
// carrying a prepared project HOME overlay (verifyHomeOverlayKey) builds
// the boundary with that overlay, so every stub and call site — including
// the behavioral isolation tests — exercises this one hook.
var verifySandboxArgv = func(ctx context.Context, argv []string, work string, writable, toolPath, readable []string) ([]string, error) {
	var overlay *fsbox.Overlay
	if o, ok := ctx.Value(verifyHomeOverlayKey{}).(*fsbox.Overlay); ok {
		overlay = o
	}
	return buildVerifySandboxArgv(argv, work, writable, toolPath, readable, overlay)
}

func buildVerifySandboxArgv(argv []string, work string, writable, toolPath, readable []string, overlay *fsbox.Overlay) ([]string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, fmt.Errorf("verify sandbox: empty argv")
	}
	// One shared enforcement decision with the Team preflight and the Intake
	// entry: fsbox.Available refuses the launch when bubblewrap accepts the
	// argv but the kernel leaves the read-only mounts inert (Issue #1017);
	// an ineffective boundary never starts the acceptance command.
	if err := fsbox.Available(); err != nil {
		return nil, fmt.Errorf("verify sandbox filesystem isolation unavailable: %w; the command must not run unprotected", err)
	}
	// The command's selected managed tools (#1021) carry their validated
	// release directories as explicit read grants; on Linux they enter the
	// boundary as independently authorized roots — validated and mounted
	// read-only as given, never inferred. Non-directory grants (exact host
	// entry files) are skipped: the selected executable itself is granted
	// through the same resolver below.
	var authorizedRoots []string
	for _, grant := range readable {
		if fi, err := os.Stat(grant); err == nil && fi.IsDir() {
			authorizedRoots = append(authorizedRoots, grant)
		}
	}
	tool, err := procenv.LinuxToolMounts(argv[0], work, toolPath, authorizedRoots, false)
	if err != nil {
		return nil, fmt.Errorf("verify sandbox tool grants: %w", err)
	}
	spec := fsbox.Spec{
		Dir:           work,
		Writable:      writable,
		SystemRuntime: true,
		Overlay:       overlay,
	}
	for _, m := range tool.Mounts {
		if m.Host == m.Box {
			if m.Optional {
				spec.OptionalReadOnly = append(spec.OptionalReadOnly, m.Host)
			} else {
				spec.ReadOnly = append(spec.ReadOnly, m.Host)
			}
			continue
		}
		spec.Aliases = append(spec.Aliases, fsbox.Alias{Host: m.Host, Box: m.Box})
	}
	for _, l := range tool.Links {
		spec.Symlinks = append(spec.Symlinks, fsbox.Symlink{Link: l.Link, Target: l.Target, Optional: l.Optional})
	}
	boxed := append([]string{tool.Executable}, argv[1:]...)
	return fsbox.Argv(boxed, spec)
}
