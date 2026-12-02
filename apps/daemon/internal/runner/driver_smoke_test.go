package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/config"
)

func TestSessionDriverRealSmoke(t *testing.T) {
	backend := os.Getenv("CLICKVIBE_DRIVER_SMOKE_BACKEND")
	if backend == "" {
		t.Skip("set CLICKVIBE_DRIVER_SMOKE_BACKEND to run a real model")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	root := t.TempDir()
	cfg := SessionConfig{Role: config.Role{Backend: backend, Model: os.Getenv("CLICKVIBE_DRIVER_SMOKE_MODEL")},
		WorkDir: root, SessionDir: filepath.Join(root, "sessions"), ReadOnly: true}
	d := NewSessionDriver("")
	defer d.Close()
	if err := d.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	id := d.SessionID()
	pid, marker := d.ProcessInfo()
	if id == "" || pid == 0 || marker == "" {
		t.Fatal("missing session or process identity")
	}
	if err := d.Send(ctx, "This is a short transport smoke test. Remember the reference word QUASAR-FENNEC for a later turn. Respond briefly with ACK and use no tools.", SendSteer); err != nil {
		t.Fatal(err)
	}
	if event := waitSessionKind(t, ctx, d, SessionTurnFinished); event.Err != nil || event.Aborted {
		t.Fatalf("initial turn failed: %+v", event)
	}
	t.Log("initial turn finished")
	if err := d.Send(ctx, "Without tools, write 100 numbered lines with a different short sentence on each line.", SendSteer); err != nil {
		t.Fatal(err)
	}
	waitSessionKind(t, ctx, d, SessionTurnStarted)
	strict := d.(interface {
		SendRunning(context.Context, string, SendMode) error
	})
	if err := strict.SendRunning(ctx, "Use a new topic: garden birds", SendSteer); err != nil {
		t.Fatal(err)
	}
	if err := d.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	if event := waitSessionKind(t, ctx, d, SessionTurnFinished); !event.Aborted {
		t.Fatalf("expected interrupted turn: %+v", event)
	}
	t.Log("active turn accepted steering and was interrupted")
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if ProcessAlive(ctx, pid, marker) {
		t.Fatal("old process remains active")
	}
	resumed := NewSessionDriver("")
	defer resumed.Close()
	cfg.SessionID = id
	if err := resumed.Start(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if resumed.SessionID() != id {
		t.Fatal("resume changed the session ID")
	}
	if err := resumed.Send(ctx, "Return the specific reference word you were asked to remember earlier. Do not use tools.", SendSteer); err != nil {
		t.Fatal(err)
	}
	event := waitSessionKind(t, ctx, resumed, SessionTurnFinished)
	if event.Err != nil || !strings.Contains(strings.ToUpper(event.Text), "QUASAR-FENNEC") {
		t.Fatalf("resume did not recall the reference word: %+v", event)
	}
	t.Log("new process resumed the session and recalled the earlier input")
}

func waitSessionKind(t *testing.T, ctx context.Context, driver SessionDriver, kind string) SessionEvent {
	t.Helper()
	for {
		select {
		case <-ctx.Done():
			t.Fatalf("wait for %s: %v", kind, ctx.Err())
		case event, ok := <-driver.Events():
			switch {
			case !ok:
				t.Fatalf("session closed while waiting for %s", kind)
			case event.Kind == kind:
				return event
			case event.Kind == SessionExited:
				t.Fatalf("session exited while waiting for %s: %v", kind, event.Err)
			}
		}
	}
}
