package protocol

// Issue #1198 wave 1: the Runner→Team development-tool directory contract.
// The Runner freezes, at dispatch time, one immutable snapshot of the
// development-tool directories (PathKindToolchain) currently in effect for
// this installation — the console's currently pushed configuration first,
// then the Runner's local toolchain_paths declarations — and hands it to the
// Team with the job. The snapshot is a data contract only: it names
// resolved directories in precedence order and never carries probe results,
// versions or AI CLI paths. Tool selection, verification and execution read
// it in later waves.

// ToolchainDirs is the immutable snapshot of the Runner's effective
// development-tool directories for one claim.
type ToolchainDirs struct {
	// Revision is the Server-issued revision of the pushed path
	// configuration the snapshot was taken under; 0 means no pushed
	// configuration was ever installed and only local declarations apply.
	// It lets a consumer tell which configuration generation it is reading;
	// the Runner re-decorates every claim at dispatch time, so a
	// newly-started Team always reads the latest revision.
	Revision int64 `json:"revision,omitempty"`
	// Dirs lists the resolved, absolute development-tool directories in
	// precedence order: the console's current entries first (their pushed
	// order), then the Runner's local declarations (their configured
	// order). A console update or clear rewrites only the console
	// entries; clearing the console never removes a local declaration.
	// Unresolvable declarations contribute nothing. AI CLI paths
	// (PathKindCLI) never appear here.
	Dirs []string `json:"dirs,omitempty"`
}
