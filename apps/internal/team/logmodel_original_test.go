package team

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

// A beyond-the-limit model body is streamed into the original store and
// logged as a single original event bound to the whole content's digest:
// one event, byte-exact retrieval, never dozens of part events and never
// a truncation.
func TestLogModelBeyondLimitStreamsOriginal(t *testing.T) {
	restoreSegmentSize(t, 4096)
	sink := &memSink{}
	tm := &team{sink: sink, members: map[string]*member{"api": {id: "api", role: "worker"}}, session: "sess"}
	tm.job.ArtifactDir = t.TempDir()
	oldLimit, oldChunk := modelOriginalLimit, modelLogChunk
	modelOriginalLimit, modelLogChunk = 12<<10, 4<<10
	t.Cleanup(func() { modelOriginalLimit, modelLogChunk = oldLimit, oldChunk })

	text := strings.Repeat("model output ", 3000) // ~39 KB, three segments at 4 KiB
	if err := tm.logModel(t.Context(), "api", "worker", "model_out", text); err != nil {
		t.Fatal(err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("one original event expected: %+v", sink.kinds())
	}
	e := sink.events[0]
	if e.Kind != protocol.OriginalKind || len(e.To) != 64 || e.Text != protocol.OriginalRel(e.To) {
		t.Fatalf("original event malformed: %+v", e)
	}
	// The bytes on disk reassemble to the full body byte-exact.
	// Read all segments through the manifest for the exact comparison.
	dir := filepath.Join(tm.job.ArtifactDir, protocol.OriginalsRoot, e.To)
	mb, err := os.ReadFile(filepath.Join(dir, protocol.OriginalManifestName))
	if err != nil {
		t.Fatal(err)
	}
	var m protocol.OriginalManifest
	if err := json.Unmarshal(mb, &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Valid(); err != nil {
		t.Fatal(err)
	}
	var got []byte
	for _, seg := range m.Segments {
		sb, err := os.ReadFile(filepath.Join(dir, protocol.OriginalSegmentFile(seg.Index)))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, sb...)
	}
	if string(got) != text {
		t.Fatalf("original not byte-exact: %d vs %d bytes", len(got), len(text))
	}
}

// A digest this team already logged is not logged twice.
func TestLogModelOriginalDigestLoggedOnce(t *testing.T) {
	restoreSegmentSize(t, 4096)
	sink := &memSink{}
	tm := &team{sink: sink, members: map[string]*member{"api": {id: "api", role: "worker"}}, session: "sess"}
	tm.job.ArtifactDir = t.TempDir()
	oldLimit, oldChunk := modelOriginalLimit, modelLogChunk
	modelOriginalLimit, modelLogChunk = 12<<10, 4<<10
	t.Cleanup(func() { modelOriginalLimit, modelLogChunk = oldLimit, oldChunk })
	text := strings.Repeat("same body ", 2000)
	for i := 0; i < 2; i++ {
		if err := tm.logModel(t.Context(), "api", "worker", "model_out", text); err != nil {
			t.Fatal(err)
		}
	}
	if len(sink.events) != 1 {
		t.Fatalf("identical original logged %d times", len(sink.events))
	}
}

// Without a shared artifact store the part-event split stays the honest
// transport — never a fake original.
func TestLogModelWithoutArtifactDirKeepsParts(t *testing.T) {
	sink := &memSink{}
	tm := &team{sink: sink}
	oldLimit, oldChunk := modelOriginalLimit, modelLogChunk
	modelOriginalLimit, modelLogChunk = 12<<10, 4<<10
	t.Cleanup(func() { modelOriginalLimit, modelLogChunk = oldLimit, oldChunk })
	text := strings.Repeat("y", (12<<10)+100)
	if err := tm.logModel(t.Context(), "api", "worker", "model_in", text); err != nil {
		t.Fatal(err)
	}
	if len(sink.events) < 2 {
		t.Fatalf("part-event split expected: %+v", sink.kinds())
	}
	for _, e := range sink.events {
		if e.Kind == protocol.OriginalKind {
			t.Fatal("original event without a shared artifact store")
		}
	}
}
