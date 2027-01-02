package protocol

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Large originals travel outside the single-event transport limit: the
// Server archives the uploaded bytes in fixed-size
// segments while one event — under its pre-allocated original ID —
// references the whole by digest. The manifest is the single
// authoritative description of that layout: the Server's download
// reassembles the original bytes from it, the pending protection and the
// replay verdicts use the same digest, and nothing guesses.
const (
	// OriginalCompressionZstd marks a manifest whose segment files hold
	// Zstandard (level 3) compressed bytes. A manifest without the field
	// holds raw original bytes — the legacy layout every reader keeps
	// accepting, never a reason to rewrite history.
	OriginalCompressionZstd = "zstd"

	// OriginalKind is the event kind of a streamed original. Like an
	// artifact event it carries the content digest in To and the managed
	// relative path in Text; unlike an artifact it has no retention
	// category — a permanent original is never reclaimed by age.
	OriginalKind = "original"

	// OriginalPrivateKind is the transport-only ingress kind of a private
	// streamed original (#1194): the same bytes, staging and rel rules as
	// OriginalKind, but the receiver persists Visibility=admin in the
	// manifest atomically at write time. It is a PUT transport marker only —
	// the logged event keeps Kind=OriginalKind. A Server that predates the
	// field validates kind strictly and rejects the upload with 400 before
	// a single byte is written, so a private transfer can never silently
	// degrade into a public original on an old Server.
	OriginalPrivateKind = "original-admin"

	// OriginalVisibilityAdmin marks an original whose exact bytes answer
	// only to a management-authenticated caller. The producer sets it from
	// known selection semantics — never from content inspection; an absent
	// or empty field is the ordinary visibility every legacy manifest
	// already carries.
	OriginalVisibilityAdmin = "admin"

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

// ErrOriginalPrivate marks a read denial whose only cause is the
// original's write-time admin visibility (#1194): the caller did not
// hold management authentication, so the bytes and detail stay closed.
// Where a surface already answers not-found, the error also wraps
// os.ErrNotExist. An export bundle uses the mark to omit the entry for
// that caller — never to expose the classification as a distinct
// failure.
var ErrOriginalPrivate = errors.New("original is private to management")

// OriginalSegment describes one segment of a streamed original: the
// range of the original bytes it holds, the exact original byte count
// and the digest of exactly those bytes. The on-disk segment file is
// raw original bytes in the legacy layout (Stored absent, equal to
// Size) or their Zstandard level 3 compression (Stored the compressed
// byte count) — the manifest's Compression field decides, so Size stays
// the directly checkable original count either way.
type OriginalSegment struct {
	Index  int    `json:"index"`  // 0-based, contiguous
	Offset int64  `json:"offset"` // byte offset in the original
	Size   int64  `json:"size"`
	Stored int64  `json:"stored,omitempty"` // bytes on disk; absent (== Size) in the legacy raw layout
	Digest string `json:"digest"`           // lowercase 64-hex of those original bytes
}

// OriginalManifest describes one streamed original. Digest is the digest
// of the whole original byte sequence — the identity every event,
// pending flag and read is bound to.
type OriginalManifest struct {
	Version     int               `json:"version"`               // 1 ordinary, 2 admin
	Compression string            `json:"compression,omitempty"` // "" = raw (legacy), OriginalCompressionZstd
	Visibility  string            `json:"visibility,omitempty"`  // "" = ordinary (version 1), OriginalVisibilityAdmin (version 2)
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Segments    []OriginalSegment `json:"segments"`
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
	if !ok || dir != OriginalsRoot || !ArtifactDigest(leaf) {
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
//
// The version is the rollback boundary of the admin visibility marker
// (#1194): the private-byte fact rides the mandatory version check, not
// a field a permissive older reader silently ignores. A private
// original persists version 2, which this reader accepts only with
// OriginalVisibilityAdmin; an ordinary original stays version 1, which
// carries no visibility fact at all. A reader that predates the marker
// still enforces its own version check, so a version-2 manifest it
// meets after a rollback fails closed instead of serving private bytes.
func (m *OriginalManifest) Valid() error {
	if m.Version != 1 && m.Version != 2 {
		return fmt.Errorf("unsupported original manifest version %d", m.Version)
	}
	if m.Compression != "" && m.Compression != OriginalCompressionZstd {
		return fmt.Errorf("unsupported original compression %q", m.Compression)
	}
	switch {
	case m.Version == 1 && m.Visibility == "":
		// The ordinary form every legacy reader has always accepted.
	case m.Version == 2 && m.Visibility == OriginalVisibilityAdmin:
		// The private form: the bytes are admin-only by their own
		// manifest, and no older reader accepts this version.
	default:
		return fmt.Errorf("original manifest version %d does not carry visibility %q", m.Version, m.Visibility)
	}
	if !ArtifactDigest(m.Digest) {
		return fmt.Errorf("original digest is not a lowercase 64-hex digest")
	}
	var off int64
	for i, seg := range m.Segments {
		if seg.Index != i || seg.Offset != off || seg.Size < 0 || !ArtifactDigest(seg.Digest) {
			return fmt.Errorf("original segment %d is out of range or misdescribed", i)
		}
		if seg.Stored < 0 {
			return fmt.Errorf("original segment %d records a negative stored size", i)
		}
		if m.Compression == OriginalCompressionZstd && seg.Stored <= 0 {
			return fmt.Errorf("compressed original segment %d records no stored size", i)
		}
		if m.Compression == "" && seg.Stored != 0 && seg.Stored != seg.Size {
			return fmt.Errorf("raw original segment %d records %d stored bytes for %d original bytes", i, seg.Stored, seg.Size)
		}
		off += seg.Size
	}
	if off != m.Size {
		return fmt.Errorf("original segments cover %d bytes, manifest says %d", off, m.Size)
	}
	return nil
}

func ArtifactDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil && strings.ToLower(s) == s
}
