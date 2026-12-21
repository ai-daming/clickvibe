package team

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/klauspost/compress/zstd"
)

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
		if m.Compression == protocol.OriginalCompressionZstd {
			if int64(len(sb)) != seg.Stored {
				t.Fatalf("segment %d stored %d bytes, manifest %d", seg.Index, len(sb), seg.Stored)
			}
			z, err := zstd.NewReader(bytes.NewReader(sb))
			if err != nil {
				t.Fatalf("segment %d does not decompress: %v", seg.Index, err)
			}
			var raw bytes.Buffer
			if _, err := io.Copy(&raw, z); err != nil {
				t.Fatalf("segment %d decompress: %v", seg.Index, err)
			}
			z.Close()
			sb = raw.Bytes()
		} else if int64(len(sb)) != seg.Size {
			t.Fatalf("segment %d size %d, manifest %d", seg.Index, len(sb), seg.Size)
		}
		// A real checksum: exactly this segment's original bytes against
		// exactly this segment's recorded digest.
		sum := sha256.Sum256(sb)
		if int64(len(sb)) != seg.Size || hex.EncodeToString(sum[:]) != seg.Digest {
			t.Fatalf("segment %d digest mismatch", seg.Index)
		}
		out.Write(sb)
	}
	return out.Bytes(), m
}

func restoreSegmentSize(t *testing.T, size int64) {
	t.Helper()
	old := originalSegmentSize
	originalSegmentSize = size
	t.Cleanup(func() { originalSegmentSize = old })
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

// A source that fails mid-stream — the write-full / dying-source failure —
// leaves nothing published: no digest directory, no reclaimable residue
// under originals/, and the same content stores cleanly on the retry, so
// the source itself stays the recoverable copy.
func TestStoreOriginalSourceFailureLeavesNothingPublished(t *testing.T) {
	restoreSegmentSize(t, 1024)
	adir := t.TempDir()
	text := strings.Repeat("partial", 500) // 3500 bytes, spans segments
	_, err := storeOriginal(adir, "s", "ev-x", &failingReader{r: strings.NewReader(text), failAt: 2000})
	if err == nil || !strings.Contains(err.Error(), "source failed mid-stream") {
		t.Fatalf("mid-stream failure not surfaced with its phase: %v", err)
	}
	if es, _ := os.ReadDir(filepath.Join(adir, protocol.OriginalsRoot)); len(es) != 0 {
		t.Fatalf("failed publish left residue under originals: %v", es)
	}
	// The source is intact: the retry recovers it byte-exact.
	m, err := storeOriginal(adir, "s", "ev-y", strings.NewReader(text))
	if err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	got, _ := readPublishedOriginal(t, adir, m.Digest)
	if string(got) != text {
		t.Fatal("retry did not recover the source byte-exact")
	}
}

type failingReader struct {
	r      io.Reader
	failAt int
}

func (r *failingReader) Read(p []byte) (int, error) {
	if r.failAt <= 0 {
		return 0, errors.New("phase store: source failed mid-stream")
	}
	if len(p) > r.failAt {
		p = p[:r.failAt]
	}
	n, err := r.r.Read(p)
	r.failAt -= n
	return n, err
}

// An unwritable staging root — the write-full case — refuses the publish
// before anything is created, and the source stays recoverable.
func TestStoreOriginalUnwritableStagingRefusesAndRecovers(t *testing.T) {
	restoreSegmentSize(t, 1024)
	root := t.TempDir()
	adir := filepath.Join(root, "adir")
	if err := os.MkdirAll(adir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o500); err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("data", 1000)
	_, err := storeOriginal(adir, "s", "ev-z", strings.NewReader(text))
	os.Chmod(root, 0o700) // restore first so the retry can stage again
	if err == nil {
		t.Fatal("unwritable staging accepted a publish")
	}
	if es, _ := os.ReadDir(filepath.Join(adir, protocol.OriginalsRoot)); len(es) != 0 {
		t.Fatalf("refused publish left residue: %v", es)
	}
	m, err := storeOriginal(adir, "s", "ev-z2", strings.NewReader(text))
	if err != nil {
		t.Fatalf("recover after staging restored: %v", err)
	}
	got, _ := readPublishedOriginal(t, adir, m.Digest)
	if string(got) != text {
		t.Fatal("recovered copy not byte-exact")
	}
}

// A real multi-segment compressed original: every segment verified by its
// own digest against its own decompressed bytes, compression actually
// shrinking the stored copy, and the pending flag bound to the publish.
func TestStoreOriginalCompressedMultiSegmentVerified(t *testing.T) {
	restoreSegmentSize(t, 2048)
	adir := t.TempDir()
	text := strings.Repeat("compressible pattern ", 600) // 12600 bytes -> 7 segments
	m, err := storeOriginal(adir, "sess-9", "ev-9", strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	if m.Compression != protocol.OriginalCompressionZstd {
		t.Fatalf("compression %q, want zstd", m.Compression)
	}
	if len(m.Segments) < 2 {
		t.Fatalf("multi-segment expected, got %d", len(m.Segments))
	}
	var stored int64
	for _, seg := range m.Segments {
		stored += seg.Stored
		if seg.Stored <= 0 || seg.Stored > seg.Size {
			t.Fatalf("segment %d stored %d for %d original bytes", seg.Index, seg.Stored, seg.Size)
		}
	}
	if stored >= m.Size {
		t.Fatalf("compression gained nothing: %d stored for %d original", stored, m.Size)
	}
	got, _ := readPublishedOriginal(t, adir, m.Digest)
	if string(got) != text {
		t.Fatal("multi-segment original not byte-exact")
	}
	flag := protocol.ArtifactPendingName(m.Digest, protocol.OriginalRel(m.Digest), "sess-9", "ev-9")
	if _, err := os.Lstat(filepath.Join(adir, ".pending", flag)); err != nil {
		t.Fatalf("pending flag missing: %v", err)
	}
}
