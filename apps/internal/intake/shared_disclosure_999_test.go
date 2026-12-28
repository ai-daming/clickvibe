package intake

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/dialog"
)

// A shared-topic invalidation must discard the current generation even when
// the seen cursor is still zero: a failed/replaced first round may already
// have written raw model output into the CLI-owned native state before the
// response was replaced or the round errored, and the next member must never
// resume that generation. The fresh generation bootstraps only from the
// Connector's confirmed-public SharedMemory transcript.
func TestSharedRebuildInvalidatesUncommittedGeneration999(t *testing.T) {
	m, mgr := newTestManager(t)
	q := nativeTestRequest(true)
	q.SessionKey = "cli_a\x00oc_g\x00om_root"
	q.SharedMemory = []dialog.Message{
		{ID: "om_1", Role: "user", Text: "成员 ID 尾号 1111：公开历史"},
	}
	key := sessionScopeKey(q)
	c, err := mgr.Conversation(key, "pi")
	if err != nil {
		t.Fatal(err)
	}
	oldDir := c.StateDir()
	// Simulate the first round writing raw model output into the native
	// state, then failing before the seen cursor advanced (seen == 0).
	if err := writeSharedNativeFixture999(c, "RAW_MODEL_UNPUBLISHED_999"); err != nil {
		t.Fatal(err)
	}
	if c.Seen() != 0 {
		t.Fatalf("fixture must start before any committed cursor, seen=%d", c.Seen())
	}
	q.SharedRebuild = true
	_, plan, release, err := m.beginDiscussionSession(context.Background(), q)
	if err != nil {
		t.Fatalf("beginDiscussionSession: %v", err)
	}
	defer release()
	if plan.Transport != dialog.HistoryTransportPrompt {
		t.Fatalf("invalidated shared generation must bootstrap with prompt transport, got %+v", plan)
	}
	if c.Rebuilt() == "" {
		t.Fatal("shared invalidation must record a rebuild")
	}
	if c.StateDir() == oldDir {
		t.Fatalf("shared invalidation must allocate a fresh generation, stateDir=%q", c.StateDir())
	}
	if c.Seen() != 0 {
		t.Fatalf("rebuilt generation must start at zero cursor, seen=%d", c.Seen())
	}
}

func writeSharedNativeFixture999(c *nativeConversation, text string) error {
	dir := filepath.Join(c.StateDir(), "sessions", "work")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, c.SessionID()+".jsonl"), []byte("assistant:"+text+"\n"), 0o600)
}
