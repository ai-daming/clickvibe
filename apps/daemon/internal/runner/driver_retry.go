package runner

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

const codexHandshakeMaxAttempts = 3

var codexRetryBackoff = [codexHandshakeMaxAttempts - 1]time.Duration{
	200 * time.Millisecond,
	400 * time.Millisecond,
}

// retryDriver exposes only the process and events of the successful attempt.
// The first driver's launch settings are reused for fresh retries.
type retryDriver struct {
	first        *stdioDriver
	mu           sync.Mutex
	selected     *stdioDriver // published only after a successful Start; kept after Close for process-identity verification
	closed       bool
	startDone    chan struct{}           // nil until the one-shot Start claims it
	startCancel  context.CancelCauseFunc // non-nil only while a Start is in flight
	verifyErr    error                   // retained handshake-cleanup verification failure
	events       chan SessionEvent
	stop         chan struct{}
	shutdownOnce sync.Once
	shutdownErr  error
}

// newCodexRetryDriver wraps a fresh, not-yet-started *stdioDriver built
// for the Codex backend. The raw driver is always attempt one; nothing is
// published or relayed until its Start succeeds.
func newCodexRetryDriver(raw *stdioDriver) *retryDriver {
	return &retryDriver{
		first:  raw,
		events: make(chan SessionEvent),
		stop:   make(chan struct{}),
	}
}

// newAttempt clones the immutable launch settings of the first attempt —
// CLI and detached transport binary/identity/child args — into a raw
// driver with entirely empty process, transport and meta state.
func (w *retryDriver) newAttempt() *stdioDriver {
	raw := newStdioDriver(w.first.cli, SessionConfig{}, nil)
	if t := w.first.transport; t != nil {
		raw.transport = &detachedTransport{
			runtimeDir: t.runtimeDir, binary: t.binary,
			identity:  t.identity,
			childPath: t.childPath, childArgs: t.childArgs,
		}
	}
	return raw
}

// selectedDriver returns the concrete driver whose success is
// authoritative, or nil while nothing has been published (provisional
// startup, terminal failure, or never started).
func (w *retryDriver) selectedDriver() *stdioDriver {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.selected
}

// selectedStdioDriver distinguishes production drivers from injected ones.
// A retry wrapper can be a production driver before its attempt is published.
func selectedStdioDriver(driver SessionDriver) (*stdioDriver, bool) {
	switch d := driver.(type) {
	case *stdioDriver:
		return d, true
	case *retryDriver:
		return d.selectedDriver(), true
	}
	return nil, false
}

// startRelay forwards the published attempt's events into the stable
// channel. It exits when the wrapper stops — both while receiving from
// the raw channel and while sending on the wrapper channel — and closes
// the stable channel itself on exit.
func (w *retryDriver) startRelay(raw *stdioDriver) {
	go func() {
		defer close(w.events)
		for {
			select {
			case <-w.stop:
				return
			case ev, ok := <-raw.Events():
				if !ok {
					return
				}
				select {
				case w.events <- ev:
				case <-w.stop:
					return
				}
			}
		}
	}()
}

// Start runs the Codex handshake with at most codexHandshakeMaxAttempts
// attempts, using the production launch and cleanup-verification methods.
func (w *retryDriver) Start(ctx context.Context, cfg SessionConfig) error {
	return w.startWith(ctx, cfg, (*stdioDriver).Start, (*stdioDriver).verifyHandshakeCleanup)
}

