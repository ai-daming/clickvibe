package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/sysproc"
)

// retryHarness bundles the wrapper with deterministic attempt counters.
type retryHarness struct {
	w        *retryDriver
	launches int
	verifies int
	order    []string
}

func newRetryHarness() *retryHarness {
	raw := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, nil)
	return &retryHarness{w: newCodexRetryDriver(raw)}
}

func handshakeTimeout(step string) *codexHandshakeError {
	return &codexHandshakeError{step: step, cause: context.DeadlineExceeded, timedOut: true}
}

// succeedLaunch mimics a fully successful raw.Start without any real
// process: session identity, model and one buffered event. raw.Close
// already closes raw.events for a never-started (raw.cmd == nil) driver.
func succeedLaunch(raw *stdioDriver, id, model string) error {
	raw.mu.Lock()
	raw.session, raw.model = id, model
	raw.mu.Unlock()
	raw.events = make(chan SessionEvent, 1)
	raw.events <- SessionEvent{Kind: SessionActivity, Text: "from " + id, SessionID: id}
	return nil
}

// stubProtocol gives a fake-started raw driver a deterministic Send path.
type stubProtocol struct{ promptErr error }

func (*stubProtocol) init(context.Context, *stdioDriver) error { return nil }
func (p *stubProtocol) prompt(context.Context, *stdioDriver, *driverTurn, string) error {
	return p.promptErr
}
func (*stubProtocol) steer(context.Context, *stdioDriver, *driverTurn, string, SendMode) error {
	return ErrSessionIdle
}
func (*stubProtocol) abort(context.Context, *stdioDriver, *driverTurn) error          { return nil }
func (*stubProtocol) consume(*stdioDriver, *driverTurn, driverFrame, json.RawMessage) {}

func TestRetryWrapperRetriesTimedHandshakeThenPublishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		h := newRetryHarness()
		launch := func(raw *stdioDriver, _ context.Context, _ SessionConfig) error {
			h.launches++
			h.order = append(h.order, "launch")
			if h.launches <= 2 {
				raw.events = make(chan SessionEvent, 1)
				raw.events <- SessionEvent{Kind: SessionProcessStarted, SessionID: fmt.Sprintf("attempt-%d", h.launches)}
				_ = raw.Close() // raw.Start closes the timed-out session itself
				return handshakeTimeout("thread/start")
			}
			return succeedLaunch(raw, "thread-3", "gpt-test")
		}
		verify := func(raw *stdioDriver, _ context.Context) error {
			h.verifies++
			h.order = append(h.order, "verify")
			assertRawStopped(t, raw)
			return nil
		}
		if err := h.w.startWith(parent, SessionConfig{}, launch, verify); err != nil {
			t.Fatalf("startWith after two timeouts = %v, want nil", err)
		}
		if h.launches != 3 || h.verifies != 2 {
			t.Fatalf("launches=%d verifies=%d, want 3 and 2", h.launches, h.verifies)
		}
		assertLaunchAfterVerify(t, h.order)
		if id := h.w.SessionID(); id != "thread-3" {
			t.Fatalf("SessionID = %q, want thread-3", id)
		}
		select {
		case ev, ok := <-h.w.Events():
			if !ok {
				t.Fatal("stable events channel closed after success")
			}
			if ev.Text != "from thread-3" {
				t.Fatalf("relayed event = %q, want the selected attempt's event", ev.Text)
			}
		case <-time.After(time.Second):
			t.Fatal("selected attempt's event never reached the stable channel")
		}
		if err := h.w.Close(); err != nil {
			t.Fatalf("Close after success = %v, want nil", err)
		}
		assertEventsClosed(t, h.w)
	})
}

func TestRetryWrapperPermanentFailureDoesNotRetry(t *testing.T) {
	h := newRetryHarness()
	launch := func(*stdioDriver, context.Context, SessionConfig) error {
		h.launches++
		return errors.New("boom permanent")
	}
	err := h.w.startWith(context.Background(), SessionConfig{}, launch, func(*stdioDriver, context.Context) error {
		h.verifies++
		return nil
	})
	if err == nil || err.Error() != "boom permanent" {
		t.Fatalf("startWith = %v, want the permanent failure verbatim", err)
	}
	if h.launches != 1 || h.verifies != 0 {
		t.Fatalf("launches=%d verifies=%d, want a single failed launch and no verify", h.launches, h.verifies)
	}
	assertEventsClosed(t, h.w)
}

func TestRetryWrapperFakeTimeoutStringIsNotRetried(t *testing.T) {
	h := newRetryHarness()
	launch := func(*stdioDriver, context.Context, SessionConfig) error {
		h.launches++
		return errors.New("fake timeout")
	}
	err := h.w.startWith(context.Background(), SessionConfig{}, launch, func(*stdioDriver, context.Context) error {
		h.verifies++
		return nil
	})
	if err == nil || err.Error() != "fake timeout" {
		t.Fatalf("startWith = %v, want the plain error without retry wrapping", err)
	}
	if h.launches != 1 {
		t.Fatalf("launches=%d, want exactly one attempt for a non-handshake error", h.launches)
	}
}

