package team

// The Server decodes this package's spooled usage.json into
// protocol.JournalUsage (#645). This test pins the two structures to the
// same wire format: if either side drifts its JSON tags, the query path
// would silently lose facts or missing counts.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/usage"
)

func TestUsageJSONDecodesIntoJournalUsage(t *testing.T) {
	fixture := strings.Join([]string{
		`{"type":"session","version":3,"id":"sess-pi","timestamp":"2026-12-22T00:00:00.000Z","cwd":"/work"}`,
		`{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-12-22T00:00:02.000Z","message":{"role":"assistant","content":[{"type":"text","text":"working"}],"api":"openai-completions","provider":"zai","model":"glm-test","usage":{"input":12,"output":3,"cost":{"total":0.001}},"stopReason":"stop","responseId":"resp_1","timestamp":1797811202000}}`,
		`{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-12-22T00:00:03.000Z","message":{"role":"assistant","content":[{"type":"text","text":"partial"}],"provider":"zai","model":"glm-test","stopReason":"stop","responseId":"resp_2","timestamp":1797811203000}}`,
	}, "\n") + "\n"
	state := t.TempDir()
	nativeWriteFile(t, state, "sessions/slug/2026-12-22_sess.jsonl", []byte(fixture))
	spool := t.TempDir()
	if _, err := spoolNativeCapture(spool, planNativeCapture([]string{"pi", "-p"}, state), nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(spool, usageName))
	if err != nil {
		t.Fatal(err)
	}
	var ju protocol.JournalUsage
	if err := json.Unmarshal(body, &ju); err != nil {
		t.Fatalf("usage.json is not a protocol.JournalUsage: %v", err)
	}
	if len(ju.Facts) != 2 || ju.Counts.Requests != 2 || ju.Counts.Reported != 1 || ju.Counts.Missing != 1 {
		t.Fatalf("round trip lost structure: facts=%d counts=%+v", len(ju.Facts), ju.Counts)
	}
	// The Team spool writer omits the version; readers tolerate absence.
	if ju.Facts[0].State() != usage.StateReported || ju.Facts[1].State() != usage.StateMissing {
		t.Fatalf("round trip lost states: %+v", ju.Facts)
	}
}
