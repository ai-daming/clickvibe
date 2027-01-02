package procenv

// ToolPolicyError reports a deterministic trust-boundary refusal of the
// requested command's selected executable (Issue #1187 round 5): the tool
// policy rejected the request itself — an absolute executable outside the
// trusted tool directories, worktree and authorized roots, or one whose
// worktree resolution leaves the authorized boundary. Nothing of the
// command ran, but the refusal is decided entirely by the request, so an
// explicit replay under identical inputs can never succeed: the caller
// must report it as an explicit failed-before-start result, not as a
// replayable filesystem-isolation environment gap. Environmental failures
// of the same stage (resolution I/O, unusable mounts) keep ordinary errors.
type ToolPolicyError struct {
	Msg string
}

func (e *ToolPolicyError) Error() string { return e.Msg }
