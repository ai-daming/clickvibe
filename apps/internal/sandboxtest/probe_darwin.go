package sandboxtest

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var nestedSandboxDenied = sync.OnceValue(func() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A permissive profile isolates failure to apply the sandbox from
	// failures caused by the Team profile or the command under test.
	out, err := exec.CommandContext(ctx, "/usr/bin/sandbox-exec", "-p", "(version 1) (allow default)", "/usr/bin/true").CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == 71 && strings.TrimSpace(string(out)) == "sandbox-exec: sandbox_apply: Operation not permitted"
})
