package audit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/github"
	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// TestDispatcherShutdownPostKeepsRedactedDiagnostic is the F10 regression at
// the dispatcher boundary: a real github.PostComment walks a fake local gh
// whose stderr carries a synthetic secret path, a synthetic bearer
// credential, and the task's private reply text; the call then holds until
// the bounded shutdown window expires and cancels the dispatch context. The
// warning emitted after that failed POST must still carry the redacted CLI
// diagnostic and the safe cancellation reason — the privacy envelope is
// snapshotted while the context is live, so the cancelled-context lookup
// can no longer withhold it — and never the raw secret path, credential, or
// private text. The claim survives (a restarted daemon drains nothing and
// re-posts nothing), and both shutdowns stay finite.
func TestDispatcherShutdownPostKeepsRedactedDiagnostic(t *testing.T) {
	ctx, db, task := fixture(t, func(task *store.Task) error {
		task.ReplyText = "synthetic private reply text"
		return nil
	})
	started := filepath.Join(t.TempDir(), "started")
	calls := filepath.Join(t.TempDir(), "gh-calls")
	t.Setenv("F10_PROBE_STARTED", started)
	t.Setenv("F10_PROBE_CALLS", calls)
	fakeAuditGH(t, `printf 'gh: stderr diagnostic written before shutdown; /home/secretuser/.config/gh/hosts.yml; Authorization: Bearer synthDiagBearerValue; synthetic private reply text\n' >&2
echo 1 > "$F10_PROBE_CALLS"
echo 1 > "$F10_PROBE_STARTED"
exec sleep 30
`)

	warnings, attach := captureWarnings(t)
	pub := &Publisher{Store: db, GitHub: github.New(nil)}
	attach(pub)
	dispatcher := NewDispatcher(ctx, pub, 0)
	t.Cleanup(func() { _ = dispatcher.Close() })
	dispatcher.Review(ctx, testRepoConfig(false), task, 1, 417,
		testPR(7, "abcdef0123456789"), testVerdict())

	for deadline := time.Now().Add(2 * time.Second); ; {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake gh did not reach the held POST")
		}
		time.Sleep(time.Millisecond)
	}

	shutdown, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := dispatcher.Shutdown(shutdown); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown = %v, want DeadlineExceeded", err)
	}

	if claimed, err := db.AuditMarkerClaimed(ctx, task.ID, "review/run=417"); err != nil || !claimed {
		t.Fatalf("attempt claim lost: claimed=%v err=%v", claimed, err)
	}
	if calls := ghCallCount(t, calls); calls != 1 {
		t.Fatalf("shutdown-cancelled POST produced %d gh calls, want exactly 1", calls)
	}

	lines := warnings()
	if len(lines) != 1 {
		t.Fatalf("warnings = %d lines, want exactly one: %v", len(lines), lines)
	}
	line := lines[0]
	// The safe daemon-generated cancellation reason and the redacted CLI
	// diagnostic the child wrote before dying both survive the cancelled
	// context.
	if !strings.Contains(line, "context canceled") {
		t.Fatalf("shutdown warning lost the cancellation reason: %q", line)
	}
	if !strings.Contains(line, "GitHub CLI interrupted") ||
		!strings.Contains(line, "stderr diagnostic written before shutdown") {
		t.Fatalf("shutdown warning lost the CLI diagnostic: %q", line)
	}
	// Suspect material stays out: secret path, credential value, private
	// reply text — and the line stays one line.
	for _, banned := range []string{"secretuser", "synthDiagBearerValue", task.ReplyText, "\n"} {
		if strings.Contains(line, banned) {
			t.Fatalf("shutdown warning leaked %q: %q", banned, line)
		}
	}
	if !strings.Contains(line, "[REDACTED]") {
		t.Fatalf("shutdown warning lost the redaction markers: %q", line)
	}

	// Restart on the same store: the claim is kept, so the drain finds no
	// pending row and never re-posts — finite shutdown, no second gh call.
	restartWarnings, attachRestart := captureWarnings(t)
	restart := NewDispatcher(ctx, &Publisher{Store: db, GitHub: github.New(nil)}, 0)
	attachRestart(restart.pub)
	restartShutdown, restartCancel := context.WithTimeout(ctx, 5*time.Second)
	defer restartCancel()
	if err := restart.Shutdown(restartShutdown); err != nil {
		t.Fatalf("restart shutdown = %v, want finite nil", err)
	}
	if calls := ghCallCount(t, calls); calls != 1 {
		t.Fatalf("restart replayed the POST: %d gh calls, want exactly 1", calls)
	}
	pending, err := db.PendingAuditDeliveries(ctx, 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("restart left pending rows: %v, %v", pending, err)
	}
	for _, line := range restartWarnings() {
		if strings.Contains(line, "post failed") || strings.Contains(line, "dropped") {
			t.Fatalf("restart emitted an unexpected loss warning: %q", line)
		}
	}
}
