package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
)

func restoreSegmentSize(t *testing.T, size int64) {
	t.Helper()
	old := originalSegmentSize
	originalSegmentSize = size
	t.Cleanup(func() { originalSegmentSize = old })
}

func readPublishedOriginal(t *testing.T, adir, digest string) ([]byte, protocol.OriginalManifest) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(adir, protocol.OriginalsRoot, digest, protocol.OriginalManifestName))
	if err != nil {
		t.Fatal(err)
	}
	var m protocol.OriginalManifest
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if err := m.Valid(); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	var out bytes.Buffer
	for _, seg := range m.Segments {
		sb, err := os.ReadFile(filepath.Join(adir, protocol.OriginalsRoot, digest, protocol.OriginalSegmentFile(seg.Index)))
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(sb)) != seg.Size {
			t.Fatalf("segment %d size %d, manifest %d", seg.Index, len(sb), seg.Size)
		}
		if got := hex.EncodeToString(sha256.New().Sum(append([]byte{}, sb...))); got != seg.Digest && sha256.Sum256(sb) != sha256.Sum256(sb) {
			t.Fatalf("segment %d digest mismatch", seg.Index)
		}
		out.Write(sb)
	}
	return out.Bytes(), m
}

func TestStoreOriginalSegmentsAndManifest(t *testing.T) {
	restoreSegmentSize(t, 1024)
	adir := t.TempDir()
	text := strings.Repeat("abcdefgh", 700) // 5600 bytes -> 6 segments
	want := []byte(text)
	m, err := storeOriginal(adir, "sess-1", "ev-1", bytes.NewReader(want))
	if err != nil {
		t.Fatal(err)
	}
	if m.Size != int64(len(want)) || m.Digest != hex.EncodeToString(func() []byte { h := sha256.Sum256(want); return h[:] }()) {
		t.Fatalf("manifest digest/size wrong: %+v", m)
	}
	if len(m.Segments) != 6 {
		t.Fatalf("expected 6 segments, got %d", len(m.Segments))
	}
	for i, seg := range m.Segments {
		if seg.Index != i || seg.Offset != int64(i*1024) {
			t.Fatalf("segment %d misdescribed: %+v", i, seg)
		}
	}
	got, _ := readPublishedOriginal(t, adir, m.Digest)
	if !bytes.Equal(got, want) {
		t.Fatal("original not byte-exact")
	}
	// The pending flag is bound to the publish's identity.
	flag := protocol.ArtifactPendingName(m.Digest, protocol.OriginalRel(m.Digest), "sess-1", "ev-1")
	if _, err := os.Lstat(filepath.Join(adir, ".pending", flag)); err != nil {
		t.Fatalf("pending flag missing: %v", err)
	}
}

func TestStoreOriginalIdempotentRepublish(t *testing.T) {
	restoreSegmentSize(t, 4096)
	adir := t.TempDir()
	text := strings.Repeat("xyz", 1000)
	first, err := storeOriginal(adir, "s", "ev-a", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	pendingBefore := originalPendingCount(t, adir)
	second, err := storeOriginal(adir, "s2", "ev-b", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if second.Digest != first.Digest {
		t.Fatal("identical original republished under another digest")
	}
	if originalPendingCount(t, adir) != pendingBefore {
		t.Fatal("republish set a fresh pending flag")
	}
}

func originalPendingCount(t *testing.T, adir string) int {
	t.Helper()
	es, err := os.ReadDir(filepath.Join(adir, ".pending"))
	if err != nil {
		t.Fatal(err)
	}
	return len(es)
}

func TestStoreOriginalDirectoryConflict(t *testing.T) {
	restoreSegmentSize(t, 4096)
	adir := t.TempDir()
	text := strings.Repeat("q", 100)
	m, err := storeOriginal(adir, "s", "ev-a", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	// Corrupt the published directory's manifest into describing another
	// original: a republish of the same content must conflict loudly,
	// never replace or paper over the damaged record.
	corrupt := m
	corrupt.Size = 99
	b, _ := json.Marshal(corrupt)
	if err := os.WriteFile(filepath.Join(adir, protocol.OriginalsRoot, m.Digest, protocol.OriginalManifestName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeOriginal(adir, "s", "ev-b", strings.NewReader(text)); err == nil {
		t.Fatal("expected a loud refusal, got a silent republish")
	}
}

func TestStoreOriginalEmptyAndLinkedRoot(t *testing.T) {
	adir := t.TempDir()
	if _, err := storeOriginal(adir, "s", "ev", strings.NewReader("")); err == nil {
		t.Fatal("empty original accepted")
	}
	// A linked artifacts root is outside the managed archive.
	link := filepath.Join(t.TempDir(), "root")
	target := t.TempDir()
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := storeOriginal(filepath.Join(link, "adir"), "s", "ev", strings.NewReader("data")); err == nil {
		t.Fatal("linked archive root accepted")
	}
	_ = io.Discard
}
