package team

import (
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
	// The bytes on disk decompress and reassemble to the full body byte-exact.
	got, m := readPublishedOriginal(t, tm.job.ArtifactDir, e.To)
	if string(got) != text {
		t.Fatalf("original not byte-exact: %d vs %d bytes", len(got), len(text))
	}
	if m.Compression != protocol.OriginalCompressionZstd {
		t.Fatalf("original stored uncompressed: %q", m.Compression)
	}
	if len(m.Segments) < 2 {
		t.Fatalf("expected a real multi-segment original, got %d segments", len(m.Segments))
	}
	for i, seg := range m.Segments {
		if i < len(m.Segments)-1 && seg.Size != originalSegmentSize {
			t.Fatalf("segment %d is not full: %d bytes", i, seg.Size)
		}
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
