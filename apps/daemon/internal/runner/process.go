//go:build linux || darwin

package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

type execSpec struct {
	Path  string
	Args  []string
	Dir   string
	Input string
	Env   []string
}

func runProcess(ctx context.Context, spec execSpec, hooks Hooks, onLine func([]byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, spec.Env
	cmd.Stdin = strings.NewReader(spec.Input)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	// Consume the entire stream without retaining agent stderr contents.
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	pid := cmd.Process.Pid
	marker, markerErr := ProcessMarker(ctx, pid)
	ended := make(chan struct{})
	cancelled := make(chan struct{})
	go func() {
		defer close(cancelled)
		select {
		case <-ctx.Done():
		case <-ended:
			return
		}
		identityCtx, cancelIdentity := context.WithTimeout(context.Background(), time.Second)
		if marker == "" || ProcessAlive(identityCtx, pid, marker) {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
		}
		cancelIdentity()
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-ended:
			return
		case <-timer.C:
			identityCtx, cancelIdentity := context.WithTimeout(context.Background(), time.Second)
			if ProcessAlive(identityCtx, pid, marker) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
			cancelIdentity()
			_ = stdout.Close()
		}
	}()
	finish := func() error {
		err := cmd.Wait()
		close(ended)
		<-cancelled
		return err
	}
	abort := func(cause error) error {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = stdout.Close()
		_ = finish()
		return cause
	}
	if hooks.Started != nil {
		if markerErr != nil {
			return abort(fmt.Errorf("record agent process identity: %w", markerErr))
		}
		if err := hooks.Started(pid, marker); err != nil {
			return abort(fmt.Errorf("record agent launch: %w", err))
		}
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 4096), maxLineBytes)
	for lines := 0; sc.Scan(); lines++ {
		if lines >= maxOutputLines {
			return abort(fmt.Errorf("agent stdout exceeded %d lines", maxOutputLines))
		}
		if err := onLine(sc.Bytes()); err != nil {
			return abort(err)
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		return abort(fmt.Errorf("read agent stdout: %w", err))
	}
	err = finish()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("agent process exited: %w", err)
	}
	return nil
}