func TestRetryWrapperExhaustedTimeoutsReportRetriesAndVerifyEveryAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newRetryHarness()
		launch := func(raw *stdioDriver, _ context.Context, _ SessionConfig) error {
			h.launches++
			h.order = append(h.order, "launch")
			raw.events = make(chan SessionEvent, 1)
			raw.events <- SessionEvent{Kind: SessionProcessStarted, SessionID: fmt.Sprintf("attempt-%d", h.launches)}
			_ = raw.Close()
			return handshakeTimeout("thread/start")
		}
		verify := func(raw *stdioDriver, _ context.Context) error {
			h.verifies++
			h.order = append(h.order, "verify")
			// The previous raw must already be torn down when its
			// cleanup is verified.
			assertRawStopped(t, raw)
			return nil
		}
		err := h.w.startWith(context.Background(), SessionConfig{}, launch, verify)
		if err == nil || !strings.Contains(err.Error(), "after 2 retries") {
			t.Fatalf("startWith = %v, want the after-2-retries wrap", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("startWith = %v, want the final thread/start timeout cause", err)
		}
		if h.launches != 3 || h.verifies != 3 {
			t.Fatalf("launches=%d verifies=%d, want verify on all three timed attempts", h.launches, h.verifies)
		}
		assertLaunchAfterVerify(t, h.order)
		// No intermediate provisional event may reach the stable channel.
		select {
		case ev, ok := <-h.w.Events():
			if ok {
				t.Fatalf("provisional event %q leaked onto the stable channel", ev.SessionID)
			}
		case <-time.After(time.Second):
			t.Fatal("stable events channel never closed after exhaustion")
		}
	})
}

func TestRetryWrapperVerifierFailureEndsRetryAndCloseReportsIt(t *testing.T) {
	h := newRetryHarness()
	launch := func(raw *stdioDriver, _ context.Context, _ SessionConfig) error {
		h.launches++
		_ = raw.Close()
		return handshakeTimeout("thread/start")
	}
	verify := func(*stdioDriver, context.Context) error {
		h.verifies++
		return errors.New("verify boom\ntoken=sk-codexfixturexxyy")
	}
	err := h.w.startWith(context.Background(), SessionConfig{}, launch, verify)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "thread/start") || !strings.Contains(err.Error(), "verify boom") {
		t.Fatalf("startWith = %v, want both the handshake cause and the verifier error", err)
	}
	if strings.ContainsAny(err.Error(), "\r\n") || strings.Contains(err.Error(), "sk-codexfixturexxyy") {
		t.Fatalf("cleanup diagnostic was not redacted into one line: %q", err)
	}
	if h.launches != 1 || h.verifies != 1 {
		t.Fatalf("launches=%d verifies=%d, want a single attempt after a verifier failure", h.launches, h.verifies)
	}
	closeErr := h.w.Close()
	if closeErr == nil || !strings.Contains(closeErr.Error(), "verify boom") {
		t.Fatalf("Close = %v, want the retained verifier error so reviewer scratch is preserved", closeErr)
	}
}

func TestRetryWrapperCancelAndHotDetachDefeatRetryDuringBackoff(t *testing.T) {
	for name, cause := range map[string]error{
		"canceled":   context.Canceled,
		"hot detach": ErrHotDetach,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				parent, cancelParent := context.WithCancelCause(context.Background())
				defer cancelParent(nil)
				h := newRetryHarness()
				launch := func(raw *stdioDriver, _ context.Context, _ SessionConfig) error {
					h.launches++
					_ = raw.Close()
					return handshakeTimeout("thread/start")
				}
				verify := func(*stdioDriver, context.Context) error {
					h.verifies++
					return nil
				}
				startErr := make(chan error, 1)
				go func() {
					startErr <- h.w.startWith(parent, SessionConfig{}, launch, verify)
				}()
				// Wait until the wrapper is parked in the first backoff.
				synctest.Wait()
				if h.launches != 1 || h.verifies != 1 {
					t.Fatalf("launches=%d verifies=%d during backoff, want 1 and 1", h.launches, h.verifies)
				}
				cancelParent(cause)
				err := <-startErr
				if !errors.Is(err, cause) {
					t.Fatalf("startWith = %v, want %v to defeat the retry", err, cause)
				}
				if h.launches != 1 {
					t.Fatalf("launches=%d, want no second launch after cancellation", h.launches)
				}
				assertEventsClosed(t, h.w)
			})
		})
	}
}

