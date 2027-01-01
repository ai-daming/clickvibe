// Issue #1198 wave 1: the Team side of the Runner→Team development-tool
// directory contract. The Runner freezes one immutable snapshot of the
// effective development-tool directories at dispatch time — the console's
// currently pushed toolchain entries first, in pushed order, then the
// Runner's local toolchain_paths declarations, in configured order — and
// hands it over with the job (Job.ToolchainDirs). Every newly-started Team
// reads the latest revision the Runner held at its dispatch.
//
// This wave delivers the data connection only: the snapshot is kept as
// handed over and exposed read-only for the shared tool selection that a
// later wave builds. It carries no probe results and no versions; tool
// enumeration, candidate selection, version validation, launch verification
// and sandbox access are explicitly out of scope here. AI CLI paths never
// appear in the snapshot.
package team

// toolchainDirs returns the run's frozen development-tool directories in
// the Runner's precedence order, or nil when the Runner supplied none (an
// older Runner, or no configured or pushed directories). The returned
// slice is a copy: a caller may never mutate the run's snapshot.
func (t *team) toolchainDirs() []string {
	if t.job.ToolchainDirs == nil || len(t.job.ToolchainDirs.Dirs) == 0 {
		return nil
	}
	out := make([]string, len(t.job.ToolchainDirs.Dirs))
	copy(out, t.job.ToolchainDirs.Dirs)
	return out
}

// toolchainDirsRevision reports the pushed-configuration revision the
// snapshot was taken under; 0 means only local declarations applied.
func (t *team) toolchainDirsRevision() int64 {
	if t.job.ToolchainDirs == nil {
		return 0
	}
	return t.job.ToolchainDirs.Revision
}