// startWith is Start with injectable launch and cleanup-verification
// functions so tests can exercise the identical retry mechanics without
// real handshake budgets.
func (w *retryDriver) startWith(ctx context.Context, cfg SessionConfig,
	launch func(*stdioDriver, context.Context, SessionConfig) error,
	verify func(*stdioDriver, context.Context) error,
) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return errSessionClosed
	}
	if w.startDone != nil {
		w.mu.Unlock()
		return errors.New("agent session already started")
	}
	startCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	w.startDone, w.startCancel = done, cancel
	w.mu.Unlock()

	published := false
	defer func() {
		w.mu.Lock()
		w.startCancel = nil
		w.mu.Unlock()
		cancel(context.Canceled)
		if !published {
			close(w.events)
		}
		close(done)
	}()

	raw := w.first
	for remaining := codexHandshakeMaxAttempts; remaining > 0; remaining-- {
		if cause := context.Cause(startCtx); cause != nil {
			return cause
		}
		if err := launch(raw, startCtx, cfg); err != nil {
			if errors.Is(err, ErrHotDetach) || errors.Is(context.Cause(startCtx), ErrHotDetach) {
				// A hot detach must never close a live detached shim.
				if raw.transport != nil {
					_ = raw.Detach()
				} else {
					_ = raw.Close()
				}
				return ErrHotDetach
			}
			var hs *codexHandshakeError
			if !errors.As(err, &hs) || !hs.timedOut {
				_ = raw.Close()
				if cause := context.Cause(startCtx); cause != nil {
					return cause
				}
				return err
			}
			// Timed handshake: even on the last attempt, prove the failed
			// child and shim are really gone before retrying or giving up.
			// raw.Start already closed the timed-out session.
			if verr := verify(raw, startCtx); verr != nil {
				w.mu.Lock()
				w.verifyErr = verr
				w.mu.Unlock()
				if cause := context.Cause(startCtx); cause != nil {
					return cause // cancellation wins after the failure is stored
				}
				return fmt.Errorf("%w (cleanup verification failed: %s)", err, summarizeExecutionError(verr.Error()))
			}
			if cause := context.Cause(startCtx); cause != nil {
				return cause
			}
			if remaining == 1 {
				return fmt.Errorf("Codex handshake failed after %d retries: %w", codexHandshakeMaxAttempts-1, err)
			}
			select {
			case <-time.After(codexRetryBackoff[codexHandshakeMaxAttempts-remaining]):
			case <-startCtx.Done():
			}
			if cause := context.Cause(startCtx); cause != nil {
				return cause
			}
			raw = w.newAttempt()
			continue
		}
		w.mu.Lock()
		cause := context.Cause(startCtx)
		if cause == nil {
			w.selected = raw
		}
		w.mu.Unlock()
		if cause != nil {
			if errors.Is(cause, ErrHotDetach) && raw.transport != nil {
				_ = raw.Detach()
			} else {
				_ = raw.Close()
			}
			return cause
		}
		w.startRelay(raw)
		published = true
		return nil
	}
	return errors.New("Codex handshake retry loop exited without a verdict")
}

func (w *retryDriver) Send(ctx context.Context, content string, mode SendMode) error {
	if raw := w.selectedDriver(); raw != nil {
		return raw.Send(ctx, content, mode)
	}
	return errSessionClosed
}

func (w *retryDriver) SendRunning(ctx context.Context, content string, mode SendMode) error {
	if raw := w.selectedDriver(); raw != nil {
		return raw.SendRunning(ctx, content, mode)
	}
	return errSessionClosed
}

func (w *retryDriver) Abort(ctx context.Context) error {
	if raw := w.selectedDriver(); raw != nil {
		return raw.Abort(ctx)
	}
	return errSessionClosed
}

// Events returns the stable channel: only the published attempt's events
// ever appear on it, and it is closed by the single relay (or by Start on
// terminal failure).
func (w *retryDriver) Events() <-chan SessionEvent { return w.events }

func (w *retryDriver) SessionID() string {
	if raw := w.selectedDriver(); raw != nil {
		return raw.SessionID()
	}
	return ""
}

func (w *retryDriver) ProcessInfo() (int, string) {
	if raw := w.selectedDriver(); raw != nil {
		return raw.ProcessInfo()
	}
	return 0, ""
}

func (w *retryDriver) CanReclaim() bool {
	if raw := w.selectedDriver(); raw != nil {
		return raw.CanReclaim()
	}
	return false
}

func (w *retryDriver) SetTurnAnchor(anchor string) {
	if raw := w.selectedDriver(); raw != nil {
		raw.SetTurnAnchor(anchor)
	}
}

func (w *retryDriver) Detach() error { return w.shutdown(ErrHotDetach) }

// Close stops the wrapper and closes the published driver. It returns a
// retained handshake-cleanup verification failure so callers (notably the
// reviewer teardown) keep the frozen scratch instead of treating the
// session as safely gone.
func (w *retryDriver) Close() error { return w.shutdown(context.Canceled) }

// Cancel provisional startup before taking ownership of the selected driver.
// Its identity stays available for the Reviewer's teardown proof.
func (w *retryDriver) shutdown(cancelCause error) error {
	w.shutdownOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		done := w.startDone
		if w.startCancel != nil {
			w.startCancel(cancelCause)
		}
		w.mu.Unlock()
		close(w.stop)
		if done != nil {
			<-done
		}
		// The startup goroutine has settled: read the outcome now.
		w.mu.Lock()
		selected := w.selected
		verifyErr := w.verifyErr
		w.mu.Unlock()
		if selected != nil {
			if cancelCause == ErrHotDetach {
				w.shutdownErr = selected.Detach()
			} else {
				w.shutdownErr = selected.Close()
			}
		} else {
			if done == nil {
				// Never started: nothing will close the stable channel.
				close(w.events)
			}
			w.shutdownErr = verifyErr
		}
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.shutdownErr
}
