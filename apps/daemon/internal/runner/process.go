//go:build linux || darwin

package runner

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

type execSpec struct {
	Path  string
	Args  []string
	Dir   string
	Input string
	Env   []string
}

func runProcess(ctx context.Context, spec execSpec, hooks Hooks, onLine, onStderr func([]byte) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir, cmd.Env = spec.Dir, spec.Env
	cmd.Stdin = strings.NewReader(spec.Input)
	sysproc.SetProcessGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	defer stderr.Close()
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start agent: %w", err)
	}
	pid := cmd.Process.Pid
	if hooks.Started != nil {
		marker, markerErr := sysproc.ProcessMarker(ctx, pid)
		switch {
		case markerErr == nil:
			if err := hooks.Started(pid, marker); err != nil {
				_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
				_ = cmd.Wait()
				return fmt.Errorf("record agent launch: %w", err)
			}
		case errors.Is(markerErr, sysproc.ErrProcessAbsent):
			// Definitively absent or an already completed (zombie) child:
			// nothing to register, but the output and exit code still
			// matter, so keep consuming the stream.
		default:
			// Ambiguous identity inspection: fail closed, matching the
			// launch failure path, instead of registering a possibly
			// reused pid.
			_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
			_ = cmd.Wait()
			return fmt.Errorf("record agent identity for pid %d: %w", pid, markerErr)
		}
	}

	// Process groups are signaled before waiting reaps the child, so a child
	// that forked tool processes can still have its entire group stopped.
	stopWatching := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-stopWatching:
			return
		case <-ctx.Done():
		}
		_ = sysproc.SignalGroup(pid, syscall.SIGTERM)
		timer := time.NewTimer(killGrace)
		defer timer.Stop()
		select {
		case <-stopWatching:
		case <-timer.C:
			_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
			_ = stdout.Close()
			_ = stderr.Close()
		}
	}()

	var traceMu sync.Mutex
	trace := func(callback func([]byte) error, line []byte) error {
		traceMu.Lock()
		defer traceMu.Unlock()
		return callback(line)
	}
	drainStdout := func() error {
		sc := newAgentLineScanner(stdout, "stdout")
		for sc.Scan() {
			if err := trace(onLine, sc.Bytes()); err != nil {
				return err
			}
		}
		if err := sc.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
			return fmt.Errorf("read agent output: %w", err)
		}
		return nil
	}
	drainStderr := func() error {
		// Tool stderr is not a JSON protocol and can contain very long lines.
		reader := bufio.NewReaderSize(stderr, 64*1024)
		for {
			part, err := reader.ReadSlice('\n')
			if len(part) != 0 {
				if traceErr := trace(onStderr, bytes.TrimSuffix(part, []byte{'\n'})); traceErr != nil {
					return traceErr
				}
			}
			switch {
			case errors.Is(err, io.EOF), errors.Is(err, os.ErrClosed):
				return nil
			case err == nil, errors.Is(err, bufio.ErrBufferFull):
			default:
				return fmt.Errorf("read agent stderr: %w", err)
			}
		}
	}
	readers := make(chan error, 2)
	go func() { readers <- drainStdout() }()
	go func() { readers <- drainStderr() }()
	var readErr error
	for range 2 {
		if err := <-readers; err != nil && readErr == nil {
			readErr = err
			_ = sysproc.SignalGroup(pid, syscall.SIGKILL)
			_ = stdout.Close()
			_ = stderr.Close()
		}
	}
	err = cmd.Wait()
	close(stopWatching)
	<-watcherDone
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if readErr != nil {
		return readErr
	}
	if err != nil {
		return fmt.Errorf("agent process exited: %w", err)
	}
	return nil
}

type outputLineOverflow struct {
	stream       string
	reached      int
	limit        int
	unterminated bool
	cause        error
}

func (e *outputLineOverflow) Error() string {
	suffix := ""
	if e.unterminated {
		suffix = " without a newline"
	}
	message := fmt.Sprintf("%s line reached %d bytes%s (limit %d)", e.stream, e.reached, suffix, e.limit)
	if e.cause != nil {
		message += ": " + e.cause.Error()
	}
	return message
}

func (e *outputLineOverflow) Unwrap() error { return e.cause }

func newAgentLineScanner(r io.Reader, stream string) *bufio.Scanner {
	scan := bufio.NewScanner(r)
	// Reserve room for CRLF, or for lookahead on an unterminated line.
	scan.Buffer(make([]byte, 4096), maxAgentLineBytes+2)
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, line, err := bufio.ScanLines(data, atEOF)
		reached := len(line)
		if line == nil && len(data) > maxAgentLineBytes {
			// A trailing CR may be part of a delimiter split across reads.
			reached = len(bytes.TrimSuffix(data, []byte{'\r'}))
		}
		if reached > maxAgentLineBytes {
			return 0, nil, &outputLineOverflow{
				stream: stream, reached: reached, limit: maxAgentLineBytes, cause: bufio.ErrTooLong,
			}
		}
		return advance, line, err
	})
	return scan
}
