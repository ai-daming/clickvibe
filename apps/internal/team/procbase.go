package team

import (
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/procenv"
)

// procControlledPath builds the controlled PATH every Team managed-process
// entry uses: the authorized absolute directories of the host PATH (relative,
// empty and working-directory entries are rejected so a repository checkout
// can never shadow a system tool). No managed tool directory is prepended
// today: the Runner locates configured tools by absolute path and installs
// nothing of its own, so there is no managed bin directory to authorize.
func procControlledPath() []string {
	return procControlledPathWith(nil)
}

// procControlledPathWith prepends extra verified service directories (for
// example the initialization entry's verified model CLI and runtime bin
// directories) to the controlled host PATH. The ambient PATH is never
// mutated; each caller receives its own composed environment.
func procControlledPathWith(extra []string) []string {
	return procenv.ControlledPath("", extra, filepath.SplitList(os.Getenv("PATH")))
}

// procBaseEnv is the allowlisted base environment shared by the Team's
// managed-process entry points (member model launch, project check, queue
// re-verification): locale, terminal, TLS trust, proxy (userinfo stripped)
// and Windows OS-discovery entries inherited from the host by explicit name,
// plus the controlled PATH. Everything else — HOME, TMPDIR, tool caches,
// CLI state, credentials, arbitrary host configuration — is left out; the
// caller appends exactly what its identity needs (managed HOME/TMPDIR from
// procenv.Prepare, authorized caches, CLI state). Git and other trusted
// helper commands keep the authorized host configuration through the
// existing scrubEnv boundary instead.
func procBaseEnv() []string {
	return procenv.BaseEnv(os.Environ(), procControlledPath())
}

// procBaseEnvWith is procBaseEnv with verified service directories prepended
// to the controlled PATH, used by the one-shot init role probe so it runs in
// the same service execution environment the startup command gives the
// service.
func procBaseEnvWith(extraPath []string) []string {
	return procenv.BaseEnv(os.Environ(), procControlledPathWith(extraPath))
}
