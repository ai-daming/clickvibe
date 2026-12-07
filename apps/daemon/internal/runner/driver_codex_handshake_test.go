package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

// codexHandshakeTransport fakes only WriteStdin on top of the shim
// transport interface: it unmarshals the outgoing wire frame, records
// each phase's write context (deadline + cancellation state), and
// answers synchronously through d.onLine, whose waiter the driver's rpc
// has already registered before WriteStdin runs.
type codexHandshakeTransport struct {
	shimTransport // embedded but unused; only WriteStdin is overridden

	d          *stdioDriver
	mu         sync.Mutex
	writes     []codexCapturedWrite
	suppress   map[string]bool   // method -> never reply
	reject     map[string]string // method -> RPC error message
	results    map[string]string // method -> raw JSON-RPC result override
	blockClose bool              // writes block until the write ctx expires, then fail with net.ErrClosed
}

type codexCapturedWrite struct {
	ctx      context.Context
	firstErr error // err of the first captured write's ctx at this moment
	method   string
	at       time.Time
	deadline time.Time
	hasDL    bool
}

func (f *codexHandshakeTransport) WriteStdin(ctx context.Context, data []byte, _ bool, _ string) error {
	var frame struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return err
	}
	f.mu.Lock()
	var dl time.Time
	hasDL := false
	if deadline, ok := ctx.Deadline(); ok {
		dl, hasDL = deadline, true
	}
	var firstErr error
	if len(f.writes) > 0 {
		firstErr = f.writes[0].ctx.Err()
	}
	f.writes = append(f.writes, codexCapturedWrite{
		ctx: ctx, firstErr: firstErr, method: frame.Method,
		at: time.Now(), deadline: dl, hasDL: hasDL,
	})
	suppress := f.suppress[frame.Method]
	rejectMsg := f.reject[frame.Method]
	result, hasResult := f.results[frame.Method]
	f.mu.Unlock()

	if suppress {
		return nil
	}
	if f.blockClose {
		<-ctx.Done()
		return net.ErrClosed
	}
	if id := strings.Trim(string(frame.ID), `"`); id != "" {
		if rejectMsg != "" {
			f.d.onLine([]byte(`{"id":` + id + `,"error":{"code":-32000,"message":` + quoteJSON(rejectMsg) + `}}`))
			return nil
		}
		payload := result
		if !hasResult {
			if frame.Method == "thread/start" || frame.Method == "thread/resume" {
				payload = `{"thread":{"id":"th-fake"},"model":"codex-model"}`
			} else {
				payload = `{}`
			}
		}
		f.d.onLine([]byte(`{"id":` + id + `,"result":` + payload + `}`))
	}
	return nil
}

func quoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (f *codexHandshakeTransport) captured() []codexCapturedWrite {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]codexCapturedWrite(nil), f.writes...)
}

func newCodexHandshakeDriver(p *codexProtocol) (*stdioDriver, *codexHandshakeTransport) {
	d := newStdioDriver(CLI{}, SessionConfig{Role: config.Role{Backend: "codex"}, WorkDir: "/tmp/codex-handshake"}, p)
	fake := &codexHandshakeTransport{d: d, suppress: map[string]bool{}, reject: map[string]string{}, results: map[string]string{}}
	d.transport = &detachedTransport{client: fake}
	return d, fake
}

