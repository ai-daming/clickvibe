package team

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/ai-daming/clickvibe/apps/internal/artifactstore"
	"io"
	"os"
	"path/filepath"
	"sync"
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

var originalSegmentSize = int64(protocol.OriginalSegmentSize)

func publishTestArtifact(dir string, ev protocol.Event, src io.Reader, known string, log func(protocol.Event) error) (string, error) {
	if ev.Kind == protocol.OriginalKind && dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		tmp, err := os.MkdirTemp(dir, "original-test-")
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		m, err := artifactstore.StageOriginal(tmp, src, originalSegmentSize)
		if err != nil {
			return "", err
		}
		ev.To, ev.Text = m.Digest, protocol.OriginalRel(m.Digest)
		dest := filepath.Join(dir, ev.Text)
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
				return "", err
			}
			if err := os.Rename(tmp, dest); err != nil {
				// A concurrent publisher may have installed the same
				// digest-addressed original first and won the rename;
				// the bytes are identical by digest, so its copy is
				// authoritative exactly like the store's dedupe by
				// digest. Anything else stays a failure.
				if _, serr := os.Stat(dest); serr != nil {
					return "", err
				}
			}
		}
	} else {
		body, err := io.ReadAll(src)
		if err != nil {
			return "", err
		}
		ev.To = fmt.Sprintf("%x", sha256.Sum256(body))
		if ev.Kind == protocol.OriginalKind {
			ev.Text = protocol.OriginalRel(ev.To)
		}
		if ev.To == known {
			return ev.To, nil
		}
		if dir != "" {
			if err := os.MkdirAll(dir, 0700); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(dir, ev.To), body, 0600); err != nil {
				return "", err
			}
		}
	}
	return ev.To, log(ev)
}

func (s *memSink) ArchiveArtifact(ctx context.Context, ev protocol.Event, src io.Reader, known string) (string, error) {
	if s.artifactErr != nil {
		return "", s.artifactErr
	}
	return publishTestArtifact(s.artifactRoot, ev, src, known, func(ev protocol.Event) error { return s.Log(ctx, ev) })
}

func (s *memSink) FetchArtifact(_ context.Context, kind, digest string, dst io.Writer) error {
	if kind != "artifact" || s.artifactRoot == "" {
		return os.ErrNotExist
	}
	f, err := os.Open(filepath.Join(s.artifactRoot, digest))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(dst, f)
	return err
}

// Concurrent publishes of identical content — the same checkout snapshot
// spooled into two members' records — are a real transport scenario: the
// publisher is content-addressed, so every concurrent publish of the same
// digest must succeed and the store keeps exactly one copy, even when two
// publishers race between the exists check and the install. A losing
// publisher whose rename lands second must not fail the handoff, or a
// summary is left listing an original the store never received.
func TestPublishTestArtifactConcurrentSameDigest(t *testing.T) {
	root := filepath.Join(t.TempDir(), "issue")
	s := &memSink{artifactRoot: root}
	body := []byte("identical checkout snapshot across concurrent records")
	const publishers = 8
	digests := make([]string, publishers)
	errs := make([]error, publishers)
	var wg sync.WaitGroup
	for i := 0; i < publishers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ev := protocol.Event{Kind: protocol.OriginalKind, ID: fmt.Sprintf("ev-%d", i)}
			digests[i], errs[i] = s.ArchiveArtifact(context.Background(), ev, bytes.NewReader(body), "")
		}(i)
	}
	wg.Wait()
	want := ""
	for i := 0; i < publishers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent publish %d failed: %v", i, errs[i])
		}
		if digests[i] == "" {
			t.Fatalf("concurrent publish %d returned no digest", i)
		}
		if want == "" {
			want = digests[i]
		} else if digests[i] != want {
			t.Fatalf("digest diverged: publisher 0=%s publisher %d=%s", want, i, digests[i])
		}
		got, m := readPublishedOriginal(t, root, digests[i])
		if !bytes.Equal(got, body) {
			t.Fatalf("publish %d stored different bytes: %q", i, got)
		}
		if m.Digest != digests[i] {
			t.Fatalf("manifest digest %s, publish returned %s", m.Digest, digests[i])
		}
	}
	ents, err := os.ReadDir(filepath.Join(root, protocol.OriginalsRoot))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) != 1 {
		t.Fatalf("content-addressed store must keep one copy of the digest, has %d", len(ents))
	}
}

// sinkArtifactRoot returns the local store root a test sink publishes
// originals into — dev's artifact transport keeps the bytes behind the
// sink's ArchiveArtifact, so a read-back names the sink's root.
func sinkArtifactRoot(t *testing.T, tm *team) string {
	t.Helper()
	if s, ok := tm.sink.(*memSink); ok {
		return s.artifactRoot
	}
	t.Fatal("team sink has no local artifact root")
	return ""
}

// testPublisher returns a protocol.ArtifactPublisher backed by a memSink's
// local store, the way a test journalCore drives the handoff.
func testPublisher(s *memSink) protocol.ArtifactPublisher {
	return func(ctx context.Context, ev protocol.Event, src io.Reader, known string) (string, error) {
		return s.ArchiveArtifact(ctx, ev, src, known)
	}
}
