package artifactstore

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/ai-daming/clickvibe/apps/internal/protocol"
	"github.com/ai-daming/clickvibe/apps/internal/tempwrite"
	"github.com/klauspost/compress/zstd"
)

// StageOriginal writes compressed segments into a private directory. The
// caller owns the directory and installs it only after verifying the digest.
func StageOriginal(dir string, src io.Reader, segmentSize int64) (protocol.OriginalManifest, error) {
	m := protocol.OriginalManifest{Version: 1, Compression: protocol.OriginalCompressionZstd}
	if segmentSize <= 0 {
		return m, errors.New("invalid original segment size")
	}
	stream := bufio.NewReader(src)
	buf := make([]byte, 128<<10)
	whole := sha256.New()
	for {
		if _, err := stream.Peek(1); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return m, err
		}
		index := len(m.Segments)
		path := filepath.Join(dir, protocol.OriginalSegmentFile(index))
		seg := sha256.New()
		n, stored, err := compressSegment(path, io.LimitReader(stream, segmentSize), io.MultiWriter(whole, seg), buf)
		if err != nil {
			return m, err
		}
		m.Segments = append(m.Segments, protocol.OriginalSegment{
			Index: index, Offset: m.Size, Size: n, Stored: stored, Digest: hex.EncodeToString(seg.Sum(nil)),
		})
		m.Size += n
	}
	if m.Size == 0 {
		return m, errors.New("empty original")
	}
	m.Digest = hex.EncodeToString(whole.Sum(nil))
	err := tempwrite.Save(filepath.Join(dir, protocol.OriginalManifestName), dir, 0600, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(m)
	})
	return m, err
}

func compressSegment(path string, src io.Reader, digest io.Writer, buf []byte) (n, stored int64, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	enc, err := zstd.NewWriter(f, zstd.WithEncoderLevel(zstd.SpeedDefault), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return 0, 0, err
	}
	n, err = io.CopyBuffer(io.MultiWriter(enc, digest), src, buf)
	if err = errors.Join(err, enc.Close()); err != nil {
		return 0, 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, 0, err
	}
	st, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	return n, st.Size(), nil
}