func TestCodexHandshakeIndependentBudgets(t *testing.T) {
	p := &codexProtocol{initializeTimeout: 2 * time.Second, threadTimeout: 5 * time.Second}
	d, fake := newCodexHandshakeDriver(p)
	parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.init(parent, d); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	writes := fake.captured()
	if len(writes) != 3 {
		t.Fatalf("expected initialize, initialized, thread writes, got %d", len(writes))
	}
	if writes[0].method != "initialize" || writes[1].method != "initialized" || writes[2].method != "thread/start" {
		t.Fatalf("unexpected write order: %s %s %s", writes[0].method, writes[1].method, writes[2].method)
	}
	// The initialize context is already canceled by the time the thread
	// write happens — and not deadline-exceeded, since both budgets are
	// ample; the error is observed at the moment of the thread write.
	if err := writes[2].firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("initialize context not canceled at thread write: %v", err)
	}
	if writes[0].ctx == writes[2].ctx {
		t.Fatal("thread call reused the initialize context")
	}
	if writes[1].ctx != writes[0].ctx {
		t.Fatal("initialized notification must share the initialize deadline context")
	}
	// The thread context carries the full independent thread budget,
	// measured from its own creation after initialize completed.
	if !writes[2].hasDL {
		t.Fatal("thread write context has no deadline")
	}
	budget := writes[2].deadline.Sub(writes[2].at)
	if budget < 4*time.Second || budget > p.threadTimeout {
		t.Fatalf("thread budget not the configured %v: %v", p.threadTimeout, budget)
	}
	if d.SessionID() != "th-fake" || d.turnModel(&driverTurn{}) != "codex-model" {
		t.Fatalf("handshake state not applied: session=%q model=%q", d.SessionID(), d.turnModel(&driverTurn{}))
	}
}

func TestCodexHandshakeTimeouts(t *testing.T) {
	budget := 20 * time.Millisecond
	cases := []struct {
		name       string
		suppress   string
		wantStep   string
		blockClose bool // WriteStdin waits for ctx done, then net.ErrClosed
	}{
		{name: "initialize await deadline", suppress: "initialize", wantStep: "initialize"},
		{name: "thread start await deadline", suppress: "thread/start", wantStep: "thread/start"},
		{name: "thread resume await deadline", suppress: "thread/resume", wantStep: "thread/resume"},
		{name: "initialize write deadline via net closed", wantStep: "initialize", blockClose: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := &codexProtocol{initializeTimeout: budget, threadTimeout: budget}
			d, fake := newCodexHandshakeDriver(p)
			if tc.suppress == "thread/resume" {
				d.config.SessionID = "th-existing"
			}
			if tc.suppress != "" {
				fake.suppress[tc.suppress] = true
			}
			if tc.blockClose {
				fake.blockClose = true
			}
			parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err := p.init(parent, d)
			var handshake *codexHandshakeError
			if !errors.As(err, &handshake) {
				t.Fatalf("expected *codexHandshakeError, got %T: %v", err, err)
			}
			if handshake.step != tc.wantStep {
				t.Fatalf("step label %q, want %q", handshake.step, tc.wantStep)
			}
			if !handshake.timedOut {
				t.Fatalf("own-phase deadline not marked timed out: %v", err)
			}
			// The net.ErrClosed variant is re-wrapped to the canonical
			// phase deadline sentinel.
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cause not canonical context.DeadlineExceeded: %v", err)
			}
			if tc.blockClose && !errors.Is(err, net.ErrClosed) {
				t.Fatalf("underlying net.ErrClosed lost: %v", err)
			}
			if parent.Err() != nil {
				t.Fatalf("parent consumed by phase failure: %v", parent.Err())
			}
		})
	}
}

