package team

// #1110: the Lead turn's background comment poll must route a client-side
// request-timeout read failure into the existing auto-wait recovery. The
// node package's own regression (apps/internal/node transient_test.go,
// TestTimeoutReadExhaustionCarriesTypedTransient) proves the real Client
// produces the typed transient marker with this exact sanitized shape for
// an exhausted read timeout; this package cannot import node (the Runner
// wires the Client into the Team through the higher-layer Sink adapter),
// so the team-side contract is pinned here at the same boundary the
// production read crosses: only the typed marker classifies, the
// exhausted-timeout cause text flows through finish into the wait signal,
// and the same wording without the marker never waits.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// timeoutTransientErr matches the contract of the node Client's exhausted
// read timeout: a bounded, sanitized single line carrying the typed
// transient marker and never a write claim.
type timeoutTransientErr struct{ msg string }

func (e *timeoutTransientErr) Error() string   { return e.msg }
func (e *timeoutTransientErr) Transient() bool { return true }

func timeoutPollTeam(err error) *team {
	sink := &memSink{}
	sink.readErr = err
	sink.readErrFrom = 1
	return &team{
		sink: sink, seen: map[string]string{}, inbox: map[string][]msg{},
		commentPoll: 5 * time.Millisecond,
	}
}

func TestLeadTurnReadTimeoutAutoWaits(t *testing.T) {
	tm := timeoutPollTeam(&timeoutTransientErr{
		msg: `comments: Post "[redacted]/api/v1/exec/comments": context deadline exceeded`,
	})
	w := tm.watchFeedback(t.Context())
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		w.stop()
		t.Fatal("the background poll must end on its own")
	}
	err := w.finish(tm, &operation{}, nil, nil)
	if err == nil || !protocol.IsTransient(err) {
		t.Fatalf("an exhausted read timeout must reach finish as a transient: %v", err)
	}
	if protocol.WriteWasAttempted(err) {
		t.Fatalf("a comment read never claims a write: %v", err)
	}
	if tm.extWait == nil || !tm.extWait.read {
		t.Fatalf("finish must record the read auto-wait signal, got %+v", tm.extWait)
	}
	if !strings.Contains(tm.extWait.cause, "context deadline exceeded") {
		t.Fatalf("the wait signal must keep the exhausted-timeout cause: %q", tm.extWait.cause)
	}
}

// The wording alone never classifies: the same timeout text without the
// typed marker is a hard failure, exactly the pre-#1110 behaviour the
// fix removes for marked errors only.
func TestReadTimeoutWordingWithoutMarkerNeverWaits(t *testing.T) {
	tm := timeoutPollTeam(errors.New(
		`comments: Post "[redacted]/api/v1/exec/comments": context deadline exceeded`))
	w := tm.watchFeedback(t.Context())
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		w.stop()
		t.Fatal("the background poll must end on its own")
	}
	err := w.finish(tm, &operation{}, nil, nil)
	if err == nil || protocol.IsTransient(err) {
		t.Fatalf("unmarked wording must keep the plain failure semantics: %v", err)
	}
	if tm.extWait != nil {
		t.Fatalf("unmarked wording must not fire the auto-wait signal: %+v", tm.extWait)
	}
}
