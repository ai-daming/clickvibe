//go:build darwin

package intake

import (
	"fmt"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func init() { sandboxModelArgv = sandboxModelArgvDarwin }

// sandboxModelArgvDarwin wraps the normal independent model launch in the
// shared Darwin read-boundary profile (#1016): the call's existing writes
// (temp work directory, private CLI state) stay writable and the only
// explicit read grant is the fully resolved executable as an exact file —
// never its parent directory, an ambient PATH entry, or a duplicate of the
// sandbox's own dir argument; every other read under the personal home is
// system-denied — including for descendant processes.
//
// When the process cwd is the per-call temp dir itself (dir == workDir) the
// write grant on that dir already carries its read, so plain SandboxArgvRead
// grants no extra scope. Otherwise the conversation cwd is established via
// SandboxArgvReadOnly: it receives no write grant and the team validation
// fails closed if any writable grant lies inside it — the disjointness of
// the cwd against the call's writes is checked, not assumed.
//
// A construction error here means the isolation could not be built and the
// model must not start. Recovery re-uses the same normal entry once
// sandbox-exec and the authorized paths are available again — there is no
// unprotected fallback.
func sandboxModelArgvDarwin(argv []string, dir, workDir string, writable, readable []string) ([]string, error) {
	var boxed []string
	var err error
	if dir == workDir {
		boxed, err = team.SandboxArgvRead(argv, dir, writable, readable)
	} else {
		boxed, err = team.SandboxArgvReadOnly(argv, workDir, writable, readable)
	}
	if err != nil {
		return nil, fmt.Errorf("macOS 文件系统隔离不可用，模型未启动（恢复 sandbox-exec 与授权路径后用同一入口重试）: %w", err)
	}
	return boxed, nil
}