func TestCodexHandshakeNotTimeouts(t *testing.T) {
	t.Run("permanent RPC rejection redacted", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: time.Second, threadTimeout: time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.reject["initialize"] = "boom https://user:secret@api.example.com/v1 path token=sk-abcdef0123456789\nsecond line"
		parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) {
			t.Fatalf("expected *codexHandshakeError, got %T: %v", err, err)
		}
		if handshake.step != "initialize" || handshake.timedOut {
			t.Fatalf("wrong classification: step=%q timedOut=%v", handshake.step, handshake.timedOut)
		}
		var protocolErr *driverProtocolError
		if !errors.As(err, &protocolErr) {
			t.Fatalf("driverProtocolError not retained through Unwrap: %T", handshake.cause)
		}
		msg := err.Error()
		if strings.Contains(msg, "\n") {
			t.Fatalf("error string not single line: %q", msg)
		}
		if strings.Count(strings.ToLower(msg), "initialize") != 1 {
			t.Fatalf("step duplicated onscreen: %q", msg)
		}
		if strings.Contains(msg, "secret") || strings.Contains(msg, "sk-abcdef") {
			t.Fatalf("credentials not redacted: %q", msg)
		}
		if !strings.Contains(msg, "https://api.example.com") {
			t.Fatalf("URL not reduced to origin: %q", msg)
		}
	})
	t.Run("malformed thread reply", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: time.Second, threadTimeout: time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.results["thread/start"] = `"not-an-object"`
		parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) {
			t.Fatalf("expected *codexHandshakeError, got %T: %v", err, err)
		}
		if handshake.step != "thread/start" || handshake.timedOut {
			t.Fatalf("wrong classification: step=%q timedOut=%v", handshake.step, handshake.timedOut)
		}
	})
	t.Run("missing session identity", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: time.Second, threadTimeout: time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.results["thread/start"] = `{"thread":{"id":""}}`
		parent, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) || handshake.step != "thread/start" || handshake.timedOut {
			t.Fatalf("wrong classification: %#v", handshake)
		}
		if !strings.Contains(err.Error(), "omitted the session identity") {
			t.Fatalf("cause not surfaced: %v", err)
		}
	})
	t.Run("canceled parent", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: time.Second, threadTimeout: time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.suppress["initialize"] = true
		parent, cancel := context.WithCancel(context.Background())
		time.AfterFunc(20*time.Millisecond, cancel)
		defer cancel()
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) || handshake.timedOut {
			t.Fatalf("parent cancellation must not be a phase timeout: %#v (%v)", handshake, err)
		}
	})
	t.Run("hot detach parent", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: time.Second, threadTimeout: time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.suppress["initialize"] = true
		parent, cancel := context.WithCancelCause(context.Background())
		time.AfterFunc(20*time.Millisecond, func() { cancel(ErrHotDetach) })
		defer cancel(nil)
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) || handshake.timedOut {
			t.Fatalf("ErrHotDetach must not be a phase timeout: %#v (%v)", handshake, err)
		}
		if !errors.Is(err, ErrHotDetach) {
			t.Fatalf("hot detach cause not preserved on handshake error: %v", err)
		}
		if !errors.Is(context.Cause(parent), ErrHotDetach) {
			t.Fatalf("hot detach cause not preserved: %v", context.Cause(parent))
		}
	})
	t.Run("parent deadline first", func(t *testing.T) {
		p := &codexProtocol{initializeTimeout: 10 * time.Second, threadTimeout: 10 * time.Second}
		d, fake := newCodexHandshakeDriver(p)
		fake.suppress["initialize"] = true
		parent, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := p.init(parent, d)
		var handshake *codexHandshakeError
		if !errors.As(err, &handshake) || handshake.timedOut {
			t.Fatalf("parent deadline must not be a phase timeout: %#v (%v)", handshake, err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("parent deadline cause lost: %v", err)
		}
	})
}

// pastDeadlineContext simulates the window where the pipe write deadline
// has already fired (os.ErrDeadlineExceeded) while the context timer has
// not been scheduled yet: Deadline reports a past instant but Err stays nil.
type pastDeadlineContext struct{ context.Context }

func (pastDeadlineContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Hour), true }

func TestCodexHandshakeWriteDeadlineBeforeTimer(t *testing.T) {
	parent := context.Background()
	err := handshakeStep("initialize", pastDeadlineContext{parent}, parent,
		fmt.Errorf("write pipe: %w", os.ErrDeadlineExceeded))
	if !err.timedOut {
		t.Fatalf("reached phase deadline must be transient even before phase Err fires: %#v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("canonical deadline and pipe cause both lost: %v", err)
	}
}
