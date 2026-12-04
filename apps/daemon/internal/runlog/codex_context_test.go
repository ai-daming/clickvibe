package runlog

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ai-daming/clickvibe/apps/daemon/internal/store"
)

// usageEntry reproduces the exact NDJSON entry the Codex driver persists on
// thread/tokenUsage/updated: the raw native frame verbatim in Entry.Detail
// with the cumulative totals also mirrored into the top-level counters.
func usageEntry(totalIn, totalOut, lastIn, lastOut int) string {
	return fmt.Sprintf(`{"ts":"2024-01-01T00:00:00Z","type":"turn","detail":{"method":"thread/tokenUsage/updated","params":{"threadId":"thread-1","turnId":"turn-1","tokenUsage":{"total":{"inputTokens":%d,"outputTokens":%d},"last":{"inputTokens":%d,"outputTokens":%d}}}},"tokens_in":%d,"tokens_out":%d}`+"\n",
		totalIn, totalOut, lastIn, lastOut, totalIn, totalOut)
}

// messageEntry builds a valid unrelated entry, escaping text safely.
func messageEntry(t *testing.T, text string) string {
	t.Helper()
	line, err := json.Marshal(map[string]any{
		"ts": "2024-01-01T00:00:01Z", "type": "message", "detail": map[string]any{"text": text},
		"tokens_in": 3, "tokens_out": 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

func writeTurnLog(t *testing.T, root string, lines ...string) store.ActorTurn {
	t.Helper()
	dir := filepath.Join(root, "ai-daming__clickvibe", "issue-248")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "run-248-lead.ndjson")
	if err := os.WriteFile(log, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	return store.ActorTurn{ID: 248, TaskID: "t-248", ActorID: "lead", LogPath: log}
}

func TestLastCodexInputTokensNewestFrameWins(t *testing.T) {
	root := t.TempDir()
	turn := writeTurnLog(t, root,
		messageEntry(t, "starting analysis"),
		usageEntry(5000, 200, 500, 40),
		messageEntry(t, "intermediate output"),
		// Replay after a daemon restart re-announces usage; the newest
		// reading must win even when it is lower than an earlier maximum.
		usageEntry(9000, 300, 300, 25),
	)
	if got := LastCodexInputTokens(root, turn); got != 300 {
		t.Fatalf("LastCodexInputTokens = %d, want 300 (newest frame, not max 500)", got)
	}
}

func TestLastCodexInputTokensIgnoresTotalsAndTopLevelCounters(t *testing.T) {
	root := t.TempDir()
	// total.inputTokens and tokens_in sum many model calls; only
	// params.tokenUsage.last.inputTokens reflects the latest call.
	turn := writeTurnLog(t, root, usageEntry(1_000_000, 50_000, 42, 7))
	if got := LastCodexInputTokens(root, turn); got != 42 {
		t.Fatalf("LastCodexInputTokens = %d, want 42 (last, not total/tokens_in)", got)
	}
}

func TestLastCodexInputTokensSurvivesUnrelatedEntries(t *testing.T) {
	root := t.TempDir()
	noise := make([]string, 0, 200)
	for range 200 {
		noise = append(noise, messageEntry(t, strings.Repeat("背景输出 ", 512)))
	}
	turn := writeTurnLog(t, root, append([]string{
		messageEntry(t, "mentions thread/tokenUsage/updated in prose but is not a frame"),
		usageEntry(700, 30, 77, 6),
		messageEntry(t, strings.Repeat("x", 4096)),
	}, noise...)...)
	if got := LastCodexInputTokens(root, turn); got != 77 {
		t.Fatalf("LastCodexInputTokens = %d, want 77", got)
	}
}

func TestLastCodexInputTokensRejectsInvalidNewestFrame(t *testing.T) {
	root := t.TempDir()
	for name, lines := range map[string][]string{
		"missing params": {
			usageEntry(700, 30, 77, 6),
			`{"ts":"2024-01-01T00:00:02Z","type":"turn","detail":{"method":"thread/tokenUsage/updated"}}` + "\n",
		},
		"zero reading": {
			usageEntry(700, 30, 77, 6),
			usageEntry(0, 0, 0, 0),
		},
		"negative reading": {
			usageEntry(700, 30, 77, 6),
			`{"ts":"2024-01-01T00:00:02Z","type":"turn","detail":{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"inputTokens":-5}}}}}` + "\n",
		},
		"malformed reading": {
			usageEntry(700, 30, 77, 6),
			`{"ts":"2024-01-01T00:00:02Z","type":"turn","detail":{"method":"thread/tokenUsage/updated","params":{"tokenUsage":{"last":{"inputTokens":"many"}}}}}` + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			if got := LastCodexInputTokens(root, writeTurnLog(t, t.TempDir(), lines...)); got != 0 {
				t.Fatalf("LastCodexInputTokens = %d, want 0 instead of stale evidence", got)
			}
		})
	}
}

func TestLastCodexInputTokensMissingUnsafeOrMalformedLogs(t *testing.T) {
	root := t.TempDir()
	for _, tc := range []struct {
		name string
		root string
		turn store.ActorTurn
	}{
		{"empty turn", root, store.ActorTurn{}},
		{"missing log", root, store.ActorTurn{LogPath: filepath.Join(root, "absent.ndjson")}},
		{"empty root", "", store.ActorTurn{LogPath: "x"}},
		{"path escape", root, store.ActorTurn{LogPath: filepath.Join(root, "../../etc/passwd")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LastCodexInputTokens(tc.root, tc.turn); got != 0 {
				t.Fatalf("LastCodexInputTokens = %d, want 0", got)
			}
		})
	}
	t.Run("directory inside allowed root", func(t *testing.T) {
		root := t.TempDir()
		nested := filepath.Join(root, "ai-daming__clickvibe", "issue-248")
		if err := os.MkdirAll(nested, 0o750); err != nil {
			t.Fatal(err)
		}
		if got := LastCodexInputTokens(root, store.ActorTurn{LogPath: nested}); got != 0 {
			t.Fatalf("LastCodexInputTokens = %d, want 0", got)
		}
	})
	// Content conditions need the log written inside the same allowed root;
	// each subtest gets its own root so rejection cannot mask the fixture.
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{"empty log", nil},
		{"no usage frames", []string{messageEntry(t, "no usage frames here")}},
		{"corrupt log", []string{"{corrupt\n"}},
		// A corrupt line destroys ordering guarantees, so evidence is dropped
		// even when an earlier frame was complete.
		{"corrupt tail", []string{usageEntry(700, 30, 77, 6), `{"oops":` + "\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if got := LastCodexInputTokens(root, writeTurnLog(t, root, tc.lines...)); got != 0 {
				t.Fatalf("LastCodexInputTokens = %d, want 0", got)
			}
		})
	}
	// Symlink escape.
	outroot := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.ndjson")
	if err := os.WriteFile(outside, []byte(usageEntry(1, 1, 9, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(outroot, "link.ndjson")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := LastCodexInputTokens(outroot, store.ActorTurn{LogPath: link}); got != 0 {
		t.Fatalf("symlink escape: LastCodexInputTokens = %d, want 0", got)
	}
}

func TestLastCodexInputTokensRejectsNamedPipe(t *testing.T) {
	// A FIFO inside the allowed root must be rejected without blocking on a
	// writer: openWithin opens with O_NONBLOCK and validates the regular
	// file mode before any reading. The watchdog turns a regression into a
	// fast failure instead of a hung suite.
	root := t.TempDir()
	fifo := filepath.Join(root, "ai-daming__clickvibe", "issue-248", "run-248-lead.ndjson")
	if err := os.MkdirAll(filepath.Dir(fifo), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}
	done := make(chan int, 1)
	go func() { done <- LastCodexInputTokens(root, store.ActorTurn{LogPath: fifo}) }()
	select {
	case got := <-done:
		if got != 0 {
			t.Fatalf("LastCodexInputTokens = %d, want 0 for a named pipe", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("LastCodexInputTokens blocked opening a named pipe in the log root")
	}
}

func TestLastCodexInputTokensToleratesPartialTail(t *testing.T) {
	// An interrupted final write leaves an unfinished line: earlier complete
	// frames still count, and the partial bytes are discarded, not an error.
	root := t.TempDir()
	turn := writeTurnLog(t, root, usageEntry(700, 30, 77, 6), `{"ts":"2024-01-01T00:00:09Z","type":"mes`)
	if got := LastCodexInputTokens(root, turn); got != 77 {
		t.Fatalf("LastCodexInputTokens = %d, want 77", got)
	}
}
