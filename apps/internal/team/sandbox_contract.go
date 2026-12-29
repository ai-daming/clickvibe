package team

// Exported sandbox-boundary contracts for sibling packages (#1021): the
// canonical directory resolution and the managed-release write guard are
// the Team sandbox's own logic, exposed so every execution entry (team
// checks, runner platform verification) validates a managed tool release
// against exactly the paths and writable set the sandbox will bind — the
// boundary is never re-implemented per entry.

// NormalizeSandboxDir resolves one directory the same way the sandbox
// does: standard macOS root aliases resolved, every other symlink refused,
// and the result is a real directory. It is the canonical form both the
// release-path inspection and the write guard compare against.
func NormalizeSandboxDir(p string) (string, error) {
	return normalizeSandboxDir(p)
}

// CheckReleaseWritable refuses when a canonical managed release directory
// is covered by, or covers, any writable directory the sandbox will bind
// for this exact argv/worktree/writable set. A command whose toolchain
// release lies inside a task-writable directory never starts.
func CheckReleaseWritable(argv []string, wt string, writable []string, release string) error {
	return checkReleaseWritable(argv, wt, writable, release)
}