func TestRetryWrapperSendFailureDoesNotLaunchAgain(t *testing.T) {
	h := newRetryHarness()
	launch := func(raw *stdioDriver, _ context.Context, _ SessionConfig) error {
		h.launches++
		return succeedLaunch(raw, "thread-1", "gpt-test")
	}
	if err := h.w.startWith(context.Background(), SessionConfig{}, launch, func(*stdioDriver, context.Context) error {
		h.verifies++
		return nil
	}); err != nil {
		t.Fatalf("startWith = %v, want nil", err)
	}
	// A deterministic prompt failure must not trigger any relaunch: the
	// mock starts only for the actual prompt call, with no process behind.
	raw := h.w.selectedDriver()
	if raw == nil {
		t.Fatal("no selected driver after success")
	}
	raw.proto = &stubProtocol{promptErr: errors.New("prompt refused")}
	raw.cmd = &exec.Cmd{}
	sendErr := h.w.Send(context.Background(), "hello", SendSteer)
	raw.cmd = nil // reset before Close so no process/signal path is taken
	if sendErr == nil || !strings.Contains(sendErr.Error(), "prompt refused") {
		t.Fatalf("Send on a fake-selected driver = %v, want the prompt refusal", sendErr)
	}
	if h.launches != 1 {
		t.Fatalf("launches=%d, want no relaunch on a send failure", h.launches)
	}
	select {
	case <-h.w.Events():
	case <-time.After(time.Second):
		t.Fatal("did not receive the selected attempt's event")
	}
	if err := h.w.Close(); err != nil {
		t.Fatalf("Close = %v, want nil", err)
	}
	assertEventsClosed(t, h.w)
	if id := h.w.SessionID(); id != "thread-1" {
		t.Fatalf("SessionID after Close = %q, want the selected pointer preserved", id)
	}
}

func TestRetryWrapperShutdownDuringPendingStart(t *testing.T) {
	parent, cancelParent := context.WithCancelCause(context.Background())
	defer cancelParent(nil)
	h := newRetryHarness()
	claimed := make(chan struct{})
	launch := func(raw *stdioDriver, ctx context.Context, _ SessionConfig) error {
		h.launches++
		close(claimed)
		<-ctx.Done()
		return ctx.Err()
	}
	startErr := make(chan error, 1)
	go func() {
		startErr <- h.w.startWith(parent, SessionConfig{}, launch, func(*stdioDriver, context.Context) error {
			h.verifies++
			return nil
		})
	}()
	<-claimed
	if err := h.w.Close(); err != nil {
		t.Fatalf("Close during pending startup = %v, want nil", err)
	}
	if err := <-startErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("startWith aborted by Close = %v, want context.Canceled", err)
	}
	if h.launches != 1 || h.verifies != 0 {
		t.Fatalf("launches=%d verifies=%d, want a single interrupted launch", h.launches, h.verifies)
	}
	if id := h.w.SessionID(); id != "" {
		t.Fatalf("SessionID = %q, want nothing published for the interrupted attempt", id)
	}
	assertEventsClosed(t, h.w)
	if err := h.w.Close(); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}
}

// assertRawStopped fails unless the failed attempt's stop signal is
// already closed when its cleanup is verified.
func assertRawStopped(t *testing.T, raw *stdioDriver) {
	t.Helper()
	select {
	case <-raw.stop:
	default:
		t.Error("previous raw attempt was not torn down before its cleanup verification")
	}
}

// assertLaunchAfterVerify fails unless every launch except the first is
// preceded by the previous attempt's verifier call.
func assertLaunchAfterVerify(t *testing.T, order []string) {
	t.Helper()
	for i, step := range order {
		if i > 0 && step == "launch" && order[i-1] != "verify" {
			t.Fatalf("attempt order %v: a launch began before the preceding verifier call", order)
		}
	}
}

func assertEventsClosed(t *testing.T, w *retryDriver) {
	t.Helper()
	select {
	case _, ok := <-w.Events():
		if ok {
			t.Fatal("stable events channel still open after shutdown")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stable events channel never closed (event closure leak)")
	}
}

// TestStdioLaunchProcessMarkerCancellation exercises the raw launch branch
// where the process identity inspection fails: the reader/reaper must
// start before Close so the shutdown grace wait cannot hang, and the child
// must be fully reaped when the launch returns.
func TestStdioLaunchProcessMarkerCancellation(t *testing.T) {
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}}, nil)
	cmd := exec.Command("sh", "-c", "sleep 30")
	sysproc.SetProcessGroup(cmd)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	launchErr := make(chan error, 1)
	go func() { launchErr <- d.launch(ctx, cmd) }()
	var err error
	select {
	case err = <-launchErr:
	case <-time.After(10 * time.Second):
		t.Fatal("d.launch with a cancelled identity inspection did not return; the reaper was not started before Close")
	}
	if err == nil || !strings.Contains(err.Error(), "identify") {
		t.Fatalf("launch = %v, want the identify failure", err)
	}
	pid := cmd.Process.Pid
	select {
	case <-d.done:
	case <-time.After(5 * time.Second):
		t.Fatal("readProcess did not finish; the reaper was not started before Close")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if syscall.Kill(pid, 0) == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child pid %d still alive after the failed launch returned", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case _, ok := <-d.Events():
		if ok {
			t.Fatal("driver events channel still open after the failed launch")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("driver events channel never closed")
	}
}
