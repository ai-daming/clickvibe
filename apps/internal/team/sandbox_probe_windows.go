//go:build windows

package team

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
)

// ProbeMXCContainer runs one real MXC ProcessContainer launch and proves
// the actual container boundary this build uses for isolated commands: the
// current executable is started inside the container as the container's
// first process (it prints its own short usage and exits), through exactly
// the sandboxCommand path — the same wrapper, policy and inner-start
// confirmation the business launches take. work must be an existing
// directory; the container's temporaries and status live inside it for the
// length of the probe. On success the container verifiably started its
// first process and reported completion. On failure nothing is left
// running: the probe's own derived context tears the wrapper tree down
// before the error is returned.
func ProbeMXCContainer(ctx context.Context, work string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve own executable: %w", err)
	}
	cmd, waitStarted, err := sandboxCommand(pctx,
		[]string{exe, "-h"}, work, []string{work},
		[]string{"SystemRoot=" + os.Getenv("SystemRoot"), "PATH=" + os.Getenv("PATH")},
		false)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("start the MXC wrapper: %w", err)
	}
	if err := waitStarted(); err != nil {
		cancel()
		_ = cmd.Wait()
		return fmt.Errorf("the container never confirmed its first process: %w", err)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("the container probe run failed: %w: %s", err, probeTail(out.String()))
	}
	return nil
}

// probeTail keeps a bounded single-line tail of the probe output for the
// failure message.
func probeTail(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 200 {
		s = s[len(s)-200:]
	}
	return s
}
