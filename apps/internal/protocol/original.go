package protocol

import (
	"encoding/hex"
	"fmt"
	"strings"
)

// Large originals travel outside the single-event transport limit: the
// Team streams the bytes into the shared artifact store in fixed-size
// segments while one event — under its pre-allocated original ID —
// references the whole by digest. The manifest is the single
// authoritative description of that layout: the Server's download
// reassembles the original bytes from it, the pending protection and the
// replay verdicts use the same digest, and nothing guesses.
const (
	// OriginalKind is the event kind of a streamed original. Like an
	// artifact event it carries the content digest in To and the managed
	// relative path in Text; unlike an artifact it has no retention
	// category — a permanent original is never reclaimed by age.
	OriginalKind = "original"

	// OriginalSegmentSize is the original-bytes target per segment: the
	// trial starting point for long-task segmentation. A segment holds at
	// most this many bytes of the original; the last one holds the rest.
	OriginalSegmentSize = 32 << 20

	// OriginalManifestName is the file name inside one original's
	// directory that holds its manifest JSON.
	OriginalManifestName = "manifest.json"

	// OriginalsRoot is the managed top-level directory of streamed
	// originals under an issue's artifact root. It is not one of the
	// retention categories, so everything under it is conservatively
	// kept forever by the existing reclamation rules.
	OriginalsRoot = "originals"
)

// OriginalSegment describes one segment of a streamed original: the
// range of the original bytes it holds, the exact original byte count
// and the digest of exactly those bytes. The on-disk segment file is
// uncompressed raw original bytes, so Size is also the stored size and
// the range is directly checkable.
type OriginalSegment struct {
	Index  int    `json:"index"`          // 0-based, contiguous
	Offset int64  `json:"offset"`         // byte offset in the original
	Size   int64  `json:"size"`           // original bytes in this segment
	Digest string `json:"digest"`         // lowercase 64-hex of those bytes
}

// OriginalManifest describes one streamed original. Digest is the digest
// of the whole original byte sequence — the identity every event,
// pending flag and read is bound to.
type OriginalManifest struct {
	Version  int               `json:"version"` // 1
	Digest   string            `json:"digest"`
	Size     int64             `json:"size"`
	Segments []OriginalSegment `json:"segments"`
}

// OriginalRel returns the managed relative path an original event carries
// in Text: the original's directory under the issue's artifact root.
func OriginalRel(digest string) string {
	return OriginalsRoot + "/" + digest
}

// OriginalDir splits that same relative path back into its top-level
// directory name and digest. Anything that does not parse exactly —
// wrong prefix, wrong digest shape — is refused, never guessed.
func OriginalRelDigest(rel string) (string, bool) {
	dir, leaf, ok := strings.Cut(rel, "/")
	if !ok || dir != OriginalsRoot || !artifactShape(leaf) {
		return "", false
	}
	return leaf, true
}

// OriginalSegmentFile names one segment file inside the original's
// directory, ordered by index.
func OriginalSegmentFile(index int) string {
	return fmt.Sprintf("seg-%06d", index)
}

// ValidOriginalManifest checks the structural facts a reader relies on
// before opening any segment: version, digest shape, contiguous
// non-negative ranges covering exactly Size, and per-segment digest
// shapes. A manifest that fails is a corrupt original — a distinct
// failure, never a partial read.
func (m *OriginalManifest) Valid() error {
	if m.Version != 1 {
		return fmt.Errorf("unsupported original manifest version %d", m.Version)
	}
	if !artifactShape(m.Digest) {
		return fmt.Errorf("original digest is not a lowercase 64-hex digest")
	}
	var off int64
	for i, seg := range m.Segments {
		if seg.Index != i || seg.Offset != off || seg.Size < 0 || !artifactShape(seg.Digest) {
			return fmt.Errorf("original segment %d is out of range or misdescribed", i)
		}
		off += seg.Size
	}
	if off != m.Size {
		return fmt.Errorf("original segments cover %d bytes, manifest says %d", off, m.Size)
	}
	return nil
}

func artifactShape(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}

