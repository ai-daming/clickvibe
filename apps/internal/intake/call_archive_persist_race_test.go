package intake

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// Regression: persist must serialize a stable snapshot of the call record.
// A late tool callback can still mutate the live record (via addTool) while
// finalize persists it; before the snapshot fix the marshaling in
// writeJSONAtomic raced with the append under c.mu. Run with -race.
func TestPersistRacesWithLateAddTool(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "call")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	c := &captureCall{
		dir: dir,
		env: spoolEnvelope{
			Record: protocol.IntakeRecord{
				Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-1"},
				Key:   "call-1",
				Kind:  protocol.IntakeKindCall,
				Call:  &protocol.IntakeCall{Kind: "discussion"},
			},
		},
	}
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := c.persist(); err != nil {
				t.Errorf("persist: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			c.addTool("cv_create_issue", json.RawMessage(`{}`), modeltools.Result{})
		}()
	}
	wg.Wait()

	// The record must actually be durable on disk, not merely reported as
	// written: unmarshal it and confirm the kind survived.
	raw, err := os.ReadFile(filepath.Join(dir, "record.json"))
	if err != nil {
		t.Fatalf("record.json not written: %v", err)
	}
	var env spoolEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal record.json: %v", err)
	}
	if env.Record.Call == nil || env.Record.Call.Kind != "discussion" {
		t.Fatalf("unexpected persisted call: %+v", env.Record.Call)
	}
}

// Failure path: with no spool root to fall back to, a failed primary write
// must surface as a non-nil error (this is the behavior a variable-shadowing
// bug in persist() previously swallowed as fake success).
func TestPersistPrimaryFailureWithoutRootReturnsError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	c := &captureCall{
		dir: dir, // never created, so writeJSONAtomic cannot rename into it
		env: spoolEnvelope{
			Record: protocol.IntakeRecord{
				Scope: protocol.IntakeScope{Channel: protocol.IntakeChannelWeb, Conversation: "conv-1"},
				Key:   "call-1",
				Kind:  protocol.IntakeKindCall,
				Call:  &protocol.IntakeCall{Kind: "discussion"},
			},
		},
	}
	err := c.persist()
	if err == nil {
		t.Fatal("persist: expected error when primary write fails and root is empty, got nil")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "record.json")); !os.IsNotExist(statErr) {
		t.Fatalf("record.json should not exist after failed persist: %v", statErr)
	}
}
