package team

// Member sandbox startup (issue #1222): a member model session no longer
// discovers repository declarations or assembles managed tool families at
// startup. The member launch runs on the trusted toolchain PATH composed
// once per launch from the run's frozen development-tool directory
// snapshot (prepareToolchainEnv, #1220) and on the project managed HOME
// (#1216); every member shell command (cv_exec) reloads the live snapshot
// itself before it starts, so a stale launch-time PATH can never pin an
// outdated directory. What remains here is the shared launch scaffolding
// every member startup uses and the managed family order the shared
// configured-family detection iterates.

import (
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/toolenv"
)

// memberTmpDir is the member's private temporary directory (the additions'
// task-private wiring base).
func memberTmpDir(teamDir, id string) string {
	return filepath.Join(teamDir, "tmp", id)
}

// memberResolutionOrder fixes the managed family order the shared
// configured-family detection iterates: pnpm is resolved after Node so its
// supply pairing sees the selected runtime.
var memberResolutionOrder = []toolenv.Tool{toolenv.Go, toolenv.Node, toolenv.JDK, toolenv.Python, toolenv.Pnpm}
