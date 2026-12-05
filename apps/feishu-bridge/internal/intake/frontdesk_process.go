package intake

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
)

func (p *PiAgent) runFrontDeskProcess(ctx context.Context, prompt string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "clickvibe-frontdesk-")
	if err != nil {
		return nil, fmt.Errorf("pi: create empty scope: %s", frontDeskDiagnostic(err.Error(), p.passEnv))
	}
	defer os.RemoveAll(dir)

	bin := p.bin
	if bin == "" {
		bin = "pi"
	}
	cmd := exec.Command(bin, append(piFrontDeskArgs(p.model), "--")...)
	cmd.Dir = dir
	cmd.Env = p.piEnv(nil)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	// With explicit output pipes, Wait only reaps the leader. The output
	// readers remain ours to interrupt if a descendant still holds a writer.
	stdout, stdoutWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("pi: open stdout: %s", SanitizeDiagnostic(err.Error()))
	}
	defer stdout.Close()
	defer stdoutWriter.Close()
	stderr, stderrWriter, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("pi: open stderr: %s", SanitizeDiagnostic(err.Error()))
	}
	defer stderr.Close()
	defer stderrWriter.Close()
	cmd.Stdout, cmd.Stderr = stdoutWriter, stderrWriter
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("pi: open stdin: %s", SanitizeDiagnostic(err.Error()))
	}
	defer stdin.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("pi: start: %s", frontDeskDiagnostic(err.Error(), p.passEnv))
	}
	killGroup := sync.OnceFunc(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})
	stop := context.AfterFunc(ctx, func() {
		killGroup()
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
	})
	defer stop()
	_ = stdoutWriter.Close()
	_ = stderrWriter.Close()

	stdinDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(stdin, strings.NewReader(prompt))
		_ = stdin.Close()
		stdinDone <- err
	}()
	output := limitedBuffer{limit: 256 << 10}
	diagnostics := limitedBuffer{limit: 16 << 10}
	stdoutDone := captureFrontDeskPipe(stdout, &output)
	stderrDone := captureFrontDeskPipe(stderr, &diagnostics)
	runErr := cmd.Wait()
	// A successful leader can exit while descendants still hold the
	// pipes. Stop them now and let the readers collect buffered output.
	killGroup()
	stdinErr := <-stdinDone
	stdoutErr, stderrErr := <-stdoutDone, <-stderrDone
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if output.limitExceeded {
		return nil, errors.New("pi: output exceeded bound")
	}
	if diagnostics.limitExceeded {
		return nil, errors.New("pi: stderr exceeded bound")
	}
	if runErr != nil {
		if reason := frontDeskStderrReason(&diagnostics, p.passEnv); reason != "" {
			return nil, fmt.Errorf("pi: invocation failed (%s): %s", errKind(runErr), reason)
		}
		return nil, fmt.Errorf("pi: invocation failed (%s) without a stderr diagnostic", errKind(runErr))
	}
	if stdinErr != nil && !errors.Is(stdinErr, syscall.EPIPE) && !errors.Is(stdinErr, os.ErrClosed) {
		return nil, fmt.Errorf("pi: write stdin: %s", SanitizeDiagnostic(stdinErr.Error()))
	}
	if stdoutErr != nil {
		return nil, fmt.Errorf("pi: read stdout: %s", SanitizeDiagnostic(stdoutErr.Error()))
	}
	if stderrErr != nil {
		return nil, fmt.Errorf("pi: read stderr: %s", SanitizeDiagnostic(stderrErr.Error()))
	}
	return output.b, nil
}

func captureFrontDeskPipe(pipe *os.File, output *limitedBuffer) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(output, pipe)
		_ = pipe.Close()
		done <- err
	}()
	return done
}
