package team

// Bounded post-exit output drain shared by the check and cv_exec evidence
// entries (#642). Go's os/exec only returns its ErrWaitDelay sentinel when
// the command's process exits successfully, so a nonzero-exit or signalled
// command whose post-exit drain is cut off — a slow archive write, a
// descendant still holding the pipe — never names the interruption and the
// already-written output is silently truncated. This wrapper hands the child
// its own pipe file descriptors, copies them into the caller's writers with
// the same byte-for-byte semantics exec's internal goroutines had, and
// bounds the drain after the process is reaped with the command's existing
// WaitDelay value. An interrupted drain is reported for both exit statuses;
// the command's return value, isolation, process-group contract and bounded
// wait are unchanged, and the command is never re-run.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"time"
)

// drainWatch bounds one command's post-exit output drain.
type drainWatch struct {
	cmd                    *exec.Cmd
	outR, outW, errR, errW *os.File
	wg                     sync.WaitGroup
	mu                     sync.Mutex
	copyErr                error
}

// drainResult reports the outcome of the bounded drain. Interrupted is true
// when the drain did not reach EOF inside the bound and the pipes had to be
// closed; err is then a readable cause for gaps and the failure text.
type drainResult struct {
	interrupted bool
	err         error
}

// attachDrain replaces cmd's writer streams with owned pipe descriptors and
// starts copying into stdout and stderr. It must be called after the cmd's
// environment is fully built and before Start. On a Start-side error every
// descriptor is closed and the callers' writers never observe a copy.
func attachDrain(cmd *exec.Cmd, stdout, stderr io.Writer) (*drainWatch, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		outR.Close()
		outW.Close()
		return nil, err
	}
	w := &drainWatch{cmd: cmd, outR: outR, outW: outW, errR: errR, errW: errW}
	cmd.Stdout = outW
	cmd.Stderr = errW
	if err := cmd.Start(); err != nil {
		outR.Close()
		outW.Close()
		errR.Close()
		errW.Close()
		return nil, err
	}
	w.wg.Add(2)
	// Drop the parent's copies of the write ends: only the child holds them
	// now, so a finished process yields EOF on the read ends instead of a
	// never-completing drain.
	outW.Close()
	errW.Close()
	go func() {
		defer w.wg.Done()
		_, err := io.Copy(stdout, outR)
		w.noteCopyErr(err)
	}()
	go func() {
		defer w.wg.Done()
		_, err := io.Copy(stderr, errR)
		w.noteCopyErr(err)
	}()
	return w, nil
}

// attachSandboxDrain is attachDrain for a constructed isolated launch: the
// pipes start with the outer Start, and waitStarted — the platform
// boundary's inner-start confirmation, nil on a transparent wrapper — must
// land before the caller may observe the process. A failed confirmation is
// a start failure, not an exit result: the command's Cancel, or a direct
// Kill when none exists, tears the tree down and watch.wait reclaims the
// process and the pipes, so the confirmation's own sanitized cause is the
// whole failure and nothing leaks. The command is never re-run.
func attachSandboxDrain(cmd *exec.Cmd, stdout, stderr io.Writer, waitStarted func() error) (*drainWatch, error) {
	w, err := attachDrain(cmd, stdout, stderr)
	if err != nil {
		return nil, err
	}
	if waitStarted != nil {
		if err := waitStarted(); err != nil {
			if cmd.Cancel != nil {
				_ = cmd.Cancel()
			} else if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_, _ = w.wait()
			return nil, err
		}
	}
	return w, nil
}

func (w *drainWatch) noteCopyErr(err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.copyErr == nil {
		w.copyErr = err
	}
}

// wait reaps the process and then bounds the output drain with the
// command's existing WaitDelay value: a completed drain returns EOF silently,
// an interrupted drain closes the read ends and names the interruption with
// the original WaitDelay wording. A copy goroutine still blocked in a slow
// write finishes on its own after Wait returns, exactly as exec's internal
// goroutine did under the same conditions.
func (w *drainWatch) wait() (waitErr error, result drainResult) {
	waitErr = w.cmd.Wait()
	bound := w.cmd.WaitDelay
	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()
	if bound <= 0 {
		bound = 2 * time.Second
	}
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		result.interrupted = true
		// Closing the read ends unblocks a reader blocked on the pipe with
		// os.ErrClosed; a reader blocked in a slow write to the archive
		// finishes that write and then fails the same way.
		w.mu.Lock()
		interrupted := w.copyErr
		w.mu.Unlock()
		if interrupted != nil {
			result.err = fmt.Errorf("WaitDelay expired while draining output: %v", interrupted)
		} else {
			result.err = fmt.Errorf("WaitDelay expired while draining output: %w", os.ErrClosed)
		}
	}
	w.closeAll()
	return waitErr, result
}

func (w *drainWatch) closeAll() {
	w.outR.Close()
	w.outW.Close()
	w.errR.Close()
	w.errW.Close()
}
