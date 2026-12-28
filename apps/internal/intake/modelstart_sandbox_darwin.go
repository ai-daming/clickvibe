//go:build darwin

package intake

import (
	"fmt"

	"github.com/ai-daming/clickvibe/apps/internal/team"
)

func init() { sandboxModelArgv = sandboxModelArgvDarwin }

// sandboxModelArgvDarwin wraps the normal independent model launch in the
// shared Darwin read-boundary profile (#1016): the call's existing writes
// (temp work directory, private CLI state, call spool) stay writable, the
// resolved tool directory, the controlled tool directories and the
// conversation work directory are explicit read grants, and every other
// read under the operator's personal home is system-denied — including for
// descendant processes. The boundary is established by the shared team
// API; an error here means the isolation could not be built and the model
// must not start. Recovery re-uses the same normal entry once sandbox-exec
// and the authorized paths are available again — there is no unprotected
// fallback.
func sandboxModelArgvDarwin(argv []string, dir string, writable, readable []string) ([]string, error) {
	boxed, err := team.SandboxArgvRead(argv, dir, writable, readable)
	if err != nil {
		return nil, fmt.Errorf("macOS 文件系统隔离不可用，模型未启动（恢复 sandbox-exec 与授权路径后用同一入口重试）: %w", err)
	}
	return boxed, nil
}
