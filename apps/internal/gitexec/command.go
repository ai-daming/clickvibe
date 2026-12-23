// Package gitexec starts transport Git commands in a bounded process group.
package gitexec

import (
	"context"
	"os"
	"os/exec"
	"time"
)

// Command isolates repository and credential configuration from the
// service's environment. Callers can append narrowly scoped Git settings.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := newCommand(ctx, args...)
	for _, env := range os.Environ() {
		if ambientEnvNameFiltered(env) {
			continue
		}
		cmd.Env = append(cmd.Env, env)
	}
	cmd.Env = append(cmd.Env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "LC_ALL=C")
	cmd.WaitDelay = time.Second
	return cmd
}
