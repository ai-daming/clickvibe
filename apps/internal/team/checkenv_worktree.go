package team

// Worktree-side checkenv Reader (issue #1020 wave 2, Team half): exact,
// bounded, read-only access to the files of the current copy — the same
// worktree the formal local checks actually run in, so a re-verification,
// recovery run, synthesized candidate or an uncommitted copy is judged from
// its own files every time. No repository code is executed; the reader only
// reads bytes.

import (
	"github.com/ai-daming/clickvibe/apps/internal/checkenv"
)

// newWorktreeReader delegates to the shared bounded worktree Reader
// (issue #1021): one implementation serves the Team checks and the shared
// execution preparation, so the path-escape, symlink and truncation rules
// never diverge.
func newWorktreeReader(root string) checkenv.Reader {
	return checkenv.NewWorktreeReader(root)
}
