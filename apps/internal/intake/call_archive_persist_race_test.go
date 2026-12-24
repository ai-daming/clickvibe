package intake

import (
	"encoding/json"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/modeltools"
)

// Regression: persist must serialize a stable snapshot of the call record.
// A late tool callback can still mutate the live record (via addTool) while
// finalize persists it; before the snapshot fix the marshaling in
// writeJSONAtomic raced with the append under c.mu. Run with -race.
func TestPersistRacesWithLateAddTool(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "call")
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
}
